// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"slices"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
)

// TestNodeGetCapabilities pins the set, and the three absences are the
// load-bearing half.
func TestNodeGetCapabilities(t *testing.T) {
	n := newTestNode(t, "worker-01", newFakeMounter())

	got, err := n.NodeGetCapabilities(context.Background(), &csispec.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}

	var rpcs []csispec.NodeServiceCapability_RPC_Type
	for _, c := range got.GetCapabilities() {
		rpcs = append(rpcs, c.GetRpc().GetType())
	}

	want := []csispec.NodeServiceCapability_RPC_Type{
		csispec.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csispec.NodeServiceCapability_RPC_EXPAND_VOLUME,
		csispec.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP,
	}
	if len(rpcs) != len(want) {
		t.Fatalf("capabilities = %v, want exactly %v", rpcs, want)
	}
	for _, w := range want {
		if !slices.Contains(rpcs, w) {
			t.Fatalf("capability %v is missing from %v", w, rpcs)
		}
	}

	for _, forbidden := range []csispec.NodeServiceCapability_RPC_Type{
		csispec.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csispec.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
		csispec.NodeServiceCapability_RPC_GET_VOLUME_HEALTH,
		csispec.NodeServiceCapability_RPC_GET_STORAGE_HEALTH,
	} {
		if slices.Contains(rpcs, forbidden) {
			t.Fatalf("capability %v is advertised; each of these is deliberately ruled "+
				"out and none of them is implemented", forbidden)
		}
	}
}

// VOLUME_MOUNT_GROUP is what makes kubelet stop applying fsGroup itself
// and hand the group to us instead. Dropping it does not
// fail loudly — it silently restores kubelet's recursive chown, which is
// a multi-minute pod start on a large volume — so it is asserted by name
// as well as by the table above.
func TestNodeAdvertisesVolumeMountGroup(t *testing.T) {
	n := newTestNode(t, "worker-01", newFakeMounter())

	got, err := n.NodeGetCapabilities(context.Background(), &csispec.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got.GetCapabilities() {
		if c.GetRpc().GetType() == csispec.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP {
			return
		}
	}
	t.Fatal("VOLUME_MOUNT_GROUP is not advertised; kubelet would apply fsGroup by " +
		"recursive chown instead of delegating it")
}
