// SPDX-License-Identifier: Apache-2.0

//go:build linux

package volumefs_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// The full provisioning sequence against a real XFS: create the directory,
// stamp it, apply limits, and confirm the kernel agrees on every step.
// Everything below the seam is faked in the reconciler's own tests; this is
// where it is proven for real.
func TestVolumeLifecycleAgainstRealXFS(t *testing.T) {
	testutil.RequireRoot(t)
	pool := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	fs, err := agent.NewVolumeFilesystem()
	if err != nil {
		t.Fatalf("NewVolumeFilesystem: %v", err)
	}

	const (
		volumeID  = "pvc-loopback-1"
		projectID = uint32(74213)
		blocks    = uint64(64 << 20)
		inodes    = uint64(4096)
	)
	dir := filepath.Join(pool, volumeID)

	if err := volumefs.CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != volumefs.VolumeDirMode {
		t.Errorf("mode = %#o, want %#o", perm, volumefs.VolumeDirMode)
	}

	if err := fs.Stamp(dir, projectID); err != nil {
		t.Fatalf("Stamp: %v", err)
	}
	// Ask the kernel, not our own record.
	got, err := fs.VerifyStamp(dir)
	if err != nil {
		t.Fatalf("VerifyStamp: %v", err)
	}
	if got != projectID {
		t.Fatalf("VerifyStamp = %d, want %d", got, projectID)
	}

	if err := fs.ApplyLimits(pool, projectID, blocks, inodes); err != nil {
		t.Fatalf("ApplyLimits: %v", err)
	}
	usage, err := fs.ReadUsage(pool, projectID)
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}
	if usage.BlockLimit != blocks {
		t.Errorf("block limit = %d, want %d", usage.BlockLimit, blocks)
	}
	if usage.InodeLimit != inodes {
		t.Errorf("inode limit = %d, want %d", usage.InodeLimit, inodes)
	}

	if err := volumefs.WriteDescriptor(pool, volumefs.Descriptor{
		VolumeID:   volumeID,
		NodeID:     "worker-07",
		Pool:       "default",
		Path:       dir,
		ProjectID:  projectID,
		InodeLimit: int64(inodes),
		Provenance: "Native",
		Phase:      "Ready",
		UpdatedAt:  time.Now().UTC().Truncate(time.Second),
	}); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	// The pool root must hold exactly the volume directory and.meta —
	// that is what makes an orphan scan unambiguous.
	entries, err := os.ReadDir(pool)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	if len(entries) != 2 || !names[volumeID] || !names[volumefs.MetaDirName] {
		t.Errorf("pool root = %v, want exactly the volume directory and %s", names, volumefs.MetaDirName)
	}
}

// PROJINHERIT is what makes the stamp cover future writes without a walk.
// A file created after stamping must carry the project ID, and its blocks
// must show up in the project's usage.
func TestStampedDirectoryInheritsAndAccounts(t *testing.T) {
	testutil.RequireRoot(t)
	pool := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	fs, err := agent.NewVolumeFilesystem()
	if err != nil {
		t.Fatalf("NewVolumeFilesystem: %v", err)
	}

	const projectID = uint32(70123)
	dir := filepath.Join(pool, "pvc-inherit")
	if err := volumefs.CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	if err := fs.Stamp(dir, projectID); err != nil {
		t.Fatalf("Stamp: %v", err)
	}

	child := filepath.Join(dir, "written-after-stamping")
	if err := os.WriteFile(child, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	childProject, err := quota.GetProjectID(child)
	if err != nil {
		t.Fatalf("GetProjectID on the child: %v", err)
	}
	if childProject != projectID {
		t.Errorf("child project = %d, want %d — PROJINHERIT did not take", childProject, projectID)
	}

	usage, err := fs.ReadUsage(pool, projectID)
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}
	if usage.BlockBytes == 0 {
		t.Error("project reports zero bytes used after writing 1 MiB into it")
	}
}

// Teardown against a real filesystem, not a hand-rolled copy of its three
// steps — the mark-remove-remove sequence lives in Teardown
// precisely so no caller, including this test, needed to restate it.
// Teardown owns the transition through the intermediate state
// (descriptor Releasing, no directory), but that state is now internal to
// the call and not independently observable from here; this proves the
// state Teardown leaves behind once it returns on real XFS: no directory,
// no descriptor.
func TestTeardownOrderingLeavesReadableState(t *testing.T) {
	testutil.RequireRoot(t)
	pool := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	const volumeID = "pvc-teardown"
	dir := filepath.Join(pool, volumeID)
	if err := volumefs.CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	if err := volumefs.WriteDescriptor(pool, volumefs.Descriptor{
		VolumeID: volumeID, Path: dir, Phase: "Ready",
	}); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	if err := volumefs.Teardown(pool, volumeID, dir); err != nil {
		t.Fatalf("Teardown: %v", err)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("directory still present: %v", err)
	}
	if _, err := volumefs.ReadDescriptor(pool, volumeID); !os.IsNotExist(err) {
		t.Errorf("descriptor still readable after removal: %v", err)
	}
}

// TestTeardownRemovesAnUpstreamShapedLegacyDirectory covers the on-disk
// shape legacy GC collects and nothing else in this package produces: a
// directory named <pv>_<ns>_<pvc> rather than after the volume ID,
// holding a tenant's data, with no.meta descriptor beside it.
func TestTeardownRemovesAnUpstreamShapedLegacyDirectory(t *testing.T) {
	testutil.RequireRoot(t)
	poolRoot := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	const volumeID = "pvc-11111111-2222-3333-4444-555555555555"
	dir := filepath.Join(poolRoot, volumeID+"_default_legacy-claim")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o777); err != nil {
		t.Fatalf("creating the legacy tree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "data"), []byte("tenant"), 0o644); err != nil {
		t.Fatalf("writing tenant data: %v", err)
	}

	// Deliberately NO descriptor -- assert it against the REAL path.
	// DescriptorPath is <poolRoot>/.meta/<volumeID>.json;
	// stat'ing <poolRoot>/.meta/<volumeID> instead
	// a path this codebase never writes under any circumstance, so the
	// guard passed unconditionally including under the change it claimed
	// to protect against.
	if _, err := os.Stat(volumefs.DescriptorPath(poolRoot, volumeID)); !os.IsNotExist(err) {
		t.Fatalf("the fixture is not the legacy shape: a descriptor exists (%v)", err)
	}

	if err := volumefs.Teardown(poolRoot, volumeID, dir); err != nil {
		t.Fatalf("Teardown on an upstream-shaped legacy directory: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory survived Teardown (%v). A Teardown that derived the path "+
			"from poolRoot+volumeID rather than using volumePath would remove nothing "+
			"here and still return nil -- which is precisely the disagreement this test "+
			"exists to catch, and which every other fixture in this package hides by "+
			"making the two paths identical", err)
	}
}

// TestApplyPublishModeChownsToAForeignGroup is the half of the mode rule the
// unit test cannot reach: chowning to a group the process does not
// belong to needs root, and that is the only case that occurs in
// production — kubelet's fsGroup is the workload's, never the agent's.
func TestApplyPublishModeChownsToAForeignGroup(t *testing.T) {
	mnt := testutil.NewFS(t, testutil.Options{})
	dir := filepath.Join(mnt, "pvc-mode")

	if err := volumefs.CreateVolumeDir(dir); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}

	// 65534 is nogroup on every distribution this runs on, and is not
	// the root group this test process belongs to — which is what makes
	// the chown a real one.
	const foreignGroup = 65534
	if _, err := volumefs.ApplyPublishMode(dir, foreignGroup, true); err != nil {
		t.Fatalf("ApplyPublishMode: %v", err)
	}

	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	if st.Gid != foreignGroup {
		t.Fatalf("gid = %d after the publish, want %d", st.Gid, foreignGroup)
	}
	if st.Uid != 0 {
		t.Fatalf("uid = %d after the publish, want 0 — the owner must not change "+
			"", st.Uid)
	}
	if got, err := volumefs.ReadVolumeMode(dir); err != nil {
		t.Fatal(err)
	} else if got != volumefs.ModeGroupSetgid {
		t.Fatalf("mode = %q after chowning to a foreign group, want %q — a chown "+
			"can clear setgid, which is why the chmod comes after it", got, volumefs.ModeGroupSetgid)
	}

	// New entries must inherit the group. This is what setgid is FOR,
	// and it is the assertion that separates "2770 was applied" from
	// "2770 works" — an implementation that set 0770 and no setgid bit
	// passes every mode check above and fails only here.
	child := filepath.Join(dir, "created-after")
	if err := os.WriteFile(child, []byte("x"), 0o644); err != nil {
		t.Fatalf("creating a file inside the published directory: %v", err)
	}
	var childSt unix.Stat_t
	if err := unix.Stat(child, &childSt); err != nil {
		t.Fatalf("stat %s: %v", child, err)
	}
	if childSt.Gid != foreignGroup {
		t.Fatalf("a file created inside the published directory has gid %d, want %d "+
			"— setgid inheritance is the entire mechanism fsGroup delegation rests on",
			childSt.Gid, foreignGroup)
	}
}
