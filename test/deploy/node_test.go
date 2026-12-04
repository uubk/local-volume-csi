// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// hostRootMount finds the node-agent container's host-root volumeMount
// and returns its mountPath and mountPropagation.
func hostRootMount(t *testing.T, daemonset map[string]any) (mountPath, propagation string) {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(daemonset, "spec", "template", "spec", "containers")
	for _, entry := range containers {
		container := entry.(map[string]any)
		if name, _, _ := unstructured.NestedString(container, "name"); name != "node-agent" {
			continue
		}
		mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
		for _, m := range mounts {
			mount := m.(map[string]any)
			if name, _, _ := unstructured.NestedString(mount, "name"); name == "host-root" {
				mountPath, _, _ = unstructured.NestedString(mount, "mountPath")
				propagation, _, _ = unstructured.NestedString(mount, "mountPropagation")
				return mountPath, propagation
			}
		}
	}
	t.Fatalf("the node-agent container has no volumeMount named host-root")
	return "", ""
}

// TestNodeAgentReachesTheHostThroughOneRootMount pins the arrangement
// that lets a pool be created at any path without the chart knowing it:
// the host's / is mounted once, with propagation from the host so a
// filesystem mounted on the node later is visible, and --host-root names
// that mount so the agent resolves every API path under it. The two
// halves are separate strings in the template and nothing else ties them
// together, which is why the arg is compared against the mount rather
// than against a literal.
func TestNodeAgentReachesTheHostThroughOneRootMount(t *testing.T) {
	daemonset := object(t, loadBase(t), "DaemonSet/local-volume-csi-node")
	podSpec := []string{"spec", "template", "spec"}

	mountPath, propagation := hostRootMount(t, daemonset)
	if mountPath == "" || mountPath == "/" {
		t.Fatalf("host-root mountPath = %q; the host root must be mounted at a subdirectory, not over the container's own root", mountPath)
	}
	if propagation != "HostToContainer" {
		t.Errorf("host-root mountPropagation = %q, want HostToContainer; without it a pool filesystem "+
			"mounted on the node after the agent started is invisible until the pod restarts", propagation)
	}

	var hostRootArg string
	for _, arg := range containerArgs(t, daemonset, "node-agent", append(podSpec, "containers")...) {
		if v, ok := strings.CutPrefix(arg, "--host-root="); ok {
			hostRootArg = v
		}
	}
	if hostRootArg == "" {
		t.Fatalf("node-agent args carry no --host-root; the binary's default of / would resolve every pool path inside the container")
	}
	if hostRootArg != mountPath {
		t.Errorf("--host-root=%q but the host root is mounted at %q; the agent would look for pools in the wrong place", hostRootArg, mountPath)
	}

	volumes, _, _ := unstructured.NestedSlice(daemonset, append(podSpec, "volumes")...)
	var found bool
	for _, v := range volumes {
		volume := v.(map[string]any)
		if name, _, _ := unstructured.NestedString(volume, "name"); name != "host-root" {
			continue
		}
		found = true
		path, _, _ := unstructured.NestedString(volume, "hostPath", "path")
		hostType, _, _ := unstructured.NestedString(volume, "hostPath", "type")
		if path != "/" {
			t.Errorf("host-root hostPath.path = %q, want /", path)
		}
		if hostType != "Directory" {
			t.Errorf("host-root hostPath.type = %q, want Directory", hostType)
		}
	}
	if !found {
		t.Errorf("no volume named host-root in the DaemonSet")
	}
}

// TestNodeAgentWritesTheProjectionToTheHost keeps /etc/projects and
// /etc/projid on the host: both flags must point under the host root
// mount, because the binary's own defaults write into the container and
// succeed silently.
func TestNodeAgentWritesTheProjectionToTheHost(t *testing.T) {
	daemonset := object(t, loadBase(t), "DaemonSet/local-volume-csi-node")
	podSpec := []string{"spec", "template", "spec"}
	args := containerArgs(t, daemonset, "node-agent", append(podSpec, "containers")...)

	var projects, projid string
	for _, arg := range args {
		if v, ok := strings.CutPrefix(arg, "--projects-path="); ok {
			projects = v
		}
		if v, ok := strings.CutPrefix(arg, "--projid-path="); ok {
			projid = v
		}
	}
	if projects == "" || projid == "" {
		t.Fatalf("node-agent args %v must set BOTH --projects-path and --projid-path explicitly; "+
			"the defaults write into the container and succeed silently", args)
	}

	mountPath, _ := hostRootMount(t, daemonset)
	if !strings.HasPrefix(projects, mountPath+"/etc/") || !strings.HasPrefix(projid, mountPath+"/etc/") {
		t.Errorf("--projects-path=%q and --projid-path=%q must live under the host's /etc through the host root mount at %q",
			projects, projid, mountPath)
	}
}

// TestNoRenderMountsPoolDirectories is the regression guard for the
// arrangement this replaced: one hostPath per pool path, listed in a
// value nothing could keep in step with the pools actually created. Both
// the default render and the pool-enabled one must carry no such mount.
func TestNoRenderMountsPoolDirectories(t *testing.T) {
	for name, load := range map[string]func(*testing.T) map[string]map[string]any{
		"base":        loadBase,
		"all-enabled": loadAllEnabled,
	} {
		t.Run(name, func(t *testing.T) {
			daemonset := object(t, load(t), "DaemonSet/local-volume-csi-node")
			for mount := range nodeAgentMounts(t, daemonset) {
				if strings.HasPrefix(mount, "pool-dir-") || mount == "host-etc" {
					t.Errorf("the %s render mounts %q into the node-agent container; every host path "+
						"is reached through the host-root mount now", name, mount)
				}
			}
		})
	}
}

// TestNodeAgentCannotPatchNodes pins the explicit RBAC decision.
func TestNodeAgentCannotPatchNodes(t *testing.T) {
	role := object(t, loadBase(t), "ClusterRole/local-volume-csi-node")
	rules, found, err := unstructured.NestedSlice(role, "rules")
	if err != nil || !found {
		t.Fatalf("rules: found=%v err=%v", found, err)
	}

	forbidden := []string{"patch", "update", "create", "delete", "*"}
	var sawNodes bool
	for _, entry := range rules {
		rule := entry.(map[string]any)
		groups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")

		if !slices.Contains(groups, "") || !slices.Contains(resources, "nodes") {
			continue
		}
		sawNodes = true
		for _, verb := range forbidden {
			if slices.Contains(verbs, verb) {
				t.Errorf("the node ClusterRole grants %q on nodes; node mutation is kept "+
					"in ONE central ServiceAccount, not a pod on every node", verb)
			}
		}
	}
	if !sawNodes {
		t.Errorf("the node ClusterRole grants nothing on nodes; the agent reads its own Node object")
	}
}

// TestNodeDaemonSetSurvivesTheConditionsItExistsToResolve pins the
// three load-bearing settings.
func TestNodeDaemonSetSurvivesTheConditionsItExistsToResolve(t *testing.T) {
	daemonset := object(t, loadBase(t), "DaemonSet/local-volume-csi-node")
	podSpec := []string{"spec", "template", "spec"}

	priority, found, err := unstructured.NestedString(daemonset, append(podSpec, "priorityClassName")...)
	if err != nil || !found {
		t.Fatalf("priorityClassName: found=%v err=%v", found, err)
	}
	if priority != "system-node-critical" {
		t.Errorf("priorityClassName = %q, want system-node-critical", priority)
	}

	tolerations, found, err := unstructured.NestedSlice(daemonset, append(podSpec, "tolerations")...)
	if err != nil || !found {
		t.Fatalf("tolerations: found=%v err=%v", found, err)
	}
	keys := map[string]bool{}
	for _, entry := range tolerations {
		toleration := entry.(map[string]any)
		key, _, _ := unstructured.NestedString(toleration, "key")
		keys[key] = true
	}
	if !keys["localvolume.k8s.maxf.dev/out-of-space"] {
		t.Errorf("tolerations %v lack our own taint key; the DaemonSet controller does NOT "+
			"auto-tolerate custom taints, and without it the out-of-space recovery loop deadlocks", keys)
	}
	if !keys["node.kubernetes.io/disk-pressure"] {
		t.Errorf("tolerations %v lack node.kubernetes.io/disk-pressure", keys)
	}
}

// TestNodeAgentPublishesMountsBidirectionally pins the mount
// propagation the bind-mount publish path depends on, for the one
// volume every install has.
func TestNodeAgentPublishesMountsBidirectionally(t *testing.T) {
	mounts := nodeAgentMounts(t, object(t, loadBase(t), "DaemonSet/local-volume-csi-node"))

	propagation, ok := mounts["kubelet-dir"]
	if !ok {
		t.Fatalf("the node-agent container has no volumeMount named kubelet-dir")
	}
	if propagation != "Bidirectional" {
		t.Errorf("volumeMount \"kubelet-dir\" has mountPropagation %q, want Bidirectional; "+
			"otherwise the bind mount never reaches kubelet and the pod sees an empty volume",
			propagation)
	}
}

// nodeAgentMounts indexes the node-agent container's volumeMounts by
// name, mapping each to its mountPropagation ("" when unset).
func nodeAgentMounts(t *testing.T, daemonset map[string]any) map[string]string {
	t.Helper()

	containers, found, err := unstructured.NestedSlice(daemonset, "spec", "template", "spec", "containers")
	if err != nil || !found {
		t.Fatalf("DaemonSet containers: found=%v err=%v", found, err)
	}
	for _, entry := range containers {
		container := entry.(map[string]any)
		if name, _, _ := unstructured.NestedString(container, "name"); name != "node-agent" {
			continue
		}
		out := map[string]string{}
		mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
		for _, m := range mounts {
			mount := m.(map[string]any)
			name, _, _ := unstructured.NestedString(mount, "name")
			propagation, _, _ := unstructured.NestedString(mount, "mountPropagation")
			out[name] = propagation
		}
		return out
	}
	t.Fatalf("no container named node-agent in the DaemonSet")
	return nil
}

// TestNodeAgentResyncPeriodsAreValues pins the two agent cadences the e2e
// shortens. Unset, the chart passes neither flag, so the binary's default
// governs and a change to it reaches chart users; set, each value reaches
// its flag. test/e2e/values.yaml is rendered for real, because the suite
// waits on these cadences dozens of times and would otherwise fall back
// to the 60s default without any test noticing.
func TestNodeAgentResyncPeriodsAreValues(t *testing.T) {
	containers := []string{"spec", "template", "spec", "containers"}
	flags := []string{"--resync-period=", "--volume-resync-period="}

	base := object(t, loadBase(t), "DaemonSet/local-volume-csi-node")
	for _, arg := range containerArgs(t, base, "node-agent", containers...) {
		for _, flag := range flags {
			if strings.HasPrefix(arg, flag) {
				t.Errorf("the default render passes %s; with the value unset the binary's own default must govern", arg)
			}
		}
	}

	e2e := object(t, renderChart(t, "--values", filepath.Join("..", "e2e", "values.yaml")), "DaemonSet/local-volume-csi-node")
	args := containerArgs(t, e2e, "node-agent", containers...)
	for _, flag := range flags {
		var got string
		for _, arg := range args {
			if v, ok := strings.CutPrefix(arg, flag); ok {
				got = v
			}
		}
		if got == "" {
			t.Errorf("the e2e render passes no %s; the suite would wait on the %s default", flag, agent.DefaultResyncPeriod)
			continue
		}
		period, err := time.ParseDuration(got)
		if err != nil {
			t.Errorf("%s%s is not a duration: %v", flag, got, err)
			continue
		}
		if period >= agent.DefaultResyncPeriod {
			t.Errorf("%s%s is not shorter than the agent's default %s, so the e2e gains nothing from setting it", flag, got, agent.DefaultResyncPeriod)
		}
	}
}
