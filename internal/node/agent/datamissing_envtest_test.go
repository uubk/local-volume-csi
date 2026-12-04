// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// setNodePoolLabel writes or, with an empty value, removes the label
// provisionFixture's pool selects its node by.
func setNodePoolLabel(t *testing.T, nodeName, value string) {
	t.Helper()
	var node corev1.Node
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		t.Fatalf("reading Node %s: %v", nodeName, err)
	}
	if value == "" {
		delete(node.Labels, "pool")
	} else {
		node.Labels["pool"] = value
	}
	if err := envClient.Update(envtestCtx, &node); err != nil {
		t.Fatalf("relabelling Node %s: %v", nodeName, err)
	}
}

// requireDataMissing asserts the volume is terminally Failed and, the assertion
// that matters, that nothing was recreated at its path.
func requireDataMissing(t *testing.T, name, path string) {
	t.Helper()
	got := getVolume(t, name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Errorf("phase = %q, want Failed", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil || condition.Reason != ReasonVolumeDataMissing {
		t.Errorf("Ready condition = %+v, want reason %s", condition, ReasonVolumeDataMissing)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("stat %s = %v, want not-exist: the lost volume was recreated empty", path, err)
	}
}

// Every recoverable fault overwrites the phase with Pending, so the phase cannot
// be what says a volume held data. Each case provisions for real, moves the volume
// to the phase under test, faults it once, and only then loses the directory.
func TestALostVolumeIsNotRecreatedAfterAFault(t *testing.T) {
	requireEnvtest(t)

	phases := []struct {
		name  string
		phase v1alpha1.VolumePhase
		mark  func(*v1alpha1.LocalVolume)
	}{
		{name: "ready", phase: v1alpha1.VolumePhaseReady, mark: func(*v1alpha1.LocalVolume) {}},
		{name: "retained", phase: v1alpha1.VolumePhaseRetained, mark: func(v *v1alpha1.LocalVolume) {
			now := metav1.Now()
			v.Status.Phase, v.Status.RetainedAt = v1alpha1.VolumePhaseRetained, &now
		}},
		{name: "orphaned", phase: v1alpha1.VolumePhaseOrphaned, mark: func(v *v1alpha1.LocalVolume) {
			now := metav1.Now()
			v.Status.Phase, v.Status.OrphanedAt = v1alpha1.VolumePhaseOrphaned, &now
		}},
	}
	faults := []struct {
		name, reason string
		inject       func(t *testing.T, poolFS *fakeFilesystem, poolRoot, nodeName, poolName string) (heal func())
	}{
		{
			name: "pool-unusable", reason: ReasonFilesystemError,
			inject: func(_ *testing.T, poolFS *fakeFilesystem, poolRoot, _, _ string) func() {
				healthy := poolFS.results[poolRoot]
				poolFS.results[poolRoot] = fakeResult{err: errors.New("injected: filesystem not mounted")}
				return func() { poolFS.results[poolRoot] = healthy }
			},
		},
		{
			name: "pool-not-found", reason: ReasonPoolNotFound,
			inject: func(t *testing.T, _ *fakeFilesystem, _, nodeName, poolName string) func() {
				setNodePoolLabel(t, nodeName, "")
				return func() { setNodePoolLabel(t, nodeName, poolName) }
			},
		},
	}

	rangeStart := uint32(30000)
	for _, p := range phases {
		for _, fault := range faults {
			t.Run(p.name+"/"+fault.name, func(t *testing.T) {
				suffix := "lost-" + p.name + "-" + fault.name
				poolRoot, nodeName, poolName, poolFS := provisionFixture(t, suffix, rangeStart, rangeStart+99)
				rangeStart += 100
				path := filepath.Join(poolRoot, "pvc-"+suffix)
				volume := createVolume(t, newVolume("pvc-"+suffix, nodeName, poolName, path, 1<<30))
				r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)

				reconcileVolume(t, r, volume.Name)
				provisioned := getVolume(t, volume.Name)
				if provisioned.Status.Phase != v1alpha1.VolumePhaseReady {
					t.Fatalf("precondition: phase = %q, want Ready", provisioned.Status.Phase)
				}
				p.mark(&provisioned)
				if err := envClient.Status().Update(envtestCtx, &provisioned); err != nil {
					t.Fatalf("marking the volume %s: %v", p.phase, err)
				}

				heal := fault.inject(t, poolFS, poolRoot, nodeName, poolName)
				reconcileVolume(t, r, volume.Name)
				faulted := getVolume(t, volume.Name)
				if condition := volumeReadyCondition(t, faulted); faulted.Status.Phase != v1alpha1.VolumePhasePending ||
					condition == nil || condition.Reason != fault.reason {
					t.Fatalf("precondition: phase = %q, condition = %+v, want Pending/%s",
						faulted.Status.Phase, condition, fault.reason)
				}

				// The pool comes back as a blank disk: neither the directory nor .meta.
				for _, gone := range []string{path, volumefs.MetaDir(poolRoot)} {
					if err := os.RemoveAll(gone); err != nil {
						t.Fatal(err)
					}
				}
				heal()
				reconcileVolume(t, r, volume.Name)

				requireDataMissing(t, volume.Name, path)
			})
		}
	}
}

// The other half of the guard: a volume that was never provisioned has no data to
// lose, however many times, and at whichever step, its first provision faults.
func TestAFirstProvisionThatFaultsStillSucceeds(t *testing.T) {
	requireEnvtest(t)

	for i, tc := range []struct {
		name string
		// inject breaks the pass and returns what repairs it.
		inject func(t *testing.T, fs *fakeVolumeFilesystem, poolFS *fakeFilesystem, poolRoot string) (heal func())
	}{
		{
			name: "before-the-directory",
			inject: func(_ *testing.T, _ *fakeVolumeFilesystem, poolFS *fakeFilesystem, poolRoot string) func() {
				healthy := poolFS.results[poolRoot]
				poolFS.results[poolRoot] = fakeResult{err: errors.New("injected: filesystem not mounted")}
				return func() { poolFS.results[poolRoot] = healthy }
			},
		},
		{
			name: "after-the-directory",
			inject: func(_ *testing.T, fs *fakeVolumeFilesystem, _ *fakeFilesystem, _ string) func() {
				fs.limitsErr = errors.New("injected: quotactl failed")
				return func() { fs.limitsErr = nil }
			},
		},
		{
			// The last step that can fault, broken by a regular file where .meta belongs.
			name: "at-the-descriptor",
			inject: func(t *testing.T, _ *fakeVolumeFilesystem, _ *fakeFilesystem, poolRoot string) func() {
				if err := os.WriteFile(volumefs.MetaDir(poolRoot), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return func() {
					if err := os.Remove(volumefs.MetaDir(poolRoot)); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := uint32(31000 + 100*i)
			poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "first-"+tc.name, start, start+99)
			path := filepath.Join(poolRoot, "pvc-first-"+tc.name)
			volume := createVolume(t, newVolume("pvc-first-"+tc.name, nodeName, poolName, path, 1<<30))
			fs := newFakeVolumeFilesystem()
			r := envVolumeReconciler(t, nodeName, fs, poolFS)

			heal := tc.inject(t, fs, poolFS, poolRoot)
			for range 2 {
				reconcileVolume(t, r, volume.Name)
			}
			if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhasePending {
				t.Fatalf("precondition: phase = %q, want Pending", got.Status.Phase)
			}
			heal()

			// The faulting passes ran against the wrong filesystem, so whatever they
			// created is not on the one that replaces it.
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			reconcileVolume(t, r, volume.Name)

			got := getVolume(t, volume.Name)
			if got.Status.Phase != v1alpha1.VolumePhaseReady {
				t.Fatalf("phase = %q, want Ready; nothing was ever stored in this volume (condition: %+v)",
					got.Status.Phase, volumeReadyCondition(t, got))
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("volume directory: %v", err)
			}
		})
	}
}

// Orphaned says the node vanished, not that the volume was ever provisioned on it:
// this one got as far as a project ID.
func TestAnOrphanedVolumeThatWasNeverProvisionedIsProvisioned(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "orphaned-new", 31500, 31599)
	path := filepath.Join(poolRoot, "pvc-orphaned-new")
	volume := createVolume(t, newVolume("pvc-orphaned-new", nodeName, poolName, path, 1<<30))
	now := metav1.Now()
	volume.Status.Phase = v1alpha1.VolumePhaseOrphaned
	volume.Status.ProjectID = 31550
	volume.Status.OrphanedAt = &now
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Orphaned status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)

	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready (condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}
}
