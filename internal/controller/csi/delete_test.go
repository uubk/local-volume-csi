// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func TestDeleteVolumeRemovesTheObject(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-bye", 1<<30)); err != nil {
		t.Fatal(err)
	}

	if _, err := c.DeleteVolume(ctx, &csispec.DeleteVolumeRequest{VolumeId: "pvc-bye"}); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}

	var volume v1alpha1.LocalVolume
	err := c.Client.Get(ctx, client.ObjectKey{Name: "pvc-bye"}, &volume)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the volume still exists after DeleteVolume returned success (err: %v)", err)
	}
}

// csi-sanity requires this, and so does external-provisioner's retry
// behaviour: the second call arrives after the first succeeded.
func TestDeleteVolumeIsIdempotent(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.DeleteVolume(ctx, &csispec.DeleteVolumeRequest{VolumeId: "pvc-never-existed"}); err != nil {
		t.Fatalf("deleting a volume that never existed must succeed: %v", err)
	}

	if _, err := c.CreateVolume(ctx, createRequest("pvc-twice", 1<<30)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteVolume(ctx, &csispec.DeleteVolumeRequest{VolumeId: "pvc-twice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteVolume(ctx, &csispec.DeleteVolumeRequest{VolumeId: "pvc-twice"}); err != nil {
		t.Fatalf("the second DeleteVolume failed: %v", err)
	}
}

func TestDeleteVolumeRejectsAnEmptyID(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()

	_, err := c.DeleteVolume(context.Background(), &csispec.DeleteVolumeRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
}

// "If the node is unreachable, deletion blocks -- deliberately,
// in contrast to upstream's silent success."
//
// The driver goroutine is started to create the volume and then STOPPED,
// which is what an unreachable node looks like from here: the finalizer
// stays and the object does not go away. The wrong implementation this
// pins is the upstream one -- returning success when the node is gone,
// which orphans the directory (the last bullet).
func TestDeleteVolumeBlocksWhileTheNodeIsUnreachable(t *testing.T) {
	c, stop := readyCluster(t)
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-stuck", 1<<30)); err != nil {
		t.Fatal(err)
	}
	stop() // the node agent goes away, finalizer still held

	c.ProvisionTimeout = 150 * time.Millisecond

	_, err := c.DeleteVolume(ctx, &csispec.DeleteVolumeRequest{VolumeId: "pvc-stuck"})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("code = %v, want DeadlineExceeded; a node that cannot confirm cleanup "+
			"must NOT produce a success that orphans the directory",
			status.Code(err))
	}

	// The deletion request itself must have landed, so the agent finishes
	// the job the moment it returns. An implementation that only deletes
	// once it can confirm would leave nothing for the agent to act on.
	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(ctx, client.ObjectKey{Name: "pvc-stuck"}, &volume); err != nil {
		t.Fatalf("reading the volume after a blocked delete: %v", err)
	}
	if volume.DeletionTimestamp == nil {
		t.Fatal("DeleteVolume returned without ever requesting deletion; the agent has " +
			"nothing to resume when the node returns")
	}
	if len(volume.Finalizers) == 0 {
		t.Fatal("the finalizer was cleared by something other than the node agent; " +
			"only the agent may clear it, because only the agent knows the directory is gone")
	}
}
