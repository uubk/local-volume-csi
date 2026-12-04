// SPDX-License-Identifier: Apache-2.0

//go:build linux

package agent

import (
	"context"
	"os"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// A pod that mounts a volume in a full pool may be the one that cleans it up, and a
// deleted volume is what makes room. Neither may wait for space.
func TestRealXFSAFullPoolKeepsServingAndDeletingItsVolumes(t *testing.T) {
	mnt := newLoopbackFS(t)
	if err := os.Chmod(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	pool.Spec.Path = mnt
	pool.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 1000, End: 1099}
	pool.Spec.MinInodesPerVolume = 64
	pool.Spec.MaxInodeLimitPerGiB = inodeRatioCeiling

	volume := allocationTarget(pool)
	volume.Spec.RequestedBytes = 4 << 30
	volume.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
	volume.Finalizers = []string{FinalizerNodeCleanup}
	r, _, _ := allocationFixture(t, pool.Spec.ProjectIDRange, volume)
	poolFS, err := NewPoolFilesystem()
	if err != nil {
		t.Fatal(err)
	}
	r.FS, r.PoolFS, r.Recorder = realVolumeFilesystem{}, poolFS, record.NewFakeRecorder(10)

	ctx := context.Background()
	current := func() *v1alpha1.LocalVolume {
		t.Helper()
		var v v1alpha1.LocalVolume
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(volume), &v); err != nil {
			t.Fatal(err)
		}
		return &v
	}
	provision := func() *v1alpha1.LocalVolume {
		t.Helper()
		if _, err := r.provision(ctx, current(), pool); err != nil {
			t.Fatal(err)
		}
		return current()
	}

	before := provision()
	if before.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %s before the pool is full: %+v", before.Status.Phase, before.Status.Conditions)
	}
	testutil.Fill(t, volume.Spec.Path)

	// The volume holds more files than a limit derived from the free space left
	// would allow.
	if full := provision(); full.Status.InodeLimit != before.Status.InodeLimit || full.Status.AppliedInodeLimit != before.Status.AppliedInodeLimit {
		t.Errorf("inode limit went from %d (applied %d) to %d (applied %d) as the pool filled",
			before.Status.InodeLimit, before.Status.AppliedInodeLimit, full.Status.InodeLimit, full.Status.AppliedInodeLimit)
	}

	// An expansion changes the descriptor, which then cannot be rewritten.
	grown := current()
	grown.Spec.RequestedBytes = 5 << 30
	if err := r.Client.Update(ctx, grown); err != nil {
		t.Fatal(err)
	}
	if after := provision(); after.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %s on a full pool, so its pods cannot mount it: %+v", after.Status.Phase, after.Status.Conditions)
	}

	if err := r.Client.Delete(ctx, current()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.release(ctx, current(), pool); err != nil {
		t.Fatal(err)
	}
	var left v1alpha1.LocalVolume
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(volume), &left); !apierrors.IsNotFound(err) {
		t.Fatalf("the volume is still there: err=%v conditions=%+v", err, left.Status.Conditions)
	}
}
