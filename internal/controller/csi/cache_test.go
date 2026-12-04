// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func eventually(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not met after 5s")
		}
	}
}

// laggingCache makes the controller's cached client report every LocalVolume as absent.
// APIReader keeps reading the store directly.
func laggingCache(c *Controller) {
	c.Client = interceptor.NewClient(c.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			if _, ok := obj.(*v1alpha1.LocalVolume); ok {
				return apierrors.NewNotFound(schema.GroupResource{
					Group: v1alpha1.GroupVersion.Group, Resource: "localvolumes"}, key.Name)
			}
			return w.Get(ctx, key, obj, opts...)
		},
	})
}

// The manager's cache learns of a created object through its watch, so the first reads
// after Create can miss it. Absent from the cache is not deleted.
func TestCreateVolumeIsNotMisledByACacheThatHasNotSeenTheVolume(t *testing.T) {
	seed := func(t *testing.T, extra ...client.Object) *Controller {
		return newTestController(t, append([]client.Object{
			testPool("default", "/opt/local-volume"), testNode("worker-01", nil),
			testNodeStatus("worker-01", "worker-01", "default", 100<<30),
		}, extra...)...)
	}

	t.Run("a volume it just created", func(t *testing.T) {
		c := seed(t)
		laggingCache(c)
		defer startDriver(t, c)()
		if _, err := c.CreateVolume(context.Background(), createRequest("pvc-new", 1<<30)); err != nil {
			t.Fatalf("CreateVolume = %v, want success", err)
		}
	})

	t.Run("a volume an earlier attempt created", func(t *testing.T) {
		c := seed(t, testVolume("pvc-existing", 1<<30))
		laggingCache(c)
		defer startDriver(t, c)()
		if _, err := c.CreateVolume(context.Background(), createRequest("pvc-existing", 1<<30)); err != nil {
			t.Fatalf("CreateVolume = %v, want success", err)
		}
	})
}

// The counterpart: once the API server says the volume is gone, waiting longer is
// pointless.
func TestCreateVolumeAbortsWhenTheVolumeIsDeletedWhileProvisioning(t *testing.T) {
	c := newTestController(t, testPool("default", "/opt/local-volume"), testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 100<<30))
	store := c.Client

	go func() {
		// No agent runs here, so the volume stays Pending until it is deleted.
		volume := &v1alpha1.LocalVolume{}
		for store.Get(context.Background(), client.ObjectKey{Name: "pvc-gone"}, volume) != nil {
			time.Sleep(time.Millisecond)
		}
		_ = store.Delete(context.Background(), volume)
	}()

	_, err := c.CreateVolume(context.Background(), createRequest("pvc-gone", 1<<30))
	if status.Code(err) != codes.Aborted {
		t.Fatalf("code = %v (%v), want Aborted", status.Code(err), err)
	}
}
