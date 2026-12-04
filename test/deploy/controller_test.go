// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// containerArgs returns one container's args from a pod template.
func containerArgs(t *testing.T, doc map[string]any, name string, path ...string) []string {
	t.Helper()
	containers, found, err := unstructured.NestedSlice(doc, path...)
	if err != nil || !found {
		t.Fatalf("%v: found=%v err=%v", path, found, err)
	}
	for _, entry := range containers {
		container, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("container entry is %T, not a map", entry)
		}
		got, _, _ := unstructured.NestedString(container, "name")
		if got != name {
			continue
		}
		args, _, _ := unstructured.NestedStringSlice(container, "args")
		return args
	}
	t.Fatalf("no container named %q under %v", name, path)
	return nil
}

// TestControllerEnablesLeaderElection is the single most important
// assertion in this package.
func TestControllerEnablesLeaderElection(t *testing.T) {
	deployment := object(t, loadBase(t), "Deployment/local-volume-csi-controller")
	args := containerArgs(t, deployment, "controller", "spec", "template", "spec", "containers")

	if !slices.Contains(args, "--leader-election=true") {
		t.Errorf("controller args %v lack --leader-election=true; the binary defaults it to FALSE", args)
	}
}

// TestControllerRunsTwoReplicasWithADisruptionBudget pins the availability argument.
func TestControllerRunsTwoReplicasWithADisruptionBudget(t *testing.T) {
	objects := loadBase(t)

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	replicas, found, err := unstructured.NestedInt64(deployment, "spec", "replicas")
	if err != nil || !found {
		t.Fatalf("spec.replicas: found=%v err=%v", found, err)
	}
	if replicas != 2 {
		t.Errorf("spec.replicas = %d, want 2", replicas)
	}

	pdb := object(t, objects, "PodDisruptionBudget/local-volume-csi-controller")
	minAvailable, found, err := unstructured.NestedInt64(pdb, "spec", "minAvailable")
	if err != nil || !found {
		t.Fatalf("PDB spec.minAvailable: found=%v err=%v", found, err)
	}
	if minAvailable != 1 {
		t.Errorf("PDB spec.minAvailable = %d, want 1", minAvailable)
	}
}

// TestProvisionerCarriesTheFlagsTheDriverDependsOn pins flags whose
// absence degrades rather than fails.
func TestProvisionerCarriesTheFlagsTheDriverDependsOn(t *testing.T) {
	deployment := object(t, loadBase(t), "Deployment/local-volume-csi-controller")
	args := containerArgs(t, deployment, "csi-provisioner", "spec", "template", "spec", "containers")

	for _, want := range []string{"--extra-create-metadata=true", "--enable-capacity=true", "--snapshot-orphan-sweep-interval=0"} {
		if !slices.Contains(args, want) {
			t.Errorf("csi-provisioner args %v lack %s", args, want)
		}
	}
}

// TestControllerLivenessDoesNotUseTheCSIProbe keeps liveness on healthz.Ping.
func TestControllerLivenessDoesNotUseTheCSIProbe(t *testing.T) {
	deployment := object(t, loadBase(t), "Deployment/local-volume-csi-controller")
	containers, _, _ := unstructured.NestedSlice(deployment, "spec", "template", "spec", "containers")

	for _, entry := range containers {
		container := entry.(map[string]any)
		name, _, _ := unstructured.NestedString(container, "name")
		probe, found, _ := unstructured.NestedMap(container, "livenessProbe")
		if !found {
			continue
		}
		path, found, _ := unstructured.NestedString(probe, "httpGet", "path")
		if !found {
			var kinds []string
			for kind := range probe {
				kinds = append(kinds, kind)
			}
			slices.Sort(kinds)
			t.Errorf("container %q has a livenessProbe that is not an httpGet (%v); an exec or "+
				"tcpSocket probe can reach the CSI Probe RPC exactly as an httpGet can, and "+
				"kubelet's answer to a failed liveness probe is a RESTART", name, kinds)
			continue
		}
		if path != "/healthz" {
			t.Errorf("container %q probes %q for liveness; only the manager's /healthz is safe", name, path)
		}
	}
}

// TestControllerRBACObjectsExistAndGrantPVCAccess pins the object graph
// no other test in this file touches: every assertion above reads the
// Deployment or the PDB, so a controller-rbac.yaml that silently failed
// to render fully -- a template error swallowed by a helm run, a
// typo'd "kind:", a chart bug that emits the ServiceAccount but drops
// the ClusterRoleBinding -- would satisfy every other test in this
// package while leaving the controller with a ServiceAccount that
// binds to nothing, or a role that grants nothing.
func TestControllerRBACObjectsExistAndGrantPVCAccess(t *testing.T) {
	objects := loadBase(t)

	for _, key := range []string{
		"ServiceAccount/local-volume-csi-controller",
		"ClusterRole/local-volume-csi-controller",
		"ClusterRoleBinding/local-volume-csi-controller",
		"Role/local-volume-csi-controller",
		"RoleBinding/local-volume-csi-controller",
	} {
		object(t, objects, key)
	}

	clusterRole := object(t, objects, "ClusterRole/local-volume-csi-controller")
	rules, found, err := unstructured.NestedSlice(clusterRole, "rules")
	if err != nil || !found {
		t.Fatalf("ClusterRole rules: found=%v err=%v", found, err)
	}

	var pvcVerbs []string
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(resources, "persistentvolumeclaims") {
			continue
		}
		pvcVerbs, _, _ = unstructured.NestedStringSlice(rule, "verbs")
		break
	}
	if !slices.Contains(pvcVerbs, "get") {
		t.Errorf(`ClusterRole grants %v on persistentvolumeclaims; missing "get", which the cache exclusion in cmd/controller's managerOptions depends on`, pvcVerbs)
	}
}

// TestControllerRBACGrantsUpdateOnPersistentVolumesForAdoption pins the
// one verb the adoption reconciler adds beyond what upstream's
// external-provisioner block already grants: this package's render
// assertions cover only the fields someone named, so an unasserted verb
// is an unprotected one -- exactly how "update" could be dropped again
// the next time this block is reconciled against a newer
// external-provisioner, silently breaking the adopted-at annotation
// write.
func TestControllerRBACGrantsUpdateOnPersistentVolumesForAdoption(t *testing.T) {
	objects := loadBase(t)

	clusterRole := object(t, objects, "ClusterRole/local-volume-csi-controller")
	rules, found, err := unstructured.NestedSlice(clusterRole, "rules")
	if err != nil || !found {
		t.Fatalf("ClusterRole rules: found=%v err=%v", found, err)
	}

	var pvVerbs []string
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(resources, "persistentvolumes") {
			continue
		}
		pvVerbs, _, _ = unstructured.NestedStringSlice(rule, "verbs")
		break
	}
	if !slices.Contains(pvVerbs, "update") {
		t.Errorf(`ClusterRole grants %v on persistentvolumes; missing "update", which the `+
			`adoption reconciler needs to write localvolume.k8s.maxf.dev/adopted-at onto the `+
			`PV after creating its LocalVolume`, pvVerbs)
	}
}

// pvcVerbs returns the verbs the controller ClusterRole grants on
// persistentvolumeclaims.
func pvcVerbs(t *testing.T, objects map[string]map[string]any) []string {
	t.Helper()

	clusterRole := object(t, objects, "ClusterRole/local-volume-csi-controller")
	rules, found, err := unstructured.NestedSlice(clusterRole, "rules")
	if err != nil || !found {
		t.Fatalf("ClusterRole rules: found=%v err=%v", found, err)
	}

	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(resources, "persistentvolumeclaims") {
			continue
		}
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
		return verbs
	}
	return nil
}

// Swap needs delete permission: PVC.spec.volumeName is immutable, so the
// reconciler cannot repoint the original claim at the replacement PV.
func TestControllerRBACGrantsDeleteOnPersistentVolumeClaimsForSwap(t *testing.T) {
	verbs := pvcVerbs(t, loadBase(t))
	if !slices.Contains(verbs, "delete") {
		t.Errorf(`ClusterRole grants %v on persistentvolumeclaims; missing "delete", which the `+
			`swap reconciler needs to delete the tenant's PVC before recreating it against the `+
			`replacement PV -- PVC.spec.volumeName is immutable and cannot be `+
			`repointed`, verbs)
	}
}

// TestControllerRBACGrantsCreateOnPersistentVolumeClaimsForSwap pins the
// second of the swap's two added verbs, for the same reason as "delete" above:
// an unasserted verb is an unprotected one. Missing "create" would silently break
// the step that recreates the tenant's PVC from the
// snapshot in LocalVolume.spec.swap -- the only record of how to rebuild
// it once step 3 above has already deleted the original.
func TestControllerRBACGrantsCreateOnPersistentVolumeClaimsForSwap(t *testing.T) {
	verbs := pvcVerbs(t, loadBase(t))
	if !slices.Contains(verbs, "create") {
		t.Errorf(`ClusterRole grants %v on persistentvolumeclaims; missing "create", which the `+
			`swap reconciler needs to recreate the tenant's PVC from the snapshot in `+
			`LocalVolume.spec.swap after step 3 deletes the original`, verbs)
	}
}

// clusterRoleVerbsFor returns the verbs the controller ClusterRole grants
// on the given resource (e.g. "localvolumes" or "localvolumes/status"),
// in the shape pvcVerbs above uses, or nil if no rule names it.
func clusterRoleVerbsFor(t *testing.T, objects map[string]map[string]any, resource string) []string {
	t.Helper()

	clusterRole := object(t, objects, "ClusterRole/local-volume-csi-controller")
	rules, found, err := unstructured.NestedSlice(clusterRole, "rules")
	if err != nil || !found {
		t.Fatalf("ClusterRole rules: found=%v err=%v", found, err)
	}

	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(resources, resource) {
			continue
		}
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
		return verbs
	}
	return nil
}

// TestControllerRBACGrantsPatchOnLocalVolumeStatusForRetained pins the first
// controller-side status write in this binary: internal/controller/retained merge-patches
// status.retainedAt and status.formerClaim onto a LocalVolume whose PV went
// Released with nothing coming to delete it.
func TestControllerRBACGrantsPatchOnLocalVolumeStatusForRetained(t *testing.T) {
	verbs := clusterRoleVerbsFor(t, loadBase(t), "localvolumes/status")
	if !slices.Contains(verbs, "patch") {
		t.Errorf(`ClusterRole grants %v on localvolumes/status; missing "patch", which `+
			`internal/controller/retained needs to write status.retainedAt and status.formerClaim`, verbs)
	}
}

// TestControllerRBACGrantsUpdateAndPatchOnLocalVolumesForTheReaperAndGC pins two
// verbs the reaper and legacy GC rely on without adding: both remove the
// node-cleanup finalizer through a main-resource update. Neither verb is new, which
// is exactly why this assertion exists — a grant already present for another
// consumer is a trap, since narrowing the block breaks them at a layer no test
// covers.
func TestControllerRBACGrantsUpdateAndPatchOnLocalVolumesForTheReaperAndGC(t *testing.T) {
	verbs := clusterRoleVerbsFor(t, loadBase(t), "localvolumes")
	for _, want := range []string{"update", "patch"} {
		if !slices.Contains(verbs, want) {
			t.Errorf(`ClusterRole grants %v on localvolumes; missing %q, which internal/controller/reaper `+
				`and internal/controller/legacygc need to remove the node-cleanup finalizer`,
				verbs, want)
		}
	}
	statusVerbs := clusterRoleVerbsFor(t, loadBase(t), "localvolumes/status")
	if !slices.Contains(statusVerbs, "patch") {
		t.Errorf(`ClusterRole grants %v on localvolumes/status; missing "patch", which `+
			`internal/controller/reaper needs beside internal/controller/retained`, statusVerbs)
	}
}

// TestControllerRBACGrantsPatchOnNodesForTheExhaustionReconciler pins the one new
// verb exhaustion handling adds: internal/controller/exhaustion writes
// the out-of-space taint, the cluster-autoscaler scale-down-disabled
// annotation and its ownership marker on Node objects through a merge
// patch under an optimistic lock. No other verb on nodes is added --
// "update" in particular is not, because the write is a patch by design.
func TestControllerRBACGrantsPatchOnNodesForTheExhaustionReconciler(t *testing.T) {
	verbs := clusterRoleVerbsFor(t, loadBase(t), "nodes")
	if !slices.Contains(verbs, "patch") {
		t.Errorf(`ClusterRole grants %v on nodes; missing "patch", which internal/controller/exhaustion needs `+
			`for the out-of-space taint and the scale-down annotation`, verbs)
	}
	for _, forbidden := range []string{"update", "create", "delete", "*"} {
		if slices.Contains(verbs, forbidden) {
			t.Errorf(`ClusterRole grants %q on nodes; only "patch" is needed and granted`, forbidden)
		}
	}
}

// TestControllerToleratesItsOwnOutOfSpaceTaint pins the
// unconditional toleration in EVERY render. Without it, NoExecute on a
// single-node cluster deletes the controller pod that set the taint,
// its replacement pends behind the same taint, and nothing can ever
// remove it.
func TestControllerToleratesItsOwnOutOfSpaceTaint(t *testing.T) {
	for name, load := range map[string]func(*testing.T) map[string]map[string]any{
		"base": loadBase, "all-enabled": loadAllEnabled, "cert-manager": loadCertManager, "webhook-disabled": loadWebhookDisabled,
	} {
		t.Run(name, func(t *testing.T) {
			deployment := object(t, load(t), "Deployment/local-volume-csi-controller")
			tolerations, found, err := unstructured.NestedSlice(deployment, "spec", "template", "spec", "tolerations")
			if err != nil || !found {
				t.Fatalf("tolerations: found=%v err=%v -- the controller renders NO tolerations, so NoExecute evicts it", found, err)
			}
			var ours bool
			for _, entry := range tolerations {
				toleration := entry.(map[string]any)
				key, _, _ := unstructured.NestedString(toleration, "key")
				operator, _, _ := unstructured.NestedString(toleration, "operator")
				if key == "localvolume.k8s.maxf.dev/out-of-space" && operator == "Exists" {
					ours = true
				}
			}
			if !ours {
				t.Errorf("tolerations %v lack {key: localvolume.k8s.maxf.dev/out-of-space, operator: Exists}", tolerations)
			}
		})
	}
}

// The controller serves the admission webhook, so it must not run as BestEffort, and
// nothing in its pod needs privileges.
func TestControllerPodIsHardenedAndRequestsResources(t *testing.T) {
	deployment := object(t, loadBase(t), "Deployment/local-volume-csi-controller")
	podSpec, found, err := unstructured.NestedMap(deployment, "spec", "template", "spec")
	if err != nil || !found {
		t.Fatalf("pod spec: found=%v err=%v", found, err)
	}
	want := func(where string, object map[string]any, value any, path ...string) {
		t.Helper()
		got, _, _ := unstructured.NestedFieldNoCopy(object, path...)
		if !reflect.DeepEqual(got, value) {
			t.Errorf("%s %s = %v, want %v", where, strings.Join(path, "."), got, value)
		}
	}

	want("pod", podSpec, "system-cluster-critical", "priorityClassName")
	want("pod", podSpec, true, "securityContext", "runAsNonRoot")
	want("pod", podSpec, "RuntimeDefault", "securityContext", "seccompProfile", "type")

	containers, _, _ := unstructured.NestedSlice(podSpec, "containers")
	if len(containers) != 3 {
		t.Fatalf("%d containers, want the controller and its two sidecars", len(containers))
	}
	for _, entry := range containers {
		container := entry.(map[string]any)
		name, _, _ := unstructured.NestedString(container, "name")
		want(name, container, false, "securityContext", "allowPrivilegeEscalation")
		want(name, container, true, "securityContext", "readOnlyRootFilesystem")
		want(name, container, []any{"ALL"}, "securityContext", "capabilities", "drop")
		for _, resource := range []string{"cpu", "memory"} {
			if v, _, _ := unstructured.NestedString(container, "resources", "requests", resource); v == "" {
				t.Errorf("%s requests no %s", name, resource)
			}
		}
	}
}
