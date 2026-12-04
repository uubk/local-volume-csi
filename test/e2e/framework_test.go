//go:build e2e

// SPDX-License-Identifier: Apache-2.0

// Package e2e is the layer: final validation only.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/test/e2e/nodeexec"
)

const (
	// driverNamespace is where `make e2e-deploy` installs the chart.
	driverNamespace = "kube-system"
	// storageClassName is fixed by the chart and the migration story.
	storageClassName = "local-path"
	// driverName must match internal/csi.DriverName.
	driverName = "localvolume.k8s.maxf.dev"
	// workloadImage is pre-pulled by hack/lima-k3s.yaml so the suite
	// does not depend on registry availability at test time.
	workloadImage = "docker.io/library/busybox:1.36"
	// legacyProvisionerImage is the upstream provisioner the migration
	// migration e2e adopts a volume away from. Pre-pulled by
	// hack/lima-k3s.yaml for the same reason workloadImage is.
	legacyProvisionerImage = "docker.io/rancher/local-path-provisioner:v0.0.31"
	// poolSizeGi is the size hack/lima-k3s.yaml and
	// .github/workflows/e2e.yml are told to make the pool's loopback XFS
	// image, and the single number every pool-sized assertion in this
	// suite derives from. Keep the two provisioning scripts in step with it
	// by hand; requirePoolSize below fails if the running filesystem is
	// another size.
	poolSizeGi = 4
)

var (
	restConfig *rest.Config
	clientset  *kubernetes.Clientset
	crClient   client.Client

	// e2eVM is the Lima VM name xfsQuotaReportOnNode shells into.
	// Mirrors Makefile's E2E_VM (`local-volume-e2e` by default) rather
	// than hardcoding it, so a developer running against a
	// differently-named VM does not get a silently wrong
	// target.
	e2eVM string

	// nodeExecMode is E2E_NODE_EXEC: how runOnNode reaches the node.
	// Empty means lima, which is what every local run wants.
	nodeExecMode string
)

func TestMain(m *testing.M) {
	kubeconfig := os.Getenv("E2E_KUBECONFIG")
	if kubeconfig == "" {
		// NOT t.Skip. A suite that skips itself when misconfigured
		// reports green while running nothing, which is the exact
		// failure this project keeps having to catch.
		fmt.Fprintln(os.Stderr, "E2E_KUBECONFIG is unset; run `make test-e2e`")
		os.Exit(1)
	}

	e2eVM = os.Getenv("E2E_VM")
	nodeExecMode = os.Getenv("E2E_NODE_EXEC")
	// Validated once, here, against a harmless script, so that a bad
	// combination stops the suite at startup rather than at whichever
	// test first reaches the node -- which is minutes in, after a deploy,
	// and reads as a failure of that test.
	//
	// Lima requires E2E_VM; local execution requires Linux.
	if _, err := nodeexec.CommandHere(nodeExecMode, e2eVM, "true"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var err error
	restConfig, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "building a client from %s: %v\n", kubeconfig, err)
		os.Exit(1)
	}

	// client-go's defaults are QPS 5 / Burst 10, and eventually() below
	// polls every 2s while its condition does more than one API call.
	// Measured: a five-minute wait
	// whose condition read the LocalVolume AND listed its events
	// exhausted the limiter, and the failure it then printed was "client
	// rate limiter Wait returned an error" instead of the last-observed
	// state the whole helper exists to report -- so the one diagnostic
	// designed for a stalled reconciler was destroyed by the client
	// rather than by the cluster.
	restConfig.QPS = 50
	restConfig.Burst = 100

	clientset, err = kubernetes.NewForConfig(restConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "creating a clientset: %v\n", err)
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		fmt.Fprintf(os.Stderr, "registering the client-go scheme: %v\n", err)
		os.Exit(1)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		fmt.Fprintf(os.Stderr, "registering the v1alpha1 scheme: %v\n", err)
		os.Exit(1)
	}
	crClient, err = client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "creating a controller-runtime client: %v\n", err)
		os.Exit(1)
	}

	// Same fail-loud contract as the two environment checks above, and
	// for a sharper reason: this one caught a suite that had been
	// reporting green against a schema it had outgrown.
	if err := requireCurrentCRDSchema(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	os.Exit(m.Run())
}

// crdSchemaFields are the CRD properties this suite would otherwise
// assert against silently-pruned nothing.
var crdSchemaFields = []struct{ crd, section, field string }{
	{"localvolumes.localvolume.k8s.maxf.dev", "spec", "swap"},
	{"localvolumes.localvolume.k8s.maxf.dev", "status", "stampCompletedAt"},
	{"localvolumes.localvolume.k8s.maxf.dev", "status", "retainedAt"},
	{"localvolumes.localvolume.k8s.maxf.dev", "status", "formerClaim"},
	{"localvolumes.localvolume.k8s.maxf.dev", "status", "orphanedAt"},
	{"localvolumepools.localvolume.k8s.maxf.dev", "spec", "orphanPolicy"},
	{"localvolumepools.localvolume.k8s.maxf.dev", "spec", "orphanGracePeriod"},
	{"localvolumepools.localvolume.k8s.maxf.dev", "spec", "exhaustion"},
}

// requireCurrentCRDSchema fails the suite when a CustomResourceDefinition
// the CLUSTER serves does not carry the fields named for it above. Every
// CRD the rows name is read, not just LocalVolume's -- the crd column
// exists because an e2e assertion can rest on any of them.
func requireCurrentCRDSchema() error {
	// Group the rows by CRD so each served definition is read once.
	byCRD := map[string][]struct{ section, field string }{}
	var order []string
	for _, want := range crdSchemaFields {
		if _, seen := byCRD[want.crd]; !seen {
			order = append(order, want.crd)
		}
		byCRD[want.crd] = append(byCRD[want.crd], struct{ section, field string }{want.section, want.field})
	}

	var missing []string
	for _, crdName := range order {
		// Unstructured rather than the typed apiextensions client, so this
		// package does not take a dependency on
		// k8s.io/apiextensions-apiserver for one read per CRD.
		crd := &unstructured.Unstructured{}
		crd.SetAPIVersion("apiextensions.k8s.io/v1")
		crd.SetKind("CustomResourceDefinition")
		if err := crClient.Get(context.Background(), client.ObjectKey{Name: crdName}, crd); err != nil {
			return fmt.Errorf("reading the served CustomResourceDefinition %s: %w", crdName, err)
		}

		versions, found, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
		if err != nil || !found || len(versions) == 0 {
			return fmt.Errorf("the served CustomResourceDefinition %s declares no spec.versions "+
				"(found=%t): %v", crdName, found, err)
		}

		var checked string
		for _, entry := range versions {
			version, ok := entry.(map[string]any)
			if !ok {
				return fmt.Errorf("the served %s has a spec.versions entry of type %T, not a mapping",
					crdName, entry)
			}
			// Served versions only: a stored-but-unserved version cannot be
			// what these tests write through.
			if served, _, _ := unstructured.NestedBool(version, "served"); !served {
				continue
			}
			name, _, _ := unstructured.NestedString(version, "name")
			checked = name
			for _, want := range byCRD[crdName] {
				_, present, err := unstructured.NestedMap(version,
					"schema", "openAPIV3Schema", "properties", want.section, "properties", want.field)
				if err != nil {
					return fmt.Errorf("reading %s.%s out of the served %s schema for %s: %w",
						want.section, want.field, crdName, name, err)
				}
				if !present {
					missing = append(missing, fmt.Sprintf("%s: %s.%s (version %s)",
						crdName, want.section, want.field, name))
				}
			}
		}
		if checked == "" {
			return fmt.Errorf("the served CustomResourceDefinition %s has no SERVED version", crdName)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	// The remedy, by name, because whoever meets this in six months
	// should not have to re-derive it from a suite that fails four
	// minutes into an unrelated scenario.
	return fmt.Errorf(
		"the cluster is serving a STALE CRD: it is missing %v.\n"+
			"The apiserver PRUNES fields absent from the stored schema with no error to the "+
			"writer, so tests that assert on them would pass against nothing.\n"+
			"test/e2e/values.yaml sets crds.install: true, so HELM owns the CRDs on this "+
			"cluster and `make e2e-deploy`'s `helm upgrade` carries every schema change "+
			"into it like any other resource. A cluster serving a stale schema was "+
			"therefore deployed from an older tree. Run:\n"+
			"    make e2e-deploy\n"+
			"If this cluster's CRDs are NOT Helm-owned -- deployed by the pre-2026-09-27 "+
			"recipe, which applied them with kubectl -- Helm refuses to adopt them and "+
			"that deploy dies with \"invalid ownership metadata ... missing key "+
			"app.kubernetes.io/managed-by\" (measured 2026-09-27), having created nothing. "+
			"Then either stamp the ownership onto them:\n"+
			"    kubectl label crd localvolumes.localvolume.k8s.maxf.dev localvolumepools.localvolume.k8s.maxf.dev localvolumenodes.localvolume.k8s.maxf.dev app.kubernetes.io/managed-by=Helm\n"+
			"    kubectl annotate crd localvolumes.localvolume.k8s.maxf.dev localvolumepools.localvolume.k8s.maxf.dev localvolumenodes.localvolume.k8s.maxf.dev meta.helm.sh/release-name=local-volume-csi meta.helm.sh/release-namespace=kube-system\n"+
			"or `helm uninstall local-volume-csi -n kube-system` and `kubectl delete crd` on "+
			"those three -- which DESTROYS every LocalVolume object in the cluster -- and "+
			"then redeploy.",
		missing)
}

// eventually polls until the condition holds, and on timeout reports
// the LAST OBSERVED STATE rather than only that time ran out.
func eventually(
	t *testing.T,
	timeout time.Duration,
	what string,
	condition func(context.Context) (bool, string, error),
) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	var last string
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			done, observed, err := condition(ctx)
			if done {
				return true, nil
			}
			// Judged by the clock, not by ctx.Err(): the last tick lands
			// on the deadline, and client-go's rate limiter refuses a
			// call there ("would exceed context deadline") a moment
			// before the context's timer fires. What the condition
			// reports from that tick describes the expiry, not the
			// cluster, so it neither becomes "last observed" nor
			// replaces the timeout as the reported error.
			if time.Now().After(deadline) {
				return false, nil
			}
			if observed != "" {
				last = observed
			}
			return false, err
		})
	if err != nil {
		if last == "" {
			last = "(nothing observed)"
		}
		t.Fatalf("timed out after %s waiting for %s\nlast observed: %s\nerror: %v",
			timeout, what, last, err)
	}
}

// consistently asserts a condition holds for the whole window.
func consistently(
	t *testing.T,
	window time.Duration,
	what string,
	condition func(context.Context) (bool, string, error),
) {
	t.Helper()

	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		ok, observed, err := condition(ctx)
		cancel()
		if err != nil {
			t.Fatalf("checking %s: %v", what, err)
		}
		if !ok {
			t.Fatalf("%s stopped holding after %s: %s", what, window, observed)
		}
		time.Sleep(2 * time.Second)
	}
}

// execInPod runs a command in a pod's only container.
func execInPod(t *testing.T, namespace, pod string, command ...string) (string, string, error) {
	t.Helper()

	req := clientset.CoreV1().RESTClient().Post().
		Resource("pods").Name(pod).Namespace(namespace).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Command: command,
			Stdout:  true,
			Stderr:  true,
		}, clientgoscheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(restConfig, "POST", req.URL())
	if err != nil {
		t.Fatalf("building an exec request: %v", err)
	}

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout, Stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}

// newNamespace creates a namespace for one test and deletes it after.
func newNamespace(t *testing.T) string {
	t.Helper()

	ctx := context.Background()
	ns, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "lv-e2e-"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating a namespace: %v", err)
	}
	t.Cleanup(func() {
		// Foreground propagation: the PVCs inside this namespace must
		// actually be deleted -- not merely marked for deletion -- so
		// DeleteVolume runs and the directories go away before the
		// namespace itself disappears.
		policy := metav1.DeletePropagationForeground
		if err := clientset.CoreV1().Namespaces().Delete(context.Background(), ns.Name,
			metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil {
			t.Logf("deleting namespace %s: %v", ns.Name, err)
		}
	})
	return ns.Name
}

// requirePoolSize fails the test up front if the pool's filesystem is not
// the size poolSizeGi says it is.
//
// The fill arithmetic in exhaustion_test.go and the headroom floor in
// quota_test.go are both tuned to a specific filesystem size, and when
// that size is wrong they fail deep in the scenario with a message about
// a write that succeeded or a pool that looks full -- which names a
// symptom several minutes from its cause. This names the cause.
//
// A band, not equality: mkfs.xfs spends a variable slice of the image on
// the log and on allocation-group metadata, so a 4 GiB image reports
// somewhat less. Measured 2026-09-20: 4032 MiB of a configured 4096, a
// shortfall of 64 MiB (1.6%) -- and the same 64 MiB at 8 GiB, so the
// overhead is near-constant rather than proportional. The floor is a 10%
// band, far looser than today's overhead needs; the ceiling has no slack
// at all -- totalBytes may never exceed configured. That is deliberate:
// the loose floor is sized to survive an mkfs.xfs default change without
// failing every e2e run, while the strict ceiling is what actually
// catches a pool that is the wrong size in the direction that matters
// here -- an 8 GiB pool's totalBytes (8522825728) clears the floor with
// room to spare and is caught by the ceiling instead, not by being too
// small but by being too big.
func requirePoolSize(t *testing.T, ctx context.Context, nodeName string) {
	t.Helper()
	pool := poolStatusOf(t, ctx, nodeName, e2ePoolName)
	configured := int64(poolSizeGi) * gibibyte
	floor := configured - configured/10
	if pool.TotalBytes > configured || pool.TotalBytes < floor {
		t.Fatalf("pool %q reports totalBytes=%d (%d MiB), outside the band [%d, %d] this suite's arithmetic is tuned to for a %d GiB image.\n"+
			"The pool was provisioned at a different size from the one test/e2e derives from: check `truncate -s` in hack/lima-k3s.yaml and in .github/workflows/e2e.yml against poolSizeGi.",
			pool.Name, pool.TotalBytes, pool.TotalBytes>>20, floor, configured, poolSizeGi)
	}
}

// xfsQuotaReportOnNode runs `xfs_quota -x -c 'report -p' poolPath` on the
// node and returns its raw stdout.
//
// Built as a script rather than as an argv, because the seam takes a
// script: `report -p` is one xfs_quota argument containing a space, and
// poolPath is interpolated, so both are quoted here rather than trusted.
func xfsQuotaReportOnNode(t *testing.T, poolPath string) string {
	t.Helper()
	out, err := runOnNode(fmt.Sprintf("xfs_quota -x -c 'report -p' %s", shellQuote(poolPath)))
	if err != nil {
		t.Fatalf("running xfs_quota on node %s: %v", poolPath, err)
	}
	return out
}

// podSummary is the state of a pod that is not where a wait expects it:
// its phase and containers, the node's taints, each claim's phase and its
// events. A Pending pod with no events is scheduled and waiting on a
// claim, and the taints say whether the provisioner can run.
func podSummary(ctx context.Context, pod *corev1.Pod) string {
	var states []string
	for _, status := range pod.Status.ContainerStatuses {
		states = append(states, fmt.Sprintf("%s=%+v", status.Name, status.State))
	}
	var claims []string
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim == nil {
			continue
		}
		name := volume.PersistentVolumeClaim.ClaimName
		pvc, err := clientset.CoreV1().PersistentVolumeClaims(pod.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			claims = append(claims, name+"="+err.Error())
			continue
		}
		claims = append(claims, fmt.Sprintf("%s=%s", name, pvc.Status.Phase))
	}
	events, _ := clientset.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + pod.Name,
	})
	var reasons []string
	for _, event := range events.Items {
		reasons = append(reasons, event.Reason+": "+event.Message)
	}
	return fmt.Sprintf("phase=%s node=%q containers=%v claims=%v nodeTaints=%s events=%v",
		pod.Status.Phase, pod.Spec.NodeName, states, claims, nodeTaints(ctx), reasons)
}

// nodeTaints is every taint on every node, or "none".
func nodeTaints(ctx context.Context) string {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "(listing nodes: " + err.Error() + ")"
	}
	var out []string
	for _, node := range nodes.Items {
		for _, taint := range node.Spec.Taints {
			out = append(out, fmt.Sprintf("%s:%s=%s:%s", node.Name, taint.Key, taint.Value, taint.Effect))
		}
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, " ")
}
