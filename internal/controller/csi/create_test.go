// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"strings"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

func createRequest(name string, bytes int64, mutate ...func(*csispec.CreateVolumeRequest)) *csispec.CreateVolumeRequest {
	req := &csispec.CreateVolumeRequest{
		Name:                      name,
		CapacityRange:             &csispec.CapacityRange{RequiredBytes: bytes},
		VolumeCapabilities:        []*csispec.VolumeCapability{mountCapability(csispec.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)},
		Parameters:                map[string]string{ParamPool: "default"},
		AccessibilityRequirements: preferred(map[string]string{"kubernetes.io/hostname": "worker-01"}),
	}
	for _, m := range mutate {
		m(req)
	}
	return req
}

// readyCluster seeds one usable pool and one healthy node, and starts a
// goroutine standing in for the node agent: it drives every LocalVolume
// to Ready and clears the finalizer on deletion.
func readyCluster(t *testing.T) (*Controller, func()) {
	t.Helper()

	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)

	stop := startDriver(t, c)
	return c, stop
}

// startDriver runs the node-agent stand-in as a goroutine and returns a
// func that stops it. Split out of readyCluster because several cases
// seed their own cluster (a non-default pool, a low-capacity node) and
// need only the stand-in.
func startDriver(t *testing.T, c *Controller) func() {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				driveVolumes(c.Client)
			}
		}
	}()

	return func() { cancel(); <-done }
}

// driveVolumes is the node agent's half of the protocol, reduced to what
// CreateVolume and DeleteVolume actually observe: a finalizer while the
// volume lives, phase Ready once provisioned, and the finalizer cleared
// once deletion is requested.
func driveVolumes(c client.Client) {
	ctx := context.Background()
	var volumes v1alpha1.LocalVolumeList
	if err := c.List(ctx, &volumes); err != nil {
		return
	}
	for i := range volumes.Items {
		volume := &volumes.Items[i]

		if volume.DeletionTimestamp != nil {
			if len(volume.Finalizers) > 0 {
				volume.Finalizers = nil
				_ = c.Update(ctx, volume)
			}
			continue
		}
		if len(volume.Finalizers) == 0 {
			volume.Finalizers = []string{"localvolume.k8s.maxf.dev/node-cleanup"}
			if err := c.Update(ctx, volume); err != nil {
				continue
			}
		}
		// Failed is terminal, including for the stand-in node agent.
		if volume.Status.Phase == v1alpha1.VolumePhaseFailed {
			continue
		}
		if volume.Status.Phase != v1alpha1.VolumePhaseReady {
			volume.Status.Phase = v1alpha1.VolumePhaseReady
			volume.Status.ProjectID = 70000
			volume.Status.AppliedQuotaBytes = volume.Spec.RequestedBytes
			_ = c.Status().Update(ctx, volume)
		}
	}
}

func TestCreateVolumeWritesTheObjectItPromised(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()

	resp, err := c.CreateVolume(context.Background(), createRequest("pvc-abc", 8<<30,
		func(r *csispec.CreateVolumeRequest) {
			r.Parameters[ParamOvercommitPercent] = "400"
			r.Parameters[ParamInodeLimitPerGiB] = "65536"
			r.Parameters["csi.storage.k8s.io/pvc/name"] = "data-postgres-0"
			r.Parameters["csi.storage.k8s.io/pvc/namespace"] = "prod"
		}))
	if err != nil {
		t.Fatal(err)
	}

	if resp.GetVolume().GetVolumeId() != "pvc-abc" {
		t.Fatalf("volume id = %q, want the request name; the CR is named after the handle",
			resp.GetVolume().GetVolumeId())
	}
	if got := resp.GetVolume().GetCapacityBytes(); got != 8<<30 {
		t.Fatalf("capacity = %d, want %d", got, int64(8<<30))
	}

	// This is what external-provisioner writes into
	// PV.spec.nodeAffinity, and it is the hard guarantee that the pod
	// lands on the node holding its data.
	topo := resp.GetVolume().GetAccessibleTopology()
	if len(topo) != 1 || topo[0].GetSegments()["kubernetes.io/hostname"] != "worker-01" {
		t.Fatalf("accessible_topology = %v, want one segment pinning worker-01", topo)
	}

	// An operator-editable volume context that the node service
	// might trust is the volume-context hazard reintroduced.
	if len(resp.GetVolume().GetVolumeContext()) != 0 {
		t.Fatalf("volume_context = %v, want empty", resp.GetVolume().GetVolumeContext())
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-abc"}, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Spec.NodeID != "worker-01" || volume.Spec.PoolName != "default" {
		t.Fatalf("spec = %+v", volume.Spec)
	}
	// Derived under the pool root, never taken from the request: the
	// agent runs as root and this value reaches os.Chmod(0777) and
	// os.RemoveAll.
	if volume.Spec.Path != "/opt/local-volume/pvc-abc" {
		t.Fatalf("spec.path = %q, want it derived under the pool root", volume.Spec.Path)
	}
	if volume.Spec.RequestedBytes != 8<<30 {
		t.Fatalf("spec.requestedBytes = %d", volume.Spec.RequestedBytes)
	}
	if volume.Spec.OvercommitPercent != 400 {
		t.Fatalf("spec.overcommitPercent = %d, want 400", volume.Spec.OvercommitPercent)
	}
	if volume.Spec.InodeLimitPerGiB != 65536 {
		t.Fatalf("spec.inodeLimitPerGiB = %d, want 65536", volume.Spec.InodeLimitPerGiB)
	}
	// A Native volume starts empty, so there is no enforcement
	// risk and no reason to wait.
	if volume.Spec.Provenance != v1alpha1.ProvenanceNative {
		t.Fatalf("spec.provenance = %q, want Native", volume.Spec.Provenance)
	}
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeEnforce {
		t.Fatalf("spec.quotaMode = %q, want the pool's defaultQuotaMode", volume.Spec.QuotaMode)
	}
	if volume.Spec.Claim == nil || volume.Spec.Claim.Name != "data-postgres-0" {
		t.Fatalf("spec.claim = %+v, want prod/data-postgres-0", volume.Spec.Claim)
	}

}

// The node agent owns the node-cleanup finalizer, and two
// writers of one finalizer is two owners of the deletion protocol.
func TestCreateVolumeDoesNotAddAFinalizer(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)
	c.ProvisionTimeout = 100 * time.Millisecond

	// Expected: nothing drives it Ready, so it times out.
	if _, err := c.CreateVolume(context.Background(), createRequest("pvc-nofinal", 1<<30)); err == nil {
		t.Fatal("CreateVolume succeeded with no node agent running")
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-nofinal"}, &volume); err != nil {
		t.Fatal(err)
	}
	if len(volume.Finalizers) != 0 {
		t.Fatalf("finalizers = %v; the controller must add none -- the node agent adds "+
			"node-cleanup on its first reconcile, and nothing exists on disk in the "+
			"window before it does", volume.Finalizers)
	}
}

// A pool whose defaultQuotaMode is Account must produce Account volumes:
// the field exists so an operator can stage a rollout, and ignoring it
// would enforce quotas on a pool deliberately left unenforced.
func TestCreateVolumeHonoursThePoolDefaultQuotaMode(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
			p.Spec.DefaultQuotaMode = v1alpha1.QuotaModeAccount
		}),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)
	stop := startDriver(t, c)
	defer stop()

	if _, err := c.CreateVolume(context.Background(), createRequest("pvc-acct", 1<<30)); err != nil {
		t.Fatal(err)
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-acct"}, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Fatalf("quotaMode = %q, want Account", volume.Spec.QuotaMode)
	}
}

func TestCreateVolumeRejectsBadRequests(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	cases := []struct {
		name     string
		req      *csispec.CreateVolumeRequest
		wantCode codes.Code
	}{
		{
			name:     "no name",
			req:      createRequest("", 1<<30),
			wantCode: codes.InvalidArgument,
		},
		{
			name: "no capabilities",
			req: createRequest("pvc-x", 1<<30, func(r *csispec.CreateVolumeRequest) {
				r.VolumeCapabilities = nil
			}),
			wantCode: codes.InvalidArgument,
		},
		{
			name: "a block capability",
			req: createRequest("pvc-x", 1<<30, func(r *csispec.CreateVolumeRequest) {
				r.VolumeCapabilities = []*csispec.VolumeCapability{
					blockCapability(csispec.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)}
			}),
			wantCode: codes.InvalidArgument,
		},
		{
			name: "no pool parameter",
			req: createRequest("pvc-x", 1<<30, func(r *csispec.CreateVolumeRequest) {
				r.Parameters = map[string]string{}
			}),
			wantCode: codes.InvalidArgument,
		},
		{
			// required above limit is OutOfRange, not InvalidArgument:
			// CSI reserves OutOfRange for a capacity the plugin cannot
			// satisfy, and csi-sanity checks the distinction.
			name: "required bytes above limit bytes",
			req: createRequest("pvc-x", 8<<30, func(r *csispec.CreateVolumeRequest) {
				r.CapacityRange.LimitBytes = 1 << 30
			}),
			wantCode: codes.OutOfRange,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.CreateVolume(ctx, tc.req)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("code = %v, want %v (err: %v)", got, tc.wantCode, err)
			}
		})
	}
}

// Unreachable through Kubernetes; csi-sanity requires success.
func TestCreateVolumeWithNoCapacityRangeUsesTheDefault(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()

	resp, err := c.CreateVolume(context.Background(),
		createRequest("pvc-nosize", 0, func(r *csispec.CreateVolumeRequest) { r.CapacityRange = nil }))
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetVolume().GetCapacityBytes(); got != DefaultVolumeSize {
		t.Fatalf("capacity = %d, want the default %d", got, int64(DefaultVolumeSize))
	}
}

// "All operations are idempotent on the CR name."
// external-provisioner retries, and a second call must not create a
// second object or fail.
func TestCreateVolumeIsIdempotent(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	first, err := c.CreateVolume(ctx, createRequest("pvc-same", 4<<30))
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.CreateVolume(ctx, createRequest("pvc-same", 4<<30))
	if err != nil {
		t.Fatalf("the second identical CreateVolume failed: %v", err)
	}

	if first.GetVolume().GetVolumeId() != second.GetVolume().GetVolumeId() {
		t.Fatalf("two ids for one name: %q and %q",
			first.GetVolume().GetVolumeId(), second.GetVolume().GetVolumeId())
	}

	var volumes v1alpha1.LocalVolumeList
	if err := c.Client.List(ctx, &volumes); err != nil {
		t.Fatal(err)
	}
	if len(volumes.Items) != 1 {
		t.Fatalf("%d LocalVolumes exist for one name", len(volumes.Items))
	}
}

// The idempotency has a second half the test above cannot see:
// the retry must fall through to the wait WITHOUT re-deciding placement.
// Re-deciding could land on a different node while the first one is
// already stamping a directory.
func TestCreateVolumeRetryDoesNotRedecidePlacement(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	first, err := c.CreateVolume(ctx, createRequest("pvc-pinned", 4<<30))
	if err != nil {
		t.Fatal(err)
	}

	// Placement would now fail for a volume that did not already exist.
	var status v1alpha1.LocalVolumeNode
	if err := c.Client.Get(ctx, client.ObjectKey{Name: "worker-01"}, &status); err != nil {
		t.Fatal(err)
	}
	if err := c.Client.Delete(ctx, &status); err != nil {
		t.Fatal(err)
	}

	second, err := c.CreateVolume(ctx, createRequest("pvc-pinned", 4<<30))
	if err != nil {
		t.Fatalf("the retry re-decided placement instead of resuming the existing CR: %v", err)
	}
	if got, want := second.GetVolume().GetVolumeId(), first.GetVolume().GetVolumeId(); got != want {
		t.Fatalf("volume id = %q, want %q", got, want)
	}

	// And the guard is real: a volume that does NOT already exist is
	// refused in this same cluster, so the success above is the
	// short-circuit and not a placement path that happens to still work.
	if _, err := c.CreateVolume(ctx, createRequest("pvc-new", 4<<30)); err == nil {
		t.Fatal("a new volume was admitted after the node status was deleted; " +
			"the retry's success proves nothing")
	}
}

// LocalVolumePool deletion is not blocked while volumes reference it --
// That guard belongs to the admission webhook, which does not exist
// yet -- so a pool CAN be deleted out from under a volume that is still
// provisioning. external-provisioner then retries CreateVolume, which
// must land on the idempotent path (the existing CR is found) and still
// succeed: identityKeyForVolume's fallback to the default key is what
// makes that possible once the pool object is gone.
func TestCreateVolumeRetrySurvivesTheVolumesPoolBeingDeleted(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-orphaned-pool", 4<<30)); err != nil {
		t.Fatal(err)
	}

	var pool v1alpha1.LocalVolumePool
	if err := c.Client.Get(ctx, client.ObjectKey{Name: "default"}, &pool); err != nil {
		t.Fatal(err)
	}
	if err := c.Client.Delete(ctx, &pool); err != nil {
		t.Fatal(err)
	}

	resp, err := c.CreateVolume(ctx, createRequest("pvc-orphaned-pool", 4<<30))
	if err != nil {
		t.Fatalf("the retry failed after its pool was deleted, which orphans the volume's "+
			"CR and stamped directory until the reaper collects it: %v", err)
	}
	if got := resp.GetVolume().GetVolumeId(); got != "pvc-orphaned-pool" {
		t.Fatalf("volume id = %q, want pvc-orphaned-pool", got)
	}
	// identityKeyForVolume's fallback: the default key, since the pool
	// that would have named a custom one is gone.
	topo := resp.GetVolume().GetAccessibleTopology()
	if len(topo) != 1 || topo[0].GetSegments()[pools.DefaultNodeIdentityKey] != "worker-01" {
		t.Fatalf("accessible_topology = %v, want one segment on %q pinning worker-01",
			topo, pools.DefaultNodeIdentityKey)
	}
}

// TestCreateVolumeRefusesAVolumeContentSource pins the refusal of a
// field this driver does not honour.
func TestCreateVolumeRefusesAVolumeContentSource(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	cases := []struct {
		name   string
		source *csispec.VolumeContentSource
		want   string
	}{
		{
			name: "a snapshot",
			source: &csispec.VolumeContentSource{
				Type: &csispec.VolumeContentSource_Snapshot{
					Snapshot: &csispec.VolumeContentSource_SnapshotSource{SnapshotId: "snap-1"},
				},
			},
			want: "snap-1",
		},
		{
			name: "a clone of another volume",
			source: &csispec.VolumeContentSource{
				Type: &csispec.VolumeContentSource_Volume{
					Volume: &csispec.VolumeContentSource_VolumeSource{VolumeId: "pvc-source"},
				},
			},
			want: "pvc-source",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := createRequest("pvc-from-source", 1<<30, func(r *csispec.CreateVolumeRequest) {
				r.VolumeContentSource = tc.source
			})
			resp, err := c.CreateVolume(ctx, req)
			if err == nil {
				t.Fatalf("CreateVolume returned %v for a request with a content source; "+
					"an empty volume presented as a restored one is worse than any error", resp)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Fatalf("code = %v, want InvalidArgument (err: %v)", got, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name the unsupported source %q", err, tc.want)
			}

			// And nothing was created. A refusal that still stamped the
			// CR would leave the next retry joining a wait for a volume
			// the caller was told it could not have.
			var created v1alpha1.LocalVolume
			if err := c.Client.Get(ctx, client.ObjectKey{Name: "pvc-from-source"}, &created); err == nil {
				t.Errorf("CreateVolume refused the request but created LocalVolume/%s anyway", created.Name)
			}
		})
	}
}

func TestCreateVolumeRejectsAReusedNameWithDifferentParameters(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-same", 4<<30)); err != nil {
		t.Fatal(err)
	}

	t.Run("a different size", func(t *testing.T) {
		_, err := c.CreateVolume(ctx, createRequest("pvc-same", 8<<30))
		if status.Code(err) != codes.AlreadyExists {
			t.Fatalf("code = %v, want AlreadyExists", status.Code(err))
		}
	})

	// Not covered by csi-sanity, and a real hazard: two StorageClasses
	// naming different pools would otherwise silently return the existing
	// volume from the wrong pool.
	t.Run("a different pool", func(t *testing.T) {
		_, err := c.CreateVolume(ctx, createRequest("pvc-same", 4<<30,
			func(r *csispec.CreateVolumeRequest) { r.Parameters[ParamPool] = "other" }))
		if status.Code(err) != codes.AlreadyExists {
			t.Fatalf("code = %v, want AlreadyExists", status.Code(err))
		}
	})
}

// "If step 5 has not converged before the gRPC deadline, the
// controller returns DeadlineExceeded; external-provisioner retries and
// finds the CR already progressing."
//
// No driver goroutine here, so the volume stays Pending forever.
func TestCreateVolumeReturnsDeadlineExceededWhenTheAgentNeverActs(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)
	c.ProvisionTimeout = 150 * time.Millisecond

	_, err := c.CreateVolume(context.Background(), createRequest("pvc-stuck", 1<<30))
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("code = %v, want DeadlineExceeded (err: %v)", status.Code(err), err)
	}

	// The CR must survive: the retry is supposed to find it already
	// progressing, and deleting it would restart provisioning from
	// scratch and could orphan a directory the agent had begun creating.
	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-stuck"}, &volume); err != nil {
		t.Fatalf("the CR was removed after the deadline; the retry has nothing to resume: %v", err)
	}
}

// A caller's own deadline must win over ProvisionTimeout, or a CO that
// asks for a fast failure waits the full default instead.
func TestCreateVolumeHonoursTheCallersDeadline(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)
	c.ProvisionTimeout = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := c.CreateVolume(ctx, createRequest("pvc-stuck", 1<<30))
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("code = %v, want DeadlineExceeded", status.Code(err))
	}
	// The bound is what makes this observable: without it, an
	// implementation ignoring the caller's context would take an hour and
	// the test would hang rather than fail.
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("waited %v; the caller's deadline was ignored", elapsed)
	}
}

// TestCreateVolumeDoesNotClipACallersLongerDeadline pins the direction
// that actually requires the "if _, ok:= ctx.Deadline(); !ok" guard in
// waitForReady.
func TestCreateVolumeDoesNotClipACallersLongerDeadline(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)
	// Shorter than the caller's deadline below, so a correct
	// implementation must never let this govern the wait.
	c.ProvisionTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// The agent marks the volume Ready after ProvisionTimeout would have
	// fired, but well within the caller's own 2s deadline.
	go func() {
		time.Sleep(300 * time.Millisecond)
		var volume v1alpha1.LocalVolume
		if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-patient"}, &volume); err != nil {
			return
		}
		volume.Status.Phase = v1alpha1.VolumePhaseReady
		_ = c.Client.Status().Update(context.Background(), &volume)
	}()

	start := time.Now()
	_, err := c.CreateVolume(ctx, createRequest("pvc-patient", 1<<30))
	if err != nil {
		t.Fatalf("CreateVolume: %v, want success -- the caller's own 2s deadline had "+
			"not expired, and ProvisionTimeout must never cap it shorter", err)
	}
	// The lower bound is what makes this evidence rather than
	// coincidence: a run that returned before the background convergence
	// at ~300ms could only have done so by way of the 150ms
	// ProvisionTimeout governing the wait, which is the exact bug this
	// test exists to catch.
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("returned in %v, before the background convergence at ~300ms", elapsed)
	}
}

// A volume the agent marked Failed is terminal. Waiting for
// the deadline would turn a clear, actionable fault into an opaque
// timeout, and the reason is the thing an operator needs.
func TestCreateVolumeSurfacesATerminalFailure(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<40),
	)
	c.ProvisionTimeout = 30 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				var volumes v1alpha1.LocalVolumeList
				if err := c.Client.List(ctx, &volumes); err != nil {
					continue
				}
				for i := range volumes.Items {
					volume := &volumes.Items[i]
					if volume.Status.Phase == v1alpha1.VolumePhaseFailed {
						continue
					}
					volume.Status.Phase = v1alpha1.VolumePhaseFailed
					volume.Status.Conditions = []metav1.Condition{{
						Type:               "Ready",
						Status:             metav1.ConditionFalse,
						Reason:             "ProjectIDCollision",
						Message:            "/opt/local-volume/pvc-bad carries project ID 74213",
						LastTransitionTime: metav1.NewTime(testNow),
					}}
					_ = c.Client.Status().Update(ctx, volume)
				}
			}
		}
	}()

	start := time.Now()
	_, err := c.CreateVolume(context.Background(), createRequest("pvc-bad", 1<<30))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition (err: %v)", status.Code(err), err)
	}
	if msg := status.Convert(err).Message(); !strings.Contains(msg, "ProjectIDCollision") {
		t.Fatalf("message %q does not carry the condition reason; that reason is the "+
			"entire diagnostic", msg)
	}
	// Returning promptly rather than at the deadline is the point.
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("took %v; a Failed volume must not be waited out", elapsed)
	}
}

func TestCreateVolumeRefusesWhenTheNodeCannotServe(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 1<<20),
	)

	_, err := c.CreateVolume(context.Background(), createRequest("pvc-toobig", 1<<30))
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("code = %v, want ResourceExhausted", status.Code(err))
	}

	// Nothing may be left behind: a CR for a volume that was refused
	// would hold a project ID and a reservation for a volume nobody
	// asked for again.
	var volumes v1alpha1.LocalVolumeList
	if err := c.Client.List(context.Background(), &volumes); err != nil {
		t.Fatal(err)
	}
	if len(volumes.Items) != 0 {
		t.Fatalf("%d LocalVolumes were left behind by a refused CreateVolume", len(volumes.Items))
	}
}

// Overcommit divides the RESERVATION and never the request: bhard is
// always the full request. 8Gi at 400% books 2Gi, so a node
// with 3Gi allocatable admits it and would refuse it if the controller
// checked the request instead.
func TestCreateVolumeChecksTheReservationNotTheRequest(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
			p.Spec.MaxOvercommitPercent = 400
		}),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 3<<30),
	)
	stop := startDriver(t, c)
	defer stop()

	_, err := c.CreateVolume(context.Background(), createRequest("pvc-thin", 8<<30,
		func(r *csispec.CreateVolumeRequest) { r.Parameters[ParamOvercommitPercent] = "400" }))
	if err != nil {
		t.Fatalf("an 8Gi volume at 400%% books 2Gi and must fit in 3Gi: %v", err)
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-thin"}, &volume); err != nil {
		t.Fatal(err)
	}
	// bhard is the full request regardless.
	if volume.Spec.RequestedBytes != 8<<30 {
		t.Fatalf("spec.requestedBytes = %d, want the full 8Gi; overcommit divides the "+
			"reservation, never the request", volume.Spec.RequestedBytes)
	}
}
