// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"

	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

// minKubernetes matches the chart's kubeVersion.
const minKubernetes = "1.27.0"

// probeLabel marks the pods `check` creates, so a later run can remove any an
// interrupted one left behind.
const (
	probeLabelKey   = "app.kubernetes.io/name"
	probeLabelValue = "lv-preflight-probe"
	probeContainer  = "probe"
	hostRootMount   = "/host"
)

// defaultImageRepository is where the release workflow pushes the node agent.
const defaultImageRepository = "ghcr.io/uubk/local-volume-csi/node-agent"

type status string

const (
	statusOK   status = "ok"
	statusWarn status = "warn"
	statusFail status = "fail"
	statusSkip status = "skipped"
)

type finding struct {
	Check  string `json:"check"`
	Status status `json:"status"`
	Detail string `json:"detail"`
}

// nodeResult is one node's row. Report is nil when the probe did not run or
// did not finish; Probe then says why.
type nodeResult struct {
	Node   string                `json:"node"`
	Kernel finding               `json:"kernel"`
	Probe  finding               `json:"probe"`
	Report *preflight.NodeReport `json:"report,omitempty"`
}

type checkResult struct {
	Cluster []finding    `json:"cluster"`
	Nodes   []nodeResult `json:"nodes"`
}

// failures counts the findings that block installation.
func (r *checkResult) failures() int {
	n := 0
	for _, f := range r.Cluster {
		if f.Status == statusFail {
			n++
		}
	}
	for _, nr := range r.Nodes {
		for _, f := range nr.findings() {
			if f.Status == statusFail {
				n++
			}
		}
	}
	return n
}

// findings flattens a node's result. A filesystem that cannot back a pool is
// not a failure — most nodes have such filesystems — but an explicit
// --pool-path that the agent would refuse is.
func (nr *nodeResult) findings() []finding {
	out := []finding{nr.Kernel, nr.Probe}
	if nr.Report == nil {
		return out
	}
	// The kubelet-reported kernel is already a finding; the probe's own
	// reading only adds one when the two disagree.
	if !nr.Report.Kernel.Supported && nr.Kernel.Status != statusFail {
		out = append(out, finding{"kernel", statusFail, nr.Report.Kernel.Release})
	}
	for _, p := range nr.Report.PoolPaths {
		if p.Verdict != preflight.VerdictUsable {
			out = append(out, finding{"pool " + p.Path, statusFail, p.Verdict})
		}
	}
	return out
}

type checkOptions struct {
	namespace    string
	image        string
	storageClass string
	poolPaths    []string
	nodeSelector labels.Selector
	node         string
	timeout      time.Duration
	parallelism  int
	skipProbe    bool
	// pollInterval is how often a probe pod's status is read.
	pollInterval time.Duration
}

// defaultImage is the node agent released together with this lv-preflight.
// An unreleased build has no matching image and must be given one.
func defaultImage(v string) (string, error) {
	if v == "dev" || v == "" {
		return "", errors.New("this lv-preflight is an unreleased build; pass --image")
	}
	return defaultImageRepository + ":" + v, nil
}

func runCheck(ctx context.Context, cs kubernetes.Interface, opts checkOptions) (*checkResult, error) {
	res := &checkResult{}
	res.Cluster = append(res.Cluster, checkVersion(cs), checkStorageClass(ctx, cs, opts.storageClass))
	nsFinding := checkNamespace(ctx, cs, opts.namespace)
	res.Cluster = append(res.Cluster, nsFinding)

	nodes, err := selectNodes(ctx, cs, opts.nodeSelector, opts.node)
	if err != nil {
		return nil, err
	}
	for i := range nodes {
		res.Nodes = append(res.Nodes, nodeResult{
			Node:   nodes[i].Name,
			Kernel: kernelFromStatus(&nodes[i]),
			Probe:  finding{Check: "probe", Status: statusSkip, Detail: "--skip-probe"},
		})
	}
	if opts.skipProbe || len(nodes) == 0 {
		return res, nil
	}
	if nsFinding.Status == statusFail {
		for i := range res.Nodes {
			res.Nodes[i].Probe.Detail = "namespace check failed"
		}
		return res, nil
	}

	if err := cleanupProbePods(ctx, cs, opts.namespace); err != nil {
		for i := range res.Nodes {
			res.Nodes[i].Probe = finding{"probe", statusFail, fmt.Sprintf("removing earlier probe pods: %v", err)}
		}
		return res, nil
	}

	sem := make(chan struct{}, max(1, opts.parallelism))
	var wg sync.WaitGroup
	for i := range res.Nodes {
		wg.Add(1)
		go func(nr *nodeResult) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			nr.Probe, nr.Report = probeNode(ctx, cs, opts, nr.Node)
		}(&res.Nodes[i])
	}
	wg.Wait()
	return res, nil
}

func checkVersion(cs kubernetes.Interface) finding {
	f := finding{Check: "kubernetes version"}
	info, err := cs.Discovery().ServerVersion()
	if err != nil {
		f.Status, f.Detail = statusFail, err.Error()
		return f
	}
	v, err := utilversion.ParseGeneric(info.GitVersion)
	if err != nil {
		f.Status, f.Detail = statusFail, fmt.Sprintf("unparseable server version %q", info.GitVersion)
		return f
	}
	if v.AtLeast(utilversion.MustParseGeneric(minKubernetes)) {
		f.Status, f.Detail = statusOK, info.GitVersion
	} else {
		f.Status, f.Detail = statusFail, fmt.Sprintf("%s; %s or newer is required", info.GitVersion, minKubernetes)
	}
	return f
}

func checkStorageClass(ctx context.Context, cs kubernetes.Interface, name string) finding {
	f := finding{Check: "storage class " + name}
	if name == "" {
		f.Check, f.Status, f.Detail = "storage class", statusSkip, "no class name given"
		return f
	}
	sc, err := cs.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		f.Status, f.Detail = statusOK, "name is free"
	case err != nil:
		f.Status, f.Detail = statusWarn, err.Error()
	case sc.Provisioner == localcsi.DriverName:
		f.Status, f.Detail = statusOK, "already provided by this driver"
	default:
		f.Status = statusFail
		f.Detail = fmt.Sprintf("owned by %s; rename or omit the driver's class", sc.Provisioner)
	}
	return f
}

// podSecurityEnforce is the Pod Security Admission label. Anything but
// "privileged" rejects both the probe and the node agent.
const podSecurityEnforce = "pod-security.kubernetes.io/enforce"

func checkNamespace(ctx context.Context, cs kubernetes.Interface, name string) finding {
	f := finding{Check: "namespace " + name}
	ns, err := cs.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		f.Status, f.Detail = statusFail, "does not exist; create it or pass --namespace"
	case err != nil:
		f.Status, f.Detail = statusFail, err.Error()
	case ns.Labels[podSecurityEnforce] != "" && ns.Labels[podSecurityEnforce] != "privileged":
		f.Status = statusFail
		f.Detail = fmt.Sprintf("enforces Pod Security level %q; the node agent needs \"privileged\"",
			ns.Labels[podSecurityEnforce])
	default:
		f.Status, f.Detail = statusOK, "exists"
	}
	return f
}

// selectNodes returns the Linux nodes matching selector, or only the one
// named, sorted by name.
func selectNodes(ctx context.Context, cs kubernetes.Interface, selector labels.Selector, name string) ([]corev1.Node, error) {
	list, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing Nodes: %w", err)
	}
	var out []corev1.Node
	for _, n := range list.Items {
		if name != "" && n.Name != name {
			continue
		}
		if goos := n.Labels[corev1.LabelOSStable]; goos != "" && goos != "linux" {
			continue
		}
		if selector != nil && !selector.Matches(labels.Set(n.Labels)) {
			continue
		}
		out = append(out, n)
	}
	if name != "" && len(out) == 0 {
		return nil, fmt.Errorf("node %q not found among the selected Linux nodes", name)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// kernelFromStatus checks the kubelet-reported kernel, which is available
// even when the probe cannot run.
func kernelFromStatus(n *corev1.Node) finding {
	f := finding{Check: "kernel", Detail: n.Status.NodeInfo.KernelVersion}
	ok, err := preflight.KernelSupported(f.Detail)
	switch {
	case err != nil:
		f.Status = statusWarn
	case ok:
		f.Status = statusOK
	default:
		f.Status = statusFail
		f.Detail += "; " + preflight.MinKernel + " or newer is required"
	}
	return f
}

// cleanupProbePods deletes probe pods an interrupted run left behind. It lists
// and deletes one by one so the operator needs no deletecollection right.
func cleanupProbePods(ctx context.Context, cs kubernetes.Interface, namespace string) error {
	pods := cs.CoreV1().Pods(namespace)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: probeLabelKey + "=" + probeLabelValue})
	if err != nil {
		return err
	}
	for _, p := range list.Items {
		if err := pods.Delete(ctx, p.Name, deleteNow()); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func deleteNow() metav1.DeleteOptions {
	var zero int64
	return metav1.DeleteOptions{GracePeriodSeconds: &zero}
}

// probePod runs `node-agent probe` on one node with the access the node agent
// itself gets: privileged, with the host's root filesystem mounted. hostPID
// gives it the host's mountinfo at /proc/1. It tolerates every taint, since
// a tainted node may still be a storage node.
func probePod(opts checkOptions, node string) *corev1.Pod {
	args := []string{"probe", "--host-root=" + hostRootMount, "--node-name=" + node}
	for _, p := range opts.poolPaths {
		args = append(args, "--pool-path="+p)
	}
	privileged := true
	automount := false
	deadline := int64(opts.timeout.Seconds())
	hostPathType := corev1.HostPathDirectory
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: probeLabelValue + "-",
			Namespace:    opts.namespace,
			Labels: map[string]string{
				probeLabelKey:                  probeLabelValue,
				"app.kubernetes.io/managed-by": "lv-preflight",
			},
		},
		Spec: corev1.PodSpec{
			NodeName:                     node,
			RestartPolicy:                corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:        &deadline,
			HostPID:                      true,
			AutomountServiceAccountToken: &automount,
			Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:            probeContainer,
				Image:           opts.image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            args,
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
				VolumeMounts: []corev1.VolumeMount{{
					Name:             "host-root",
					MountPath:        hostRootMount,
					ReadOnly:         true,
					MountPropagation: ptrTo(corev1.MountPropagationHostToContainer),
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "host-root",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: "/", Type: &hostPathType,
				}},
			}},
		},
	}
}

func ptrTo[T any](v T) *T { return &v }

// probeNode creates the probe pod, waits for it to finish and parses its
// log. Every failure is a finding about the node, not an error: an admission
// denial or an image that will not pull is exactly what a preflight check
// exists to find.
func probeNode(ctx context.Context, cs kubernetes.Interface, opts checkOptions, node string) (finding, *preflight.NodeReport) {
	f := finding{Check: "probe", Status: statusFail}
	pods := cs.CoreV1().Pods(opts.namespace)
	pod, err := pods.Create(ctx, probePod(opts, node), metav1.CreateOptions{})
	if err != nil {
		f.Detail = "pod rejected: " + err.Error()
		return f, nil
	}
	defer func() {
		// The caller's context may be what ended the wait.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = pods.Delete(cctx, pod.Name, deleteNow())
	}()

	deadline := time.Now().Add(opts.timeout)
	for {
		state, detail := podState(pod)
		switch state {
		case podSucceeded:
			return readReport(ctx, cs, opts.namespace, pod.Name, node)
		case podFailed:
			if logs := podLog(ctx, cs, opts.namespace, pod.Name); logs != "" {
				detail += ": " + logs
			}
			f.Detail = detail
			return f, nil
		}
		if time.Now().After(deadline) {
			f.Detail = fmt.Sprintf("no result within %s (%s)", opts.timeout, detail)
			return f, nil
		}
		select {
		case <-ctx.Done():
			f.Detail = ctx.Err().Error()
			return f, nil
		case <-time.After(opts.pollInterval):
		}
		pod, err = pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			f.Detail = "reading probe pod: " + err.Error()
			return f, nil
		}
	}
}

type podPhase int

const (
	podPending podPhase = iota
	podSucceeded
	podFailed
)

// fatalWaitingReasons end the wait early: kubelet would retry them until the
// deadline without a different outcome.
var fatalWaitingReasons = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
}

// podState classifies a probe pod and describes where it is.
func podState(pod *corev1.Pod) (podPhase, string) {
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && fatalWaitingReasons[w.Reason] {
			return podFailed, strings.TrimSpace(w.Reason + ": " + w.Message)
		}
	}
	switch pod.Status.Phase {
	case corev1.PodSucceeded:
		return podSucceeded, ""
	case corev1.PodFailed:
		detail := strings.TrimSpace(pod.Status.Reason + " " + pod.Status.Message)
		for _, cs := range pod.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil {
				detail = strings.TrimSpace(fmt.Sprintf("%s exit %d %s", detail, t.ExitCode, t.Reason))
			}
		}
		return podFailed, "probe failed: " + detail
	}
	detail := string(pod.Status.Phase)
	if detail == "" {
		detail = "Pending"
	}
	for _, c := range pod.Status.Conditions {
		if c.Status != corev1.ConditionTrue && c.Message != "" {
			detail += ", " + c.Message
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			detail += ", " + w.Reason
		}
	}
	return podPending, detail
}

func podLog(ctx context.Context, cs kubernetes.Interface, namespace, name string) string {
	tail := int64(20)
	raw, err := cs.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{
		Container: probeContainer, TailLines: &tail,
	}).DoRaw(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readReport(ctx context.Context, cs kubernetes.Interface, namespace, name, node string) (finding, *preflight.NodeReport) {
	f := finding{Check: "probe", Status: statusFail}
	raw, err := cs.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{Container: probeContainer}).DoRaw(ctx)
	if err != nil {
		f.Detail = "reading probe log: " + err.Error()
		return f, nil
	}
	report, err := parseReport(raw)
	if err != nil {
		f.Detail = err.Error()
		return f, nil
	}
	if report.Node == "" {
		report.Node = node
	}
	f.Status, f.Detail = statusOK, "completed"
	return f, report
}

func parseReport(raw []byte) (*preflight.NodeReport, error) {
	var report preflight.NodeReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, fmt.Errorf("probe output is not a report (is --image a node agent of the same release?): %w", err)
	}
	return &report, nil
}

// errReported is returned once the failure has already been printed, so main
// exits non-zero without repeating it.
var errReported = errors.New("reported")

// runCheckCommand runs the checks, prints them and fails when any finding
// blocks installation, so the command can gate a script.
func runCheckCommand(ctx context.Context, cs kubernetes.Interface, opts checkOptions, output string, p painter, out io.Writer) error {
	res, err := runCheck(ctx, cs, opts)
	if err != nil {
		return err
	}
	if output == "json" {
		if err := renderCheckJSON(out, res); err != nil {
			return err
		}
		if n := res.failures(); n > 0 {
			return fmt.Errorf("%d blocking problem(s) found", n)
		}
		return nil
	}
	renderCheck(out, p, res)
	if n := res.failures(); n > 0 {
		fmt.Fprintf(out, "\n%s\n", p.paint(fmt.Sprintf("%d blocking problem(s) found", n), red))
		return errReported
	}
	fmt.Fprintf(out, "\n%s\n", p.paint("No blocking problems found.", green))
	return nil
}
