// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"strings"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func mountCapability(mode csispec.VolumeCapability_AccessMode_Mode) *csispec.VolumeCapability {
	return &csispec.VolumeCapability{
		AccessType: &csispec.VolumeCapability_Mount{Mount: &csispec.VolumeCapability_MountVolume{}},
		AccessMode: &csispec.VolumeCapability_AccessMode{Mode: mode},
	}
}

func blockCapability(mode csispec.VolumeCapability_AccessMode_Mode) *csispec.VolumeCapability {
	return &csispec.VolumeCapability{
		AccessType: &csispec.VolumeCapability_Block{Block: &csispec.VolumeCapability_BlockVolume{}},
		AccessMode: &csispec.VolumeCapability_AccessMode{Mode: mode},
	}
}

func TestValidateVolumeCapabilities(t *testing.T) {
	const rwo = csispec.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	const rwop = csispec.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER

	cases := []struct {
		name    string
		caps    []*csispec.VolumeCapability
		wantErr bool
		catches string
	}{
		{
			name: "ReadWriteOnce is supported",
			caps: []*csispec.VolumeCapability{mountCapability(rwo)},
		},
		{
			name: "ReadWriteOncePod is supported",
			caps: []*csispec.VolumeCapability{mountCapability(rwop)},
			catches: "an implementation that only accepts SINGLE_NODE_WRITER; ReadWriteOncePod is required too, " +
				"and a CO that advertises the finer modes sends this one",
		},
		{
			name:    "several supported capabilities are all accepted",
			caps:    []*csispec.VolumeCapability{mountCapability(rwo), mountCapability(rwop)},
			catches: "an implementation that only inspects caps[0]",
		},
		{
			name:    "no capabilities at all is rejected",
			caps:    nil,
			wantErr: true,
			catches: "an implementation that returns nil for an empty slice by falling out of a range loop; csi-sanity requires InvalidArgument here",
		},
		{
			name:    "a block access type is rejected",
			caps:    []*csispec.VolumeCapability{blockCapability(rwo)},
			wantErr: true,
			catches: "an implementation that only checks the access mode. Block volumes are a v1 non-goal and a bind mount of a directory cannot serve one",
		},
		{
			name:    "MULTI_NODE_MULTI_WRITER is rejected",
			caps:    []*csispec.VolumeCapability{mountCapability(csispec.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)},
			wantErr: true,
			catches: "an implementation that accepts any mode. ReadWriteMany is a non-goal: the data exists on one node",
		},
		{
			name:    "MULTI_NODE_READER_ONLY is rejected",
			caps:    []*csispec.VolumeCapability{mountCapability(csispec.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY)},
			wantErr: true,
			catches: "an implementation that allows read-only multi-node because it looks harmless; the pod still has to land on the node holding the data",
		},
		{
			name:    "SINGLE_NODE_MULTI_WRITER is rejected",
			caps:    []*csispec.VolumeCapability{mountCapability(csispec.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER)},
			wantErr: true,
			catches: "an implementation that accepts every SINGLE_NODE_* mode by prefix; we do not advertise the capability that would make a CO send this",
		},
		{
			name:    "one unsupported capability among supported ones is rejected",
			caps:    []*csispec.VolumeCapability{mountCapability(rwo), blockCapability(rwo)},
			wantErr: true,
			catches: "an implementation that returns nil as soon as it finds ONE acceptable capability. CSI requires the volume to satisfy ALL of them",
		},
		{
			name:    "a nil capability in the set is rejected rather than panicking",
			caps:    []*csispec.VolumeCapability{nil},
			wantErr: true,
			catches: "an implementation that dereferences the capability instead of using the generated getters; a nil entry is legal protobuf and NodePublishVolume takes exactly one",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateVolumeCapabilities(tc.caps)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateVolumeCapabilities accepted %v\ncatches: %s", tc.caps, tc.catches)
				}
				if got := status.Code(err); got != codes.InvalidArgument {
					t.Fatalf("error code = %v, want InvalidArgument", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateVolumeCapabilities rejected a supported set: %v\ncatches: %s", err, tc.catches)
			}
		})
	}
}

// TestValidateVolumeCapabilityIndexReachesTheMessage exists because
// NodePublishVolume validates ONE capability and passes index 0, while
// CreateVolume validates a set and passes real positions. An
// implementation that hard-codes 0 in the message reads identically at
// the call site and lies to anyone debugging a multi-capability request.
func TestValidateVolumeCapabilityIndexReachesTheMessage(t *testing.T) {
	err := ValidateVolumeCapability(3,
		mountCapability(csispec.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER))
	if err == nil {
		t.Fatal("ValidateVolumeCapability accepted MULTI_NODE_MULTI_WRITER")
	}
	if !strings.Contains(status.Convert(err).Message(), "capability 3") {
		t.Fatalf("message = %q, want it to name capability 3", status.Convert(err).Message())
	}
}
