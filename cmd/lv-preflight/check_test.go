// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	apimachineryversion "k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

func checkNode(name, kernel string, lbls map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls},
		Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KernelVersion: kernel}},
	}
}

func fakeCluster(t *testing.T, gitVersion string, objs ...runtime.Object) *fake.Clientset {
	t.Helper()
	cs := fake.NewClientset(objs...)
	cs.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &apimachineryversion.Info{GitVersion: gitVersion}
	return cs
}

func testOptions() checkOptions {
	return checkOptions{
		namespace: "kube-system", image: "example/node-agent:1", storageClass: "local-path",
		timeout: time.Second, parallelism: 2, pollInterval: time.Millisecond,
	}
}

func TestCheckVersion(t *testing.T) {
	for v, want := range map[string]status{
		"v1.27.0":       statusOK,
		"v1.31.4+k3s1":  statusOK,
		"v1.26.15":      statusFail,
		"not-a-version": statusFail,
	} {
		if got := checkVersion(fakeCluster(t, v)); got.Status != want {
			t.Errorf("%s: %+v, want %s", v, got, want)
		}
	}
}

func TestCheckStorageClass(t *testing.T) {
	ctx := context.Background()
	other := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "local-path"}, Provisioner: "rancher.io/local-path"}
	ours := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "local-path"}, Provisioner: localcsi.DriverName}

	if f := checkStorageClass(ctx, fakeCluster(t, "v1.30.0"), "local-path"); f.Status != statusOK {
		t.Errorf("free name: %+v", f)
	}
	if f := checkStorageClass(ctx, fakeCluster(t, "v1.30.0", ours), "local-path"); f.Status != statusOK {
		t.Errorf("our class: %+v", f)
	}
	f := checkStorageClass(ctx, fakeCluster(t, "v1.30.0", other), "local-path")
	if f.Status != statusFail || !strings.Contains(f.Detail, "rancher.io/local-path") {
		t.Errorf("taken name: %+v", f)
	}
	if f := checkStorageClass(ctx, fakeCluster(t, "v1.30.0", other), ""); f.Status != statusSkip {
		t.Errorf("no name: %+v", f)
	}
}

func TestCheckNamespace(t *testing.T) {
	ctx := context.Background()
	ns := func(level string) *corev1.Namespace {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
		if level != "" {
			n.Labels = map[string]string{podSecurityEnforce: level}
		}
		return n
	}
	tests := []struct {
		name string
		objs []runtime.Object
		want status
	}{
		{"missing", nil, statusFail},
		{"unlabelled", []runtime.Object{ns("")}, statusOK},
		{"privileged", []runtime.Object{ns("privileged")}, statusOK},
		{"baseline", []runtime.Object{ns("baseline")}, statusFail},
	}
	for _, tt := range tests {
		if f := checkNamespace(ctx, fakeCluster(t, "v1.30.0", tt.objs...), "kube-system"); f.Status != tt.want {
			t.Errorf("%s: %+v, want %s", tt.name, f, tt.want)
		}
	}
}

func TestSelectNodes(t *testing.T) {
	ctx := context.Background()
	cs := fakeCluster(t, "v1.30.0",
		checkNode("b", "6.1.0", map[string]string{corev1.LabelOSStable: "linux", "storage": "yes"}),
		checkNode("a", "6.1.0", map[string]string{corev1.LabelOSStable: "linux"}),
		checkNode("win", "10.0", map[string]string{corev1.LabelOSStable: "windows"}),
		checkNode("unlabelled", "6.1.0", nil),
	)
	names := func(nodes []corev1.Node) string {
		var s []string
		for _, n := range nodes {
			s = append(s, n.Name)
		}
		return strings.Join(s, ",")
	}

	all, err := selectNodes(ctx, cs, labels.Everything(), "")
	if err != nil || names(all) != "a,b,unlabelled" {
		t.Errorf("all = %s, %v", names(all), err)
	}
	sel, _ := labels.Parse("storage=yes")
	if got, _ := selectNodes(ctx, cs, sel, ""); names(got) != "b" {
		t.Errorf("selector = %s", names(got))
	}
	if got, _ := selectNodes(ctx, cs, labels.Everything(), "a"); names(got) != "a" {
		t.Errorf("--node a = %s", names(got))
	}
	if _, err := selectNodes(ctx, cs, labels.Everything(), "win"); err == nil {
		t.Error("--node naming a Windows node succeeded")
	}
}

func TestKernelFromStatus(t *testing.T) {
	for kernel, want := range map[string]status{
		"6.8.0-45-generic": statusOK,
		"5.10.0":           statusFail,
		"":                 statusWarn,
	} {
		if f := kernelFromStatus(checkNode("n", kernel, nil)); f.Status != want {
			t.Errorf("%q: %+v, want %s", kernel, f, want)
		}
	}
}

func TestProbePod(t *testing.T) {
	opts := testOptions()
	opts.poolPaths = []string{"/srv/a/default", "/srv/b/default"}
	opts.timeout = 90 * time.Second
	pod := probePod(opts, "node-1")

	if pod.Namespace != "kube-system" || pod.Labels[probeLabelKey] != probeLabelValue {
		t.Errorf("metadata = %+v", pod.ObjectMeta)
	}
	s := pod.Spec
	if s.NodeName != "node-1" || !s.HostPID || s.RestartPolicy != corev1.RestartPolicyNever ||
		*s.ActiveDeadlineSeconds != 90 || *s.AutomountServiceAccountToken {
		t.Errorf("spec = %+v", s)
	}
	if len(s.Tolerations) != 1 || s.Tolerations[0].Operator != corev1.TolerationOpExists || s.Tolerations[0].Key != "" {
		t.Errorf("tolerations = %+v, want one that tolerates everything", s.Tolerations)
	}
	c := s.Containers[0]
	if c.Image != opts.image || !*c.SecurityContext.Privileged {
		t.Errorf("container = %+v", c)
	}
	wantArgs := "probe --host-root=/host --node-name=node-1 --pool-path=/srv/a/default --pool-path=/srv/b/default"
	if got := strings.Join(c.Args, " "); got != wantArgs {
		t.Errorf("args = %s, want %s", got, wantArgs)
	}
	if m := c.VolumeMounts[0]; m.MountPath != "/host" || !m.ReadOnly || *m.MountPropagation != corev1.MountPropagationHostToContainer {
		t.Errorf("mount = %+v", m)
	}
	if v := s.Volumes[0]; v.HostPath == nil || v.HostPath.Path != "/" {
		t.Errorf("volume = %+v", v)
	}
}

func TestPodState(t *testing.T) {
	waiting := func(reason string) corev1.PodStatus {
		return corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "msg"}},
		}}}
	}
	tests := []struct {
		name   string
		status corev1.PodStatus
		want   podPhase
		detail string
	}{
		{"new", corev1.PodStatus{}, podPending, "Pending"},
		{"creating", waiting("ContainerCreating"), podPending, "ContainerCreating"},
		{"pull backoff", waiting("ImagePullBackOff"), podFailed, "ImagePullBackOff: msg"},
		{"succeeded", corev1.PodStatus{Phase: corev1.PodSucceeded}, podSucceeded, ""},
		{"deadline", corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded"}, podFailed, "DeadlineExceeded"},
		{"exit", corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
		}}}, podFailed, "exit 1 Error"},
		{"unschedulable", corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "node(s) had untolerated taint",
		}}}, podPending, "untolerated taint"},
	}
	for _, tt := range tests {
		pod := &corev1.Pod{Status: tt.status}
		got, detail := podState(pod)
		if got != tt.want || !strings.Contains(detail, tt.detail) {
			t.Errorf("%s: %v %q, want %v containing %q", tt.name, got, detail, tt.want, tt.detail)
		}
	}
}

// setStatusOnCreate makes the fake API server report status on every probe
// pod it creates, as kubelet would.
func setStatusOnCreate(cs *fake.Clientset, status corev1.PodStatus) {
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		pod.Name = pod.GenerateName + "x"
		pod.Status = status
		return false, nil, nil
	})
}

func probePods(t *testing.T, cs *fake.Clientset) []corev1.Pod {
	t.Helper()
	list, err := cs.CoreV1().Pods("kube-system").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestProbeNodeReportsAdmissionDenial(t *testing.T) {
	cs := fakeCluster(t, "v1.30.0")
	cs.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "",
			errors.New(`violates PodSecurity "baseline:latest": privileged`))
	})
	f, report := probeNode(context.Background(), cs, testOptions(), "n1")
	if f.Status != statusFail || report != nil || !strings.Contains(f.Detail, "pod rejected") ||
		!strings.Contains(f.Detail, "PodSecurity") {
		t.Errorf("finding = %+v", f)
	}
}

func TestProbeNodeReportsImagePullAndDeletesPod(t *testing.T) {
	cs := fakeCluster(t, "v1.30.0")
	setStatusOnCreate(cs, corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}},
	}}})
	f, _ := probeNode(context.Background(), cs, testOptions(), "n1")
	if f.Status != statusFail || !strings.Contains(f.Detail, "ImagePullBackOff: not found") {
		t.Errorf("finding = %+v", f)
	}
	if pods := probePods(t, cs); len(pods) != 0 {
		t.Errorf("%d probe pods left behind", len(pods))
	}
}

func TestProbeNodeTimesOut(t *testing.T) {
	cs := fakeCluster(t, "v1.30.0")
	setStatusOnCreate(cs, corev1.PodStatus{Phase: corev1.PodPending})
	opts := testOptions()
	opts.timeout = 20 * time.Millisecond
	f, _ := probeNode(context.Background(), cs, opts, "n1")
	if f.Status != statusFail || !strings.Contains(f.Detail, "no result within") {
		t.Errorf("finding = %+v", f)
	}
	if pods := probePods(t, cs); len(pods) != 0 {
		t.Errorf("%d probe pods left behind", len(pods))
	}
}

func TestParseReportRejectsNonJSON(t *testing.T) {
	// The fake clientset's log body; a wrong image prints something similar.
	if _, err := parseReport([]byte("fake logs")); err == nil {
		t.Error("parseReport accepted non-JSON")
	}
	r, err := parseReport([]byte(`{"node":"n1","kernel":{"release":"6.1","supported":true},"filesystems":[]}` + "\n"))
	if err != nil || r.Node != "n1" || !r.Kernel.Supported {
		t.Errorf("parseReport = %+v, %v", r, err)
	}
}

func TestRunCheckRemovesLeftoverProbePods(t *testing.T) {
	leftover := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "lv-preflight-probe-old", Namespace: "kube-system",
		Labels: map[string]string{probeLabelKey: probeLabelValue},
	}}
	unrelated := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system"}}
	cs := fakeCluster(t, "v1.30.0",
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		checkNode("n1", "6.1.0", nil), leftover, unrelated)
	setStatusOnCreate(cs, corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded"})

	res, err := runCheck(context.Background(), cs, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	pods := probePods(t, cs)
	if len(pods) != 1 || pods[0].Name != "coredns" {
		t.Errorf("pods after run = %+v, want only coredns", pods)
	}
	if len(res.Nodes) != 1 || res.Nodes[0].Probe.Status != statusFail {
		t.Errorf("nodes = %+v", res.Nodes)
	}
}

func TestRunCheckSkipsProbesWithoutNamespace(t *testing.T) {
	cs := fakeCluster(t, "v1.30.0", checkNode("n1", "6.1.0", nil))
	created := false
	cs.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		created = true
		return false, nil, nil
	})
	res, err := runCheck(context.Background(), cs, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if created || res.Nodes[0].Probe.Status != statusSkip {
		t.Errorf("probe ran without a namespace: %+v", res.Nodes[0].Probe)
	}
	if res.failures() != 1 {
		t.Errorf("failures = %d, want 1 (the namespace)", res.failures())
	}
}

func TestFailuresCountBlockingFindingsOnly(t *testing.T) {
	res := &checkResult{
		Cluster: []finding{{"a", statusOK, ""}, {"b", statusWarn, ""}, {"c", statusFail, ""}},
		Nodes: []nodeResult{{
			Node:   "n1",
			Kernel: finding{"kernel", statusOK, "6.1"},
			Probe:  finding{"probe", statusOK, ""},
			Report: &preflight.NodeReport{
				Kernel: preflight.Kernel{Release: "6.1", Supported: true},
				// An ext4 root is normal and blocks nothing.
				Filesystems: []preflight.Filesystem{{MountPoint: "/", FSType: "ext4", Verdict: "NotXFS"}},
				PoolPaths: []preflight.PoolPath{
					{Path: "/srv/ok", Verdict: preflight.VerdictUsable},
					{Path: "/srv/bad", Verdict: "PoolPathInsecureMode"},
				},
			},
		}},
	}
	if got := res.failures(); got != 2 {
		t.Errorf("failures = %d, want 2 (cluster c, pool /srv/bad)", got)
	}
}

func TestRenderCheck(t *testing.T) {
	res := &checkResult{
		Cluster: []finding{{"kubernetes version", statusOK, "v1.31.0"}},
		Nodes: []nodeResult{
			{Node: "n1", Kernel: finding{"kernel", statusOK, "6.1.0"}, Probe: finding{"probe", statusOK, "completed"},
				Report: &preflight.NodeReport{Filesystems: []preflight.Filesystem{
					{MountPoint: "/", Source: "/dev/sda1", FSType: "ext4", Verdict: "NotXFS", Remedy: "use XFS",
						Holds: []string{"/", "/var/lib/kubelet"}},
					{MountPoint: "/var/lib/kubelet", Source: "/dev/sdc", FSType: "xfs", Verdict: "Usable",
						Holds: []string{"/var/log", "/var/lib/kubelet"}},
					{MountPoint: "/srv/data", Source: "/dev/sdb", FSType: "xfs", Verdict: "QuotaEnforcementDisabled",
						Remedy: "xfs_quota -x -c 'enable -p' /srv/data",
						Suggestion: &preflight.Suggestion{Path: "/srv/data/default", State: preflight.SuggestionMissing,
							Command: "install -d -o root -g root -m 0700 /srv/data/default"}},
				}}},
			{Node: "n2", Kernel: finding{"kernel", statusOK, "6.1.0"}, Probe: finding{"probe", statusFail, "ImagePullBackOff"}},
		},
	}
	var buf bytes.Buffer
	renderCheck(&buf, false, res)
	out := buf.String()
	for _, want := range []string{
		"kubernetes version", "v1.31.0",
		"n2", "ImagePullBackOff",
		"/srv/data/default (Missing)",
		"/var/log,/var/lib/kubelet", // the SHARED WITH column
		"/srv/data: xfs_quota -x -c 'enable -p' /srv/data",
		"/srv/data/default: install -d -o root -g root -m 0700 /srv/data/default",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "use XFS") || strings.Contains(out, "/,/var/lib/kubelet") {
		t.Errorf("output repeats the non-XFS remedy:\n%s", out)
	}

	buf.Reset()
	if err := renderCheckJSON(&buf, res); err != nil {
		t.Fatal(err)
	}
	var round checkResult
	if err := json.Unmarshal(buf.Bytes(), &round); err != nil || len(round.Nodes) != 2 ||
		round.Nodes[0].Report.Filesystems[2].Suggestion.Path != "/srv/data/default" {
		t.Errorf("JSON round trip = %+v, %v", round, err)
	}
}

func TestDefaultImage(t *testing.T) {
	if _, err := defaultImage("dev"); err == nil {
		t.Error("dev build got a default image")
	}
	if got, _ := defaultImage("0.2.0"); got != "ghcr.io/uubk/local-volume-csi/node-agent:0.2.0" {
		t.Errorf("defaultImage = %s", got)
	}
}

func TestRunAcceptsFlagsAfterTheSubcommand(t *testing.T) {
	var out bytes.Buffer
	// --version returns before any kubeconfig is read, so it shows the flag
	// after "check" was parsed.
	if err := run([]string{"check", "--version"}, &out); err != nil || !strings.HasPrefix(out.String(), "lv-preflight ") {
		t.Errorf("run(check --version) = %v, %q", err, out.String())
	}
	if err := run([]string{"--kubeconfig", "/nonexistent", "check", "status"}, &out); !errors.Is(err, errUsage) {
		t.Errorf("two subcommands: err = %v, want usage", err)
	}
	if err := run([]string{"check", "--pool-path", "relative"}, &out); err == nil {
		t.Error("relative --pool-path accepted")
	}
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// Colors must not move a column: with the escapes removed, the colored table
// is the plain one.
func TestRenderCheckColorKeepsAlignment(t *testing.T) {
	res := &checkResult{
		Cluster: []finding{{"kubernetes version", statusOK, "v1.31.0"}, {"storage class local-path", statusFail, "taken"}},
		Nodes: []nodeResult{{Node: "mars", Kernel: finding{"kernel", statusOK, "6.18.65-talos"},
			Probe: finding{"probe", statusOK, "completed"},
			Report: &preflight.NodeReport{Filesystems: []preflight.Filesystem{
				{MountPoint: "/var", FSType: "xfs", Verdict: "Usable", Holds: []string{"/var/lib/kubelet"}},
				{MountPoint: "/var/mnt/local-volume", FSType: "xfs", Verdict: "QuotaAccountingDisabled", Remedy: "remount"},
			}}}},
	}
	var plainOut, colorOut bytes.Buffer
	renderCheck(&plainOut, false, res)
	renderCheck(&colorOut, true, res)
	if !ansi.MatchString(colorOut.String()) {
		t.Fatal("colored output has no escapes")
	}
	if ansi.MatchString(plainOut.String()) {
		t.Fatal("plain output has escapes")
	}
	if got := ansi.ReplaceAllString(colorOut.String(), ""); got != plainOut.String() {
		t.Errorf("colored output differs once escapes are removed:\n%s\nwant:\n%s", got, plainOut.String())
	}
}

func TestUseColor(t *testing.T) {
	var buf bytes.Buffer
	for mode, want := range map[string]painter{"always": true, "never": false, "auto": false} {
		// auto on a buffer: not a terminal.
		if got, err := useColor(mode, &buf); err != nil || got != want {
			t.Errorf("useColor(%s) = %v, %v; want %v", mode, got, err, want)
		}
	}
	if _, err := useColor("sometimes", &buf); err == nil {
		t.Error("useColor accepted an unknown mode")
	}
}

func TestRunCheckCommandSummary(t *testing.T) {
	cs := fakeCluster(t, "v1.30.0", &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}})
	opts := testOptions()
	var out bytes.Buffer
	if err := runCheckCommand(context.Background(), cs, opts, "table", false, &out); err != nil {
		t.Fatalf("clean cluster: %v", err)
	}
	if !strings.HasSuffix(out.String(), "\n\nNo blocking problems found.\n") {
		t.Errorf("clean summary:\n%s", out.String())
	}

	cs = fakeCluster(t, "v1.26.0", &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}})
	out.Reset()
	if err := runCheckCommand(context.Background(), cs, opts, "table", false, &out); !errors.Is(err, errReported) {
		t.Fatalf("old cluster: err = %v, want errReported", err)
	}
	if !strings.HasSuffix(out.String(), "\n\n1 blocking problem(s) found\n") {
		t.Errorf("failure summary:\n%s", out.String())
	}

	out.Reset()
	err := runCheckCommand(context.Background(), cs, opts, "json", false, &out)
	if err == nil || errors.Is(err, errReported) || strings.Contains(out.String(), "blocking") {
		t.Errorf("json: err = %v, output carries the summary: %t", err, strings.Contains(out.String(), "blocking"))
	}
}
