// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// publishFixture builds a node hosting one Ready volume whose directory
// exists on disk, and returns the service, the mounter, the volume's own
// path and a target path under a separate temporary directory.
func publishFixture(t *testing.T, mutate ...func(*v1alpha1.LocalVolume)) (
	*Node, *fakeMounter, string, string,
) {
	t.Helper()

	poolRoot := t.TempDir()
	volumePath := filepath.Join(poolRoot, "pvc-publish")
	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatalf("seeding the volume directory: %v", err)
	}

	volume := testVolume("pvc-publish", "worker-01", "default", volumePath, mutate...)
	m := newFakeMounter()
	n := newTestNode(t, "worker-01", m,
		testNode("worker-01", nil),
		testPool("default", poolRoot),
		volume,
	)
	return n, m, volumePath, filepath.Join(t.TempDir(), "target")
}

func mountCapability(mode csispec.VolumeCapability_AccessMode_Mode,
	mutate ...func(*csispec.VolumeCapability_MountVolume),
) *csispec.VolumeCapability {
	mount := &csispec.VolumeCapability_MountVolume{}
	for _, m := range mutate {
		m(mount)
	}
	return &csispec.VolumeCapability{
		AccessType: &csispec.VolumeCapability_Mount{Mount: mount},
		AccessMode: &csispec.VolumeCapability_AccessMode{Mode: mode},
	}
}

const rwo = csispec.VolumeCapability_AccessMode_SINGLE_NODE_WRITER

func TestNodePublishVolumeRejectsMalformedRequests(t *testing.T) {
	cases := []struct {
		name    string
		req     *csispec.NodePublishVolumeRequest
		catches string
	}{
		{
			name:    "no volume id",
			req:     &csispec.NodePublishVolumeRequest{TargetPath: "/t", VolumeCapability: mountCapability(rwo)},
			catches: "an implementation that reads the CR with an empty name and reports NotFound; csi-sanity requires InvalidArgument",
		},
		{
			name:    "no target path",
			req:     &csispec.NodePublishVolumeRequest{VolumeId: "pvc-publish", VolumeCapability: mountCapability(rwo)},
			catches: "an implementation that mkdirs the empty string, which succeeds as the working directory",
		},
		{
			name:    "no volume capability",
			req:     &csispec.NodePublishVolumeRequest{VolumeId: "pvc-publish", TargetPath: "/t"},
			catches: "an implementation that reads the access mode off a nil capability via the getters and finds UNKNOWN, which is rejected for the wrong reason with the wrong message",
		},
		{
			name: "a block access type",
			req: &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: "/t",
				VolumeCapability: &csispec.VolumeCapability{
					AccessType: &csispec.VolumeCapability_Block{Block: &csispec.VolumeCapability_BlockVolume{}},
					AccessMode: &csispec.VolumeCapability_AccessMode{Mode: rwo},
				},
			},
			catches: "an implementation that only validates the access mode; what we hand a pod is a bind-mounted directory and block volumes are a v1 non-goal",
		},
		{
			name: "a multi-node access mode",
			req: &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: "/t",
				VolumeCapability: mountCapability(csispec.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			},
			catches: "an implementation that validates capabilities only on the controller side; the node must refuse the same set or the two halves disagree about what the driver serves",
		},
		{
			name: "a volume_mount_group that does not parse",
			req: &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: "/t",
				VolumeCapability: mountCapability(rwo, func(m *csispec.VolumeCapability_MountVolume) {
					m.VolumeMountGroup = "not-a-number"
				}),
			},
			catches: "gid, _ := strconv.ParseInt(...), which swallows the error and publishes 2770 owned by group 0 — this project has already shipped exactly that shape once (a swallowed strconv error behind a test table containing only parseable values)",
		},
		{
			name: "a volume_mount_group beyond the 32-bit gid range",
			req: &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: "/t",
				VolumeCapability: mountCapability(rwo, func(m *csispec.VolumeCapability_MountVolume) {
					m.VolumeMountGroup = "4294968296" // 2^32 + 1000
				}),
			},
			catches: "a 64-bit parse: chown(2) truncates the gid to 32 bits, so this publishes 2770 owned by group 1000",
		},
		{
			name: "a non-empty mount_flags",
			req: &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: "/t",
				VolumeCapability: mountCapability(rwo, func(m *csispec.VolumeCapability_MountVolume) {
					m.MountFlags = []string{"ro"}
				}),
			},
			catches: "n.Mounter.Mount(volume.Spec.Path, target, req.GetReadonly()), which never reads mount_flags at all — ro, noexec, nosuid and nodev are security controls on a bind mount, and silently dropping them returns success while not applying them",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, _, _, _ := publishFixture(t)

			_, err := n.NodePublishVolume(context.Background(), tc.req)
			if err == nil {
				t.Fatalf("NodePublishVolume accepted the request\ncatches: %s", tc.catches)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Fatalf("error code = %v, want InvalidArgument\ncatches: %s", got, tc.catches)
			}
		})
	}
}

func TestNodePublishVolumeMountsTheVolumeDirectoryAtTheTarget(t *testing.T) {
	n, m, volumePath, target := publishFixture(t)

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := m.mounted[target]; got != volumePath {
		t.Fatalf("mounted source = %q at %q, want %q — the source must be the CR's "+
			"spec.path, which is the only trustworthy record of where the data is "+
			"", got, target, volumePath)
	}
	if m.readOnly[target] {
		t.Fatal("mounted read-only for a request that did not ask for it")
	}
	// The target directory is the service's own os call, not the
	// mounter's, so this asserts real behaviour rather than the fake's.
	if info, err := os.Stat(target); err != nil {
		t.Fatalf("the target path was not created: %v", err)
	} else if !info.IsDir() {
		t.Fatal("the target path is not a directory")
	}
}

// TestNodePublishVolumeWithEmptyMountFlagsStillPublishes pins the other
// side of the mount_flags guard: an absent or explicitly empty
// mount_flags must proceed exactly as before. Without this case, the
// guard in rejectMountFlags could be replaced with an unconditional
// InvalidArgument and every other test would still pass — none of them
// happens to set mount_flags at all.
func TestNodePublishVolumeWithEmptyMountFlagsStillPublishes(t *testing.T) {
	n, m, volumePath, target := publishFixture(t)

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
		VolumeCapability: mountCapability(rwo, func(m *csispec.VolumeCapability_MountVolume) {
			m.MountFlags = []string{}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.mounted[target]; got != volumePath {
		t.Fatalf("mounted source = %q at %q, want %q", got, target, volumePath)
	}
}

func TestNodePublishVolumeHonoursReadonly(t *testing.T) {
	n, m, _, target := publishFixture(t)

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
		VolumeCapability: mountCapability(rwo), Readonly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !m.readOnly[target] {
		t.Fatal("the readonly flag did not reach the mounter; a pod that asked for a " +
			"read-only mount would silently get write access")
	}
}

// TestNodePublishVolumeIsIdempotentAndDoesNotStack is the
// stacking rule at the service level.
func TestNodePublishVolumeIsIdempotentAndDoesNotStack(t *testing.T) {
	n, m, volumePath, target := publishFixture(t)

	req := &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}
	for i := 0; i < 3; i++ {
		if _, err := n.NodePublishVolume(context.Background(), req); err != nil {
			t.Fatalf("publish %d: %v", i+1, err)
		}
	}

	// The fake records one mount per target, so the count it can report
	// is the number of Mount CALLS that reached it. Assert on that
	// directly rather than on map length, which cannot see a stack.
	if m.mountCalls != 1 {
		t.Fatalf("Mount was called %d times across three publishes, want 1 — Linux "+
			"stacks bind mounts rather than refusing them", m.mountCalls)
	}
	if got := m.mounted[target]; got != volumePath {
		t.Fatalf("mounted source = %q, want %q", got, volumePath)
	}
}

func TestNodePublishVolumeAppliesTheFsGroupMode(t *testing.T) {
	n, _, volumePath, target := publishFixture(t)

	group := os.Getgid()
	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
		VolumeCapability: mountCapability(rwo, func(m *csispec.VolumeCapability_MountVolume) {
			m.VolumeMountGroup = strconv.Itoa(group)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	// The mode is applied to the VOLUME's directory, not the target: a
	// bind mount shares the inode, so the two are the same chmod, and
	// doing it on the source keeps it correct even when the mount fails.
	got, err := volumefs.ReadVolumeMode(volumePath)
	if err != nil {
		t.Fatal(err)
	}
	if got != volumefs.ModeGroupSetgid {
		t.Fatalf("volume directory mode = %q after an fsGroup publish, want %q",
			got, volumefs.ModeGroupSetgid)
	}
}

func TestNodePublishVolumeWithoutAnFsGroupUsesTheFloor(t *testing.T) {
	n, _, volumePath, target := publishFixture(t)

	// Seed the narrower mode first, so this test can tell "left at 0777"
	// from "returned to 0777". Without the seeding it would pass against
	// an implementation that never chmods at all.
	if _, err := volumefs.ApplyPublishMode(volumePath, int64(os.Getgid()), true); err != nil {
		t.Fatal(err)
	}

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := volumefs.ReadVolumeMode(volumePath)
	if err != nil {
		t.Fatal(err)
	}
	if got != volumefs.ModeWorldWritable {
		t.Fatalf("volume directory mode = %q after a publish with no fsGroup, want %q "+
			"— the mode follows the current publish rather than being sticky "+
			"", got, volumefs.ModeWorldWritable)
	}
}

func TestNodePublishVolumeRefusesAVolumeThatIsNotReady(t *testing.T) {
	n, m, _, target := publishFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhasePending
	})

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if err == nil {
		t.Fatal("published a Pending volume; its quota may not be applied yet")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
	// Nothing was mounted, and nothing half-done was left behind.
	if len(m.mounted) != 0 {
		t.Fatalf("mounted %v despite refusing the publish", m.mounted)
	}
}

func TestNodePublishVolumeRefusesAVolumeOwnedByAnotherNode(t *testing.T) {
	n, _, _, target := publishFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Spec.NodeID = "worker-99"
	})

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if err == nil {
		t.Fatal("published a volume belonging to another node")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
}

func TestNodePublishVolumeReportsNotFoundForAMissingVolume(t *testing.T) {
	n, _, _, target := publishFixture(t)

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-does-not-exist", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if got := status.Code(err); got != codes.NotFound {
		t.Fatalf("error code = %v, want NotFound", got)
	}
}

func TestNodeUnpublishVolumeUnmountsAndRemovesTheTarget(t *testing.T) {
	n, m, _, target := publishFixture(t)

	if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
	}); err != nil {
		t.Fatal(err)
	}

	if len(m.mounted) != 0 {
		t.Fatalf("still mounted after unpublish: %v", m.mounted)
	}
	// The CSI spec requires the plugin to delete what it created here,
	// and csi-sanity asserts it.
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("the target path survived unpublish (stat error: %v)", err)
	}
}

// TestNodeUnpublishVolumeSucceedsAfterTheVolumeIsGone is why unpublish
// does not read the CR at all.
func TestNodeUnpublishVolumeSucceedsAfterTheVolumeIsGone(t *testing.T) {
	n, _, _, target := publishFixture(t)

	if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}); err != nil {
		t.Fatal(err)
	}

	var volume v1alpha1.LocalVolume
	if err := n.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-publish"}, &volume); err != nil {
		t.Fatal(err)
	}
	if err := n.Client.Delete(context.Background(), &volume); err != nil {
		t.Fatal(err)
	}

	if _, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
	}); err != nil {
		t.Fatalf("unpublish failed after the volume object was deleted: %v", err)
	}
}

func TestNodeUnpublishVolumeIsIdempotent(t *testing.T) {
	n, _, _, target := publishFixture(t)

	req := &csispec.NodeUnpublishVolumeRequest{VolumeId: "pvc-publish", TargetPath: target}
	// Never published at all, then twice more. kubelet retries, and a
	// target that is already clean is a success.
	for i := 0; i < 3; i++ {
		if _, err := n.NodeUnpublishVolume(context.Background(), req); err != nil {
			t.Fatalf("unpublish %d on a clean target: %v", i+1, err)
		}
	}
}

// TestNodeUnpublishVolumeRefusesToRemoveATargetItCouldNotUnmount is the
// safety property the design states.
func TestNodeUnpublishVolumeRefusesToRemoveATargetItCouldNotUnmount(t *testing.T) {
	n, m, _, target := publishFixture(t)

	if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}); err != nil {
		t.Fatal(err)
	}
	m.unmountErr = errors.New("device or resource busy")

	_, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
	})
	if err == nil {
		t.Fatal("unpublish reported success although the unmount failed")
	}
	if _, statErr := os.Stat(target); statErr != nil {
		t.Fatalf("the target was removed although it is still mounted; a recursive "+
			"remove here deletes the volume's data through the live mount "+
			". stat: %v", statErr)
	}
}

// TestNodeUnpublishVolumeNeverRecursivelyDeletesANonEmptyTarget closes a
// gap TestNodeUnpublishVolumeRefusesToRemoveATargetItCouldNotUnmount
// cannot: that test makes Unmount itself return an error, so
// NodeUnpublishVolume returns from inside the loop and never reaches the
// remove call at all — os.Remove and os.RemoveAll are equally untested
// there. fakeMounter also never touches the real filesystem, so once it
// reports a target clean, the target really is an empty, unmounted real
// directory, and os.Remove/os.RemoveAll behave identically on it too.
func TestNodeUnpublishVolumeNeverRecursivelyDeletesANonEmptyTarget(t *testing.T) {
	n, _, _, target := publishFixture(t)

	if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}); err != nil {
		t.Fatal(err)
	}

	leftover := filepath.Join(target, "leftover")
	if err := os.WriteFile(leftover, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
	})
	if err == nil {
		t.Fatal("unpublish succeeded although the target directory was not empty")
	}
	if _, statErr := os.Stat(leftover); statErr != nil {
		t.Fatalf("the leftover file was removed; the remove call must never recurse "+
			". stat: %v", statErr)
	}
}

// deadTarget is a target kubelet knows about whose filesystem has shut down
// under the given number of stacked mounts.
func deadTarget(t *testing.T, stacked int) (*Node, *fakeMounter, string) {
	t.Helper()
	n, m, _, target := publishFixture(t)
	if err := os.MkdirAll(target, targetDirMode); err != nil {
		t.Fatal(err)
	}
	m.dead[target] = stacked
	return n, m, target
}

// A pod on a failed disk stays Terminating until its volumes are unpublished,
// and a filesystem that has shut down answers every question with EIO.
func TestNodeUnpublishVolumeDetachesAMountWhoseFilesystemHasShutDown(t *testing.T) {
	for _, stacked := range []int{1, 2} {
		t.Run(strconv.Itoa(stacked)+" mounted", func(t *testing.T) {
			n, m, target := deadTarget(t, stacked)
			if _, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: target,
			}); err != nil {
				t.Fatalf("unpublish: %v", err)
			}
			if m.unmountCalls != stacked || m.dead[target] != 0 {
				t.Errorf("%d unmounts with %d mounts left, want %d and none", m.unmountCalls, m.dead[target], stacked)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Errorf("the target path survived unpublish (stat error: %v)", err)
			}
		})
	}
}

// What unpublish assumes about an unreadable target must not let it remove one
// that is still mounted, or try forever.
func TestNodeUnpublishVolumeKeepsADeadTargetItCannotDetach(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepare  func(*fakeMounter, string)
		unmounts int
	}{
		{name: "the unmount is refused", unmounts: 1, prepare: func(m *fakeMounter, _ string) {
			m.unmountErr = errors.New("device or resource busy")
		}},
		{name: "every unmount uncovers another mount", unmounts: maxUnmountAttempts, prepare: func(m *fakeMounter, target string) {
			m.dead[target] = maxUnmountAttempts + 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, m, target := deadTarget(t, 1)
			tc.prepare(m, target)
			_, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: target,
			})
			if status.Code(err) != codes.Internal {
				t.Errorf("error = %v, want Internal so that kubelet retries", err)
			}
			if m.unmountCalls != tc.unmounts {
				t.Errorf("%d unmount attempts, want %d", m.unmountCalls, tc.unmounts)
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("the target was removed although it may still be mounted: %v", err)
			}
		})
	}
}

// Any other failure to inspect the target says nothing about a mount, so there
// is nothing to detach on the strength of it.
func TestNodeUnpublishVolumeUnmountsNothingOnAnUnrelatedInspectionError(t *testing.T) {
	n, m, _, target := publishFixture(t)
	m.isMountErr = errors.New("this kernel does not report STATX_ATTR_MOUNT_ROOT")

	_, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target,
	})
	if status.Code(err) != codes.Internal {
		t.Errorf("error = %v, want Internal", err)
	}
	if m.unmountCalls != 0 {
		t.Errorf("%d unmount attempts, want none", m.unmountCalls)
	}
}

// Publishing over a target that cannot be read could stack a second mount on
// it, so publish refuses where unpublish goes ahead.
func TestNodePublishVolumeRefusesATargetWhoseFilesystemHasShutDown(t *testing.T) {
	n, m, target := deadTarget(t, 1)

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if status.Code(err) != codes.Internal {
		t.Errorf("error = %v, want Internal", err)
	}
	if m.mountCalls != 0 || m.unmountCalls != 0 {
		t.Errorf("%d mounts and %d unmounts, want neither", m.mountCalls, m.unmountCalls)
	}
}

func TestNodeUnpublishVolumeRejectsMalformedRequests(t *testing.T) {
	n, _, _, target := publishFixture(t)

	for _, tc := range []struct {
		name string
		req  *csispec.NodeUnpublishVolumeRequest
	}{
		{name: "no volume id", req: &csispec.NodeUnpublishVolumeRequest{TargetPath: target}},
		{name: "no target path", req: &csispec.NodeUnpublishVolumeRequest{VolumeId: "pvc-publish"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := n.NodeUnpublishVolume(context.Background(), tc.req)
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Fatalf("error code = %v, want InvalidArgument", got)
			}
		})
	}
}

// TestMountGroupOfTreatsZeroAsPresent pins the presence-vs-value
// distinction directly against mountGroupOf, rather than through a full
// NodePublishVolume round trip.
func TestMountGroupOfTreatsZeroAsPresent(t *testing.T) {
	capability := mountCapability(rwo, func(m *csispec.VolumeCapability_MountVolume) {
		m.VolumeMountGroup = "0"
	})

	group, present, err := mountGroupOf(capability)
	if err != nil {
		t.Fatal(err)
	}
	if !present {
		t.Fatal("volume_mount_group \"0\" was reported absent — group 0 is root and a " +
			"legitimate fsGroup, so presence must not collapse into `gid != 0`")
	}
	if group != 0 {
		t.Fatalf("group = %d, want 0", group)
	}
}

// TestNodePublishVolumeServesARetainedVolume: Retained is
// what the node agent writes IN PLACE OF Ready on a pass that satisfied
// every condition Ready requires (internal/node/agent/provision.go), so
// every guarantee this gate exists for holds.
func TestNodePublishVolumeServesARetainedVolume(t *testing.T) {
	n, m, volumePath, target := publishFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseRetained
	})

	if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}); err != nil {
		t.Fatalf("refused to publish a Retained volume: %v", err)
	}
	if len(m.mounted) != 1 || m.mounted[target] != volumePath {
		t.Fatalf("mounted = %v, want %s at %s", m.mounted, volumePath, target)
	}
}

// Unlike Retained, Orphaned is set by the controller without the node agent
// verifying the directory. Such a volume must not be published.
func TestNodePublishVolumeRefusesAnOrphanedVolume(t *testing.T) {
	n, m, _, target := publishFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseOrphaned
	})

	_, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
	})
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v (%v), want FailedPrecondition", got, err)
	}
	if len(m.mounted) != 0 {
		t.Fatalf("mounted = %v; an Orphaned volume must not be served before the agent's first pass", m.mounted)
	}
}
