// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// noResync is a resync period no test in this file outlives, so whatever a
// volume does under it was driven by a watch event or by a retry the
// reconciler asked for itself.
const noResync = time.Hour

// busyVolumeFilesystem makes the fake safe to share with a running manager
// and, when grow is set, reports a higher usage on every read, which is what a
// volume with a live writer looks like.
type busyVolumeFilesystem struct {
	mu   sync.Mutex
	fake *fakeVolumeFilesystem
	grow bool

	reads uint64
	// limitsFailures is how many of the next ApplyLimits calls fail.
	limitsFailures int
}

func newBusyVolumeFilesystem() *busyVolumeFilesystem {
	return &busyVolumeFilesystem{fake: newFakeVolumeFilesystem()}
}

func (b *busyVolumeFilesystem) Stamp(dir string, projectID uint32) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fake.Stamp(dir, projectID)
}

func (b *busyVolumeFilesystem) VerifyStamp(dir string) (uint32, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fake.VerifyStamp(dir)
}

func (b *busyVolumeFilesystem) ApplyLimits(poolPath string, projectID uint32, blockLimit, inodeLimit uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limitsFailures > 0 {
		b.limitsFailures--
		return errors.New("injected: quotactl failed")
	}
	return b.fake.ApplyLimits(poolPath, projectID, blockLimit, inodeLimit)
}

func (b *busyVolumeFilesystem) ReadUsage(poolPath string, projectID uint32) (*VolumeUsage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	usage, err := b.fake.ReadUsage(poolPath, projectID)
	if err != nil {
		return nil, err
	}
	// Only a project this fake has seen limits on grows: a free project ID has
	// no files in it.
	if _, live := b.fake.limits[projectID]; live {
		b.reads++
		if b.grow {
			usage.BlockBytes = b.reads * fakeBlockBytes
		}
	}
	return usage, nil
}

func (b *busyVolumeFilesystem) StampTree(
	ctx context.Context, dir string, projectID uint32, opts StampOptions,
) (*StampProgress, error) {
	return b.fake.StampTree(ctx, dir, projectID, opts)
}

func (b *busyVolumeFilesystem) failNextLimits(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limitsFailures = n
}

// passes counts the usage reads of live projects, one per completed pass over
// a native volume.
func (b *busyVolumeFilesystem) passes() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// nodeReads counts uncached reads of Node objects.
type nodeReads struct {
	client.Reader
	count atomic.Int64
}

func (n *nodeReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Node); ok {
		n.count.Add(1)
	}
	return n.Reader.Get(ctx, key, obj, opts...)
}

// startVolumeManager runs the volume reconciler under a real manager, so that
// what wakes it is SetupWithManager's own wiring.
func startVolumeManager(
	t *testing.T, nodeName string, fs VolumeFilesystem, poolFS PoolFilesystem, resync time.Duration,
) *nodeReads {
	t.Helper()

	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{
		Scheme:  envScheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Controller names are unique per process, and every test here
		// registers the same controller.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("creating the manager: %v", err)
	}

	reader := &nodeReads{Reader: mgr.GetAPIReader()}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	r.Client, r.APIReader, r.ResyncPeriod = mgr.GetClient(), reader, resync
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}

	ctx, cancel := context.WithCancel(envtestCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = mgr.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return reader
}

// eventually polls until condition holds.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after 15s waiting for %s", what)
}

func waitForPhase(t *testing.T, name string, phase v1alpha1.VolumePhase) {
	t.Helper()
	eventually(t, name+" to reach "+string(phase), func() bool {
		return getVolume(t, name).Status.Phase == phase
	})
}

// patchVolume applies an outside change to the spec and metadata, the way a
// controller or an operator would.
func patchVolume(t *testing.T, name string, mutate func(*v1alpha1.LocalVolume)) {
	t.Helper()
	volume := getVolume(t, name)
	original := volume.DeepCopy()
	mutate(&volume)
	if err := envClient.Patch(envtestCtx, &volume, client.MergeFrom(original)); err != nil {
		t.Fatalf("patching %s: %v", name, err)
	}
}

// patchVolumeStatus is patchVolume for the status subresource.
func patchVolumeStatus(t *testing.T, name string, mutate func(*v1alpha1.LocalVolume)) {
	t.Helper()
	volume := getVolume(t, name)
	original := volume.DeepCopy()
	mutate(&volume)
	if err := envClient.Status().Patch(envtestCtx, &volume, client.MergeFrom(original)); err != nil {
		t.Fatalf("patching the status of %s: %v", name, err)
	}
}

// Usage moves on its own, so every pass over a busy volume writes a status that
// differs from the last one. The write must not be what starts the next pass.
func TestVolumeReconcilerIsNotWokenByItsOwnUsageWrites(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-busy", 20000, 20099)
	volume := createVolume(t, newVolume("pvc-ev-busy", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-ev-busy"), 1<<30))

	fs := newBusyVolumeFilesystem()
	fs.grow = true
	startVolumeManager(t, nodeName, fs, poolFS, noResync)
	waitForPhase(t, volume.Name, v1alpha1.VolumePhaseReady)

	time.Sleep(500 * time.Millisecond)
	before := fs.passes()
	time.Sleep(2 * time.Second)
	if extra := fs.passes() - before; extra != 0 {
		t.Fatalf("%d passes in 2s over a volume nobody else touched, with a resync period of %v; "+
			"each pass writes the usage it read, and that write started the next pass",
			extra, noResync)
	}
}

// The timer is the only thing that refreshes usage, and it keeps its own pace
// whatever the usage does.
func TestVolumeReconcilerRefreshesUsageAtTheResyncPeriod(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-resync", 20100, 20199)
	volume := createVolume(t, newVolume("pvc-ev-resync", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-ev-resync"), 1<<30))

	const resync = 250 * time.Millisecond
	const window = 3 * time.Second
	fs := newBusyVolumeFilesystem()
	fs.grow = true
	startVolumeManager(t, nodeName, fs, poolFS, resync)
	waitForPhase(t, volume.Name, v1alpha1.VolumePhaseReady)

	usedBefore, passesBefore := getVolume(t, volume.Name).Status.UsedBytes, fs.passes()
	time.Sleep(window)
	passes := fs.passes() - passesBefore
	if most := uint64(window/resync) + 2; passes > most {
		t.Errorf("%d passes in %v, want at most %d at a resync period of %v", passes, window, most, resync)
	}
	if passes < 3 {
		t.Errorf("%d passes in %v, want the timer to keep refreshing usage every %v", passes, window, resync)
	}
	if used := getVolume(t, volume.Name).Status.UsedBytes; used <= usedBefore {
		t.Errorf("status.usedBytes stayed at %d while the volume grew", used)
	}
}

// Every change another writer makes and this agent has to act on, with no
// timer to fall back on.
func TestVolumeReconcilerActsOnOutsideChangesWithoutATimer(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-outside", 20200, 20299)
	fs := newBusyVolumeFilesystem()
	fs.fake.measureOnDisk = true
	startVolumeManager(t, nodeName, fs, poolFS, noResync)

	ready := func(t *testing.T, name string) {
		t.Helper()
		createVolume(t, newVolume(name, nodeName, poolName, filepath.Join(poolRoot, name), 1<<30))
		waitForPhase(t, name, v1alpha1.VolumePhaseReady)
		// Let this volume's own writes drain, so that the change under test
		// is the only event left to act on.
		time.Sleep(300 * time.Millisecond)
	}

	t.Run("spec change", func(t *testing.T) {
		ready(t, "pvc-ev-spec")
		patchVolume(t, "pvc-ev-spec", func(v *v1alpha1.LocalVolume) { v.Spec.RequestedBytes = 2 << 30 })
		eventually(t, "the new size to be applied", func() bool {
			return getVolume(t, "pvc-ev-spec").Status.AppliedQuotaBytes == 2<<30
		})
	})

	t.Run("retained mark set and cleared", func(t *testing.T) {
		ready(t, "pvc-ev-retained")
		now := metav1.Now()
		patchVolumeStatus(t, "pvc-ev-retained", func(v *v1alpha1.LocalVolume) { v.Status.RetainedAt = &now })
		waitForPhase(t, "pvc-ev-retained", v1alpha1.VolumePhaseRetained)
		time.Sleep(300 * time.Millisecond)
		patchVolumeStatus(t, "pvc-ev-retained", func(v *v1alpha1.LocalVolume) { v.Status.RetainedAt = nil })
		waitForPhase(t, "pvc-ev-retained", v1alpha1.VolumePhaseReady)
	})

	// The controller clears the mark and leaves the phase for this agent to
	// derive, so a returned node's volumes stay unmountable until it does.
	t.Run("orphan mark cleared", func(t *testing.T) {
		ready(t, "pvc-ev-orphan")
		now := metav1.Now()
		patchVolumeStatus(t, "pvc-ev-orphan", func(v *v1alpha1.LocalVolume) {
			v.Status.OrphanedAt = &now
			v.Status.Phase = v1alpha1.VolumePhaseOrphaned
		})
		time.Sleep(300 * time.Millisecond)
		patchVolumeStatus(t, "pvc-ev-orphan", func(v *v1alpha1.LocalVolume) { v.Status.OrphanedAt = nil })
		waitForPhase(t, "pvc-ev-orphan", v1alpha1.VolumePhaseReady)
	})

	t.Run("force label", func(t *testing.T) {
		const name = "pvc-ev-force"
		path := adoptedTree(t, filepath.Join(poolRoot, name), enforcementTreeFiles, enforcementTreeBytes)
		createVolume(t, newAdoptedVolume(name, nodeName, poolName, path, overRequest))
		eventually(t, "enforcement to be refused", func() bool {
			condition := volumeReadyCondition(t, getVolume(t, name))
			return condition != nil && condition.Reason == ReasonEnforcementRefused
		})
		time.Sleep(300 * time.Millisecond)
		patchVolume(t, name, func(v *v1alpha1.LocalVolume) {
			if v.Labels == nil {
				v.Labels = map[string]string{}
			}
			v.Labels[enforcement.Label] = string(enforcement.PolicyForce)
		})
		eventually(t, "the forced limit to be applied and the label consumed", func() bool {
			got := getVolume(t, name)
			return got.Status.AppliedQuotaBytes == appliedFor(overRequest) && !enforcement.Forced(got.Labels)
		})
	})

	t.Run("exceeds-request label edited by hand", func(t *testing.T) {
		ready(t, "pvc-ev-exceeds")
		labelVolume(t, "pvc-ev-exceeds", LabelExceedsRequest, "true")
		eventually(t, "the label to agree with status.exceedsRequest again", func() bool {
			_, present := getVolume(t, "pvc-ev-exceeds").Labels[LabelExceedsRequest]
			return !present
		})
	})

	t.Run("cleanup finalizer stripped from a live volume", func(t *testing.T) {
		ready(t, "pvc-ev-finalizer")
		patchVolume(t, "pvc-ev-finalizer", func(v *v1alpha1.LocalVolume) { v.Finalizers = nil })
		eventually(t, "the finalizer to come back", func() bool {
			return containsString(getVolume(t, "pvc-ev-finalizer").Finalizers, FinalizerNodeCleanup)
		})
	})

	// Failed carries no timer, so the edit is the only thing that can tell
	// the agent to try again.
	t.Run("phase taken out of Failed", func(t *testing.T) {
		ready(t, "pvc-ev-failed")
		patchVolumeStatus(t, "pvc-ev-failed", func(v *v1alpha1.LocalVolume) {
			v.Status.Phase = v1alpha1.VolumePhaseFailed
		})
		time.Sleep(300 * time.Millisecond)
		patchVolumeStatus(t, "pvc-ev-failed", func(v *v1alpha1.LocalVolume) {
			v.Status.Phase = v1alpha1.VolumePhasePending
		})
		waitForPhase(t, "pvc-ev-failed", v1alpha1.VolumePhaseReady)
	})

	t.Run("deletion", func(t *testing.T) {
		ready(t, "pvc-ev-delete")
		deleteVolume(t, "pvc-ev-delete")
		waitForGone(t, "pvc-ev-delete")
	})
}

func deleteVolume(t *testing.T, name string) {
	t.Helper()
	if err := envClient.Delete(envtestCtx, &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatalf("deleting %s: %v", name, err)
	}
}

func waitForGone(t *testing.T, name string) {
	t.Helper()
	eventually(t, name+" to be released", func() bool {
		var volume v1alpha1.LocalVolume
		return apierrors.IsNotFound(envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume))
	})
}

// The paths that write status before they are finished. None of them may count
// on that write to bring the volume back.
func TestVolumeReconcilerKeepsProgressingWithoutItsOwnWrites(t *testing.T) {
	requireEnvtest(t)

	t.Run("adoption walk over several slices", func(t *testing.T) {
		poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-walk", 20300, 20399)
		path := adoptedDir(t, filepath.Join(poolRoot, "pvc-ev-walk"))
		createVolume(t, newAdoptedVolume("pvc-ev-walk", nodeName, poolName, path, 1<<30))

		fs := newBusyVolumeFilesystem()
		fs.fake.stampTreeResults = []*StampProgress{
			{InodesStamped: 1, Cursor: "a"},
			{InodesStamped: 1, Cursor: "b"},
			{InodesStamped: 1, Cursor: "c"},
			{InodesStamped: 1, Cursor: "d", Completed: true},
		}
		startVolumeManager(t, nodeName, fs, poolFS, noResync)
		waitForPhase(t, "pvc-ev-walk", v1alpha1.VolumePhaseReady)
	})

	t.Run("one failed provisioning step", func(t *testing.T) {
		poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-fault", 20400, 20499)
		createVolume(t, newVolume("pvc-ev-fault", nodeName, poolName, filepath.Join(poolRoot, "pvc-ev-fault"), 1<<30))

		fs := newBusyVolumeFilesystem()
		fs.failNextLimits(1)
		startVolumeManager(t, nodeName, fs, poolFS, noResync)
		waitForPhase(t, "pvc-ev-fault", v1alpha1.VolumePhaseReady)
	})

	t.Run("one failed release step", func(t *testing.T) {
		poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-relfault", 20500, 20599)
		createVolume(t, newVolume("pvc-ev-relfault", nodeName, poolName, filepath.Join(poolRoot, "pvc-ev-relfault"), 1<<30))

		fs := newBusyVolumeFilesystem()
		startVolumeManager(t, nodeName, fs, poolFS, noResync)
		waitForPhase(t, "pvc-ev-relfault", v1alpha1.VolumePhaseReady)
		time.Sleep(300 * time.Millisecond)

		fs.failNextLimits(1)
		deleteVolume(t, "pvc-ev-relfault")
		waitForGone(t, "pvc-ev-relfault")
	})
}

// publishNodeID writes the identity and Ready verdict NodeReconciler publishes
// for a node.
func publishNodeID(t *testing.T, nodeName, nodeID string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	lvn := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: nodeName}, lvn); err != nil {
		if err := envClient.Create(envtestCtx, lvn); err != nil {
			t.Fatalf("creating LocalVolumeNode %s: %v", nodeName, err)
		}
		t.Cleanup(func() { _ = envClient.Delete(envtestCtx, lvn) })
	}
	lvn.Status.NodeID = nodeID
	meta.SetStatusCondition(&lvn.Status.Conditions, metav1.Condition{
		Type: ConditionReady, Status: status, Reason: reason, Message: reason,
	})
	if err := envClient.Status().Update(envtestCtx, lvn); err != nil {
		t.Fatalf("publishing the identity of %s: %v", nodeName, err)
	}
}

func relabelNode(t *testing.T, nodeName, nodeID string) {
	t.Helper()
	var node corev1.Node
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		t.Fatalf("reading node %s: %v", nodeName, err)
	}
	node.Labels["kubernetes.io/hostname"] = nodeID
	if err := envClient.Update(envtestCtx, &node); err != nil {
		t.Fatalf("relabelling node %s: %v", nodeName, err)
	}
}

// Every agent receives every LocalVolume, so whatever one costs is multiplied
// by the number of nodes.
func TestVolumeReconcilerReadsNoNodeForAnotherNodesVolume(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "ev-other", 20600, 20699)
	publishNodeID(t, nodeName, nodeName, metav1.ConditionTrue, ReasonReady)
	reader := startVolumeManager(t, nodeName, newBusyVolumeFilesystem(), poolFS, noResync)

	// An owned volume first: it proves the manager is running and that the
	// reads are being counted.
	createVolume(t, newVolume("pvc-ev-mine", nodeName, poolName, filepath.Join(poolRoot, "pvc-ev-mine"), 1<<30))
	waitForPhase(t, "pvc-ev-mine", v1alpha1.VolumePhaseReady)
	time.Sleep(500 * time.Millisecond)
	before := reader.count.Load()
	if before == 0 {
		t.Fatal("no Node read was counted for a volume this node owns; its identity must come from an uncached read")
	}

	createVolume(t, newVolume("pvc-ev-other", "some-other-node", poolName, filepath.Join(poolRoot, "pvc-ev-other"), 1<<30))
	for i := int64(1); i <= 5; i++ {
		patchVolume(t, "pvc-ev-other", func(v *v1alpha1.LocalVolume) { v.Spec.RequestedBytes += i })
		patchVolumeStatus(t, "pvc-ev-other", func(v *v1alpha1.LocalVolume) { v.Status.UsedBytes = i })
	}
	time.Sleep(time.Second)
	if reads := reader.count.Load() - before; reads != 0 {
		t.Fatalf("%d uncached Node reads for 11 writes to another node's volume, want 0", reads)
	}
}

// Skipping another node's volume must not lose it when this node takes over
// that identity, and must not let it be claimed before the duplicate scan has
// spoken for the new identity.
func TestVolumeReconcilerTakesOverAnIdentityOnlyOnceItIsPublished(t *testing.T) {
	requireEnvtest(t)

	for _, tc := range []struct {
		name, suffix string
		start        uint32
		status       metav1.ConditionStatus
		reason       string
		claims       bool
	}{
		{name: "sole holder", suffix: "ev-takeover", start: 20700, status: metav1.ConditionTrue, reason: ReasonReady, claims: true},
		{name: "duplicate", suffix: "ev-split", start: 20800, status: metav1.ConditionFalse, reason: ReasonDuplicateNodeIdentity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poolRoot, nodeName, poolName, poolFS := provisionFixture(t, tc.suffix, tc.start, tc.start+99)
			newID := nodeName + "-next"
			name := "pvc-" + tc.suffix
			publishNodeID(t, nodeName, nodeName, metav1.ConditionTrue, ReasonReady)
			createVolume(t, newVolume(name, newID, poolName, filepath.Join(poolRoot, name), 1<<30))
			startVolumeManager(t, nodeName, newBusyVolumeFilesystem(), poolFS, noResync)
			time.Sleep(time.Second)

			relabelNode(t, nodeName, newID)
			patchVolume(t, name, func(v *v1alpha1.LocalVolume) { v.Spec.RequestedBytes++ })
			time.Sleep(time.Second)
			if got := getVolume(t, name); got.Status.Phase != "" || len(got.Finalizers) != 0 {
				t.Fatalf("phase = %q, finalizers = %v: the volume was claimed while the node's "+
					"LocalVolumeNode still published the old identity, so no duplicate scan "+
					"covers the claim", got.Status.Phase, got.Finalizers)
			}

			publishNodeID(t, nodeName, newID, tc.status, tc.reason)
			if tc.claims {
				waitForPhase(t, name, v1alpha1.VolumePhaseReady)
				return
			}
			time.Sleep(time.Second)
			if got := getVolume(t, name); got.Status.Phase != "" || len(got.Finalizers) != 0 {
				t.Fatalf("phase = %q, finalizers = %v: a volume was claimed under a duplicated identity",
					got.Status.Phase, got.Finalizers)
			}
		})
	}
}
