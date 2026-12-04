// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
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

func TestValidateVolumeCapabilitiesRPC(t *testing.T) {
	const rwo = csispec.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	ctx := context.Background()

	t.Run("confirms a supported set for an existing volume", func(t *testing.T) {
		c := newTestController(t, testVolume("pvc-a", 1<<30))

		resp, err := c.ValidateVolumeCapabilities(ctx, &csispec.ValidateVolumeCapabilitiesRequest{
			VolumeId:           "pvc-a",
			VolumeCapabilities: []*csispec.VolumeCapability{mountCapability(rwo)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetConfirmed() == nil {
			t.Fatalf("a supported capability was not confirmed; message = %q", resp.GetMessage())
		}
		if len(resp.GetConfirmed().GetVolumeCapabilities()) != 1 {
			t.Fatalf("confirmed %d capabilities, want the 1 that was asked about",
				len(resp.GetConfirmed().GetVolumeCapabilities()))
		}
	})

	// An unsupported capability is NOT an error: CSI says report it by
	// leaving `confirmed` unset with a message. Returning an error here
	// is the classic mistake and csi-sanity does not catch it, because it
	// only ever asks about capabilities a driver supports.
	t.Run("declines an unsupported set without erroring", func(t *testing.T) {
		c := newTestController(t, testVolume("pvc-a", 1<<30))

		resp, err := c.ValidateVolumeCapabilities(ctx, &csispec.ValidateVolumeCapabilitiesRequest{
			VolumeId:           "pvc-a",
			VolumeCapabilities: []*csispec.VolumeCapability{blockCapability(rwo)},
		})
		if err != nil {
			t.Fatalf("an unsupported capability must be reported, not errored: %v", err)
		}
		if resp.GetConfirmed() != nil {
			t.Fatal("a block capability was confirmed")
		}
		if resp.GetMessage() == "" {
			t.Fatal("declined with no message; the CO has nothing to surface")
		}
	})

	t.Run("rejects an empty volume id", func(t *testing.T) {
		c := newTestController(t)
		_, err := c.ValidateVolumeCapabilities(ctx, &csispec.ValidateVolumeCapabilitiesRequest{
			VolumeCapabilities: []*csispec.VolumeCapability{mountCapability(rwo)},
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("error code = %v, want InvalidArgument", status.Code(err))
		}
	})

	t.Run("rejects an empty capability list", func(t *testing.T) {
		c := newTestController(t, testVolume("pvc-a", 1<<30))
		_, err := c.ValidateVolumeCapabilities(ctx, &csispec.ValidateVolumeCapabilitiesRequest{
			VolumeId: "pvc-a",
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("error code = %v, want InvalidArgument", status.Code(err))
		}
	})

	// csi-sanity asserts this one by name. The volume must be looked up,
	// not assumed: an implementation that validates the capabilities and
	// returns without ever reading the CR passes every other case here.
	t.Run("reports NotFound for a volume that does not exist", func(t *testing.T) {
		c := newTestController(t)
		_, err := c.ValidateVolumeCapabilities(ctx, &csispec.ValidateVolumeCapabilitiesRequest{
			VolumeId:           "pvc-does-not-exist",
			VolumeCapabilities: []*csispec.VolumeCapability{mountCapability(rwo)},
		})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("error code = %v, want NotFound", status.Code(err))
		}
	})
}
