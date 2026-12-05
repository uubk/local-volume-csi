// SPDX-License-Identifier: Apache-2.0

// Command lv-preflight is an operator tool that runs on the operator's own
// machine against their own kubeconfig; it is not shipped in a pod and gets no
// ServiceAccount. `check` vets a cluster before installation and is the only
// subcommand that writes: it runs a short-lived probe pod on each node and
// deletes it. `adoptable`, `status` and `consumers` only read.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// version is stamped at release time with -ldflags "-X main.version=<v>".
// The default is what an unstamped `go build` or `go run` reports, and it
// is deliberately not a version number: a bug report quoting "dev" is
// answerable, one quoting a plausible-looking 0.0.0 is not.
var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		if !errors.Is(err, errReported) {
			fmt.Fprintf(os.Stderr, "lv-preflight: %v\n", err)
		}
		os.Exit(1)
	}
}

var errUsage = errors.New("usage: lv-preflight [--kubeconfig PATH] check|adoptable|status|consumers")

// run is main's testable body: it takes the argv tail and an output writer rather
// than reading os.Args directly, and it is the only place in this binary that builds
// a client — report.go's row builders never see one, which is what lets them be
// tested against fixture slices with no cluster.
func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("lv-preflight", flag.ContinueOnError)
	kubeconfig := fs.String("kubeconfig", "",
		"path to a kubeconfig; defaults to $KUBECONFIG, then the standard client-go loading rules")
	// selector and node are `adoptable`'s narrowing flags: unfiltered by default, so an
	// existing invocation's output is unchanged. `status` ignores both — it has no
	// PV-level population to narrow.
	selector := fs.String("selector", "",
		"adoptable: a label selector narrowing the PersistentVolumes reported, "+
			"same syntax as 'kubectl get pv -l'; default is unfiltered")
	node := fs.String("node", "",
		"adoptable, consumers, check: restrict rows to this node name; default is unfiltered")
	pool := fs.String("pool", "",
		"consumers: restrict rows to this pool; default is every pool")
	showVersion := fs.Bool("version", false, "print the version and exit")
	check := checkOptions{timeout: 2 * time.Minute, parallelism: 8, pollInterval: 2 * time.Second}
	fs.StringVar(&check.namespace, "namespace", "kube-system",
		"check: the namespace the driver will be installed into; probe pods run there")
	fs.StringVar(&check.image, "image", "",
		"check: the node agent image to probe with; defaults to the release matching this binary")
	fs.StringVar(&check.storageClass, "storage-class", "local-path",
		"check: the StorageClass name the install will create; empty skips the check")
	fs.Func("pool-path", "check: a host path to check as a pool root on every selected node; repeatable",
		func(s string) error {
			if !strings.HasPrefix(s, "/") {
				return fmt.Errorf("%q is not an absolute path", s)
			}
			check.poolPaths = append(check.poolPaths, s)
			return nil
		})
	nodeSelector := fs.String("node-selector", "",
		"check: a label selector narrowing the nodes probed; default is every Linux node")
	fs.DurationVar(&check.timeout, "timeout", check.timeout, "check: how long to wait for each node's probe")
	fs.BoolVar(&check.skipProbe, "skip-probe", false,
		"check: run only the checks that need no pod on the nodes")
	output := fs.String("o", "table", "check: output format, table or json")
	colorMode := fs.String("color", "auto", "check: color the table: auto (a terminal without NO_COLOR), always or never")
	// flag stops at the first non-flag argument; keep parsing after it so
	// flags may follow the subcommand as well as precede it.
	var positional []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		positional, rest = append(positional, rest[0]), rest[1:]
	}

	if *showVersion {
		fmt.Fprintln(out, "lv-preflight", version)
		return nil
	}

	if len(positional) != 1 {
		return errUsage
	}

	cfg, err := loadConfig(*kubeconfig)
	if err != nil {
		return fmt.Errorf("loading kubeconfig: %w", err)
	}

	if positional[0] == "check" {
		if *output != "table" && *output != "json" {
			return fmt.Errorf("-o %q: want table or json", *output)
		}
		p, err := useColor(*colorMode, out)
		if err != nil {
			return err
		}
		sel, err := labels.Parse(*nodeSelector)
		if err != nil {
			return fmt.Errorf("parsing --node-selector %q: %w", *nodeSelector, err)
		}
		check.nodeSelector, check.node = sel, *node
		if check.image == "" && !check.skipProbe {
			if check.image, err = defaultImage(version); err != nil {
				return err
			}
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return fmt.Errorf("creating client: %w", err)
		}
		return runCheckCommand(context.Background(), cs, check, *output, p, out)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("creating client: %w", err)
	}

	ctx := context.Background()
	switch positional[0] {
	case "adoptable":
		return runAdoptable(ctx, c, out, *selector, *node)
	case "status":
		return runStatus(ctx, c, out)
	case "consumers":
		return runConsumers(ctx, c, out, *node, *pool)
	default:
		return fmt.Errorf("%w: unknown subcommand %q", errUsage, positional[0])
	}
}

// loadConfig builds a *rest.Config using client-go's non-interactive deferred loader:
// an explicit --kubeconfig first, then $KUBECONFIG, then the standard search path.
func loadConfig(explicit string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if explicit != "" {
		rules.ExplicitPath = explicit
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		rules, &clientcmd.ConfigOverrides{},
	).ClientConfig()
}

// runAdoptable lists the five Kinds adoption.Evaluate needs and hands them to
// buildAdoptableRows — deciding happens there, never here. All five are required: a
// verdict reached without one could differ from the controller's.
func runAdoptable(ctx context.Context, c client.Client, out io.Writer, selector, node string) error {
	// The empty string parses to a selector that matches everything.
	sel, err := labels.Parse(selector)
	if err != nil {
		return fmt.Errorf("parsing --selector %q: %w", selector, err)
	}
	var pvs corev1.PersistentVolumeList
	if err := c.List(ctx, &pvs); err != nil {
		return fmt.Errorf("listing PersistentVolumes: %w", err)
	}
	var volumes v1alpha1.LocalVolumeList
	if err := c.List(ctx, &volumes); err != nil {
		return fmt.Errorf("listing LocalVolumes: %w", err)
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return fmt.Errorf("listing Nodes: %w", err)
	}
	var pools v1alpha1.LocalVolumePoolList
	if err := c.List(ctx, &pools); err != nil {
		return fmt.Errorf("listing LocalVolumePools: %w", err)
	}
	var nodeStatusList v1alpha1.LocalVolumeNodeList
	if err := c.List(ctx, &nodeStatusList); err != nil {
		return fmt.Errorf("listing LocalVolumeNodes: %w", err)
	}

	nodeStatus := make(map[string]*v1alpha1.LocalVolumeNode, len(nodeStatusList.Items))
	for i := range nodeStatusList.Items {
		nodeStatus[nodeStatusList.Items[i].Name] = &nodeStatusList.Items[i]
	}

	rows := buildAdoptableRows(pvs.Items, nodes.Items, pools.Items, nodeStatus, volumes.Items)
	rows = filterAdoptableRowsBySelector(rows, sel)
	rows = filterAdoptableRowsByNode(rows, node)
	renderAdoptable(out, rows)
	return nil
}

// runStatus lists LocalVolumes — required, since everything but one column comes
// from this alone — and hands them to buildStatusRows along with two OPTIONAL Lists
// for the GrowToActual prediction.
func runStatus(ctx context.Context, c client.Client, out io.Writer) error {
	var volumes v1alpha1.LocalVolumeList
	if err := c.List(ctx, &volumes); err != nil {
		return fmt.Errorf("listing LocalVolumes: %w", err)
	}

	pvcs, pvcsAvailable, err := listPVCsBestEffort(ctx, c)
	if err != nil {
		return err
	}
	classes, classesAvailable, err := listStorageClassesBestEffort(ctx, c)
	if err != nil {
		return err
	}

	renderStatus(out, buildStatusRows(volumes.Items, pvcs, pvcsAvailable, classes, classesAvailable))
	return nil
}

// listPVCsBestEffort lists every PersistentVolumeClaim in the cluster, keyed
// "namespace/name". available is false with a nil error exactly when the List itself
// was Forbidden; any other error is returned and the caller must fail.
func listPVCsBestEffort(ctx context.Context, c client.Client) (map[string]*corev1.PersistentVolumeClaim, bool, error) {
	var pvcList corev1.PersistentVolumeClaimList
	switch err := c.List(ctx, &pvcList); {
	case apierrors.IsForbidden(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("listing PersistentVolumeClaims: %w", err)
	}
	pvcs := make(map[string]*corev1.PersistentVolumeClaim, len(pvcList.Items))
	for i := range pvcList.Items {
		pvc := &pvcList.Items[i]
		pvcs[pvc.Namespace+"/"+pvc.Name] = pvc
	}
	return pvcs, true, nil
}

// listStorageClassesBestEffort is listPVCsBestEffort's twin for
// StorageClasses, a cluster-scoped Kind keyed by name alone.
func listStorageClassesBestEffort(ctx context.Context, c client.Client) (map[string]*storagev1.StorageClass, bool, error) {
	var classList storagev1.StorageClassList
	switch err := c.List(ctx, &classList); {
	case apierrors.IsForbidden(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("listing StorageClasses: %w", err)
	}
	classes := make(map[string]*storagev1.StorageClass, len(classList.Items))
	for i := range classList.Items {
		classes[classList.Items[i].Name] = &classList.Items[i]
	}
	return classes, true, nil
}

// runConsumers reports top consumers on demand, for every (node, pool) or the one
// named. LocalVolumeNode and LocalVolume are required; PersistentVolumes are
// best-effort, so a Forbidden degrades the RECLAIM column.
func runConsumers(ctx context.Context, c client.Client, out io.Writer, node, pool string) error {
	var nodes v1alpha1.LocalVolumeNodeList
	if err := c.List(ctx, &nodes); err != nil {
		return fmt.Errorf("listing LocalVolumeNodes: %w", err)
	}
	var volumes v1alpha1.LocalVolumeList
	if err := c.List(ctx, &volumes); err != nil {
		return fmt.Errorf("listing LocalVolumes: %w", err)
	}
	pvs, pvsAvailable, err := listPVsBestEffort(ctx, c)
	if err != nil {
		return err
	}
	rows, reports := buildConsumerRows(nodes.Items, volumes.Items, pvs, pvsAvailable, node, pool)
	renderConsumers(out, rows, reports)
	return nil
}

// listPVsBestEffort is listPVCsBestEffort's twin for PersistentVolumes,
// keyed by name (== the LocalVolume's name).
func listPVsBestEffort(ctx context.Context, c client.Client) (map[string]*corev1.PersistentVolume, bool, error) {
	var list corev1.PersistentVolumeList
	switch err := c.List(ctx, &list); {
	case apierrors.IsForbidden(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("listing PersistentVolumes: %w", err)
	}
	pvs := make(map[string]*corev1.PersistentVolume, len(list.Items))
	for i := range list.Items {
		pvs[list.Items[i].Name] = &list.Items[i]
	}
	return pvs, true, nil
}
