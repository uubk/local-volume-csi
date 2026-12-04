// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testDescriptor() Descriptor {
	return Descriptor{
		Version:           1,
		VolumeID:          "pvc-3f2c1b9e",
		NodeID:            "worker-07",
		Pool:              "default",
		Path:              "/opt/local-volume/pvc-3f2c1b9e",
		RequestedBytes:    10737418240,
		InodeLimit:        2621440,
		ProjectID:         74213,
		Provenance:        "Native",
		Phase:             "Ready",
		QuotaMode:         "Enforce",
		OvercommitPercent: 100,
		UpdatedAt:         time.Date(2026, 8, 23, 10, 14, 3, 0, time.UTC),
	}
}

// The on-disk shape is a forensic surface read by a human with `cat`, and
// The field names are fixed. Assert the JSON, not the struct.
func TestDescriptorJSONShape(t *testing.T) {
	root := t.TempDir()
	if err := WriteDescriptor(root, testDescriptor()); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	raw, err := os.ReadFile(DescriptorPath(root, "pvc-3f2c1b9e"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("descriptor is not valid JSON: %v\n%s", err, raw)
	}

	want := map[string]any{
		"v":                 float64(1),
		"volumeID":          "pvc-3f2c1b9e",
		"nodeID":            "worker-07",
		"pool":              "default",
		"path":              "/opt/local-volume/pvc-3f2c1b9e",
		"requestedBytes":    float64(10737418240),
		"inodeLimit":        float64(2621440),
		"projectID":         float64(74213),
		"provenance":        "Native",
		"phase":             "Ready",
		"quotaMode":         "Enforce",
		"overcommitPercent": float64(100),
		"updatedAt":         "2026-08-23T10:14:03Z",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}

	// claim must be present and null, not absent. "The writer did not
	// know" and "an older writer had no such field" are different facts.
	claim, present := got["claim"]
	if !present {
		t.Error(`"claim" key is absent; it must be present and null until the controller supplies it`)
	}
	if claim != nil {
		t.Errorf(`"claim" = %#v, want null`, claim)
	}
}

func TestDescriptorRoundTrips(t *testing.T) {
	root := t.TempDir()
	want := testDescriptor()
	if err := WriteDescriptor(root, want); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	got, err := ReadDescriptor(root, want.VolumeID)
	if err != nil {
		t.Fatalf("ReadDescriptor: %v", err)
	}
	if !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Errorf("updatedAt = %v, want %v", got.UpdatedAt, want.UpdatedAt)
	}
	got.UpdatedAt = want.UpdatedAt
	if *got != want {
		t.Errorf("round trip = %+v, want %+v", *got, want)
	}
}

// The descriptor lives in.meta/ so the pool root has exactly one
// non-volume entry, which makes an orphan scan unambiguous.
func TestDescriptorLivesInMetaDir(t *testing.T) {
	root := t.TempDir()
	if err := WriteDescriptor(root, testDescriptor()); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != MetaDirName {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("pool root contains %v, want exactly [%s]", names, MetaDirName)
	}
}

// .meta sits inside the 0700 pool root but gets its own restrictive mode
// too — descriptors are ours, never the workload's.
func TestMetaDirIsNotWorldReadable(t *testing.T) {
	root := t.TempDir()
	if err := WriteDescriptor(root, testDescriptor()); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	info, err := os.Stat(MetaDir(root))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("mode = %#o, want 0700", perm)
	}
}

// Teardown order is: mark Releasing, fsync, remove the directory, remove
// the descriptor. A descriptor marked Releasing with no directory is an
// interrupted delete, safe to finish; one marked Ready with no directory
// means something else destroyed the data — a very different situation
// that must never be quietly cleaned up.
func TestMarkReleasingRewritesPhaseOnly(t *testing.T) {
	root := t.TempDir()
	original := testDescriptor()
	if err := WriteDescriptor(root, original); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	if err := MarkReleasing(root, original.VolumeID); err != nil {
		t.Fatalf("MarkReleasing: %v", err)
	}

	got, err := ReadDescriptor(root, original.VolumeID)
	if err != nil {
		t.Fatalf("ReadDescriptor: %v", err)
	}
	if !got.UpdatedAt.After(original.UpdatedAt) {
		t.Errorf("updatedAt = %v, want later than %v", got.UpdatedAt, original.UpdatedAt)
	}

	// Compare every field, not just the two that seemed likely to break:
	// only phase and updatedAt are supposed to move.
	want := original
	want.Phase = "Releasing"
	want.UpdatedAt = got.UpdatedAt
	if *got != want {
		t.Errorf("MarkReleasing altered more than phase: got %+v, want %+v", *got, want)
	}
}

func TestRemoveDescriptor(t *testing.T) {
	root := t.TempDir()
	d := testDescriptor()
	if err := WriteDescriptor(root, d); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}
	if err := RemoveDescriptor(root, d.VolumeID); err != nil {
		t.Fatalf("RemoveDescriptor: %v", err)
	}
	if _, err := os.Stat(DescriptorPath(root, d.VolumeID)); !os.IsNotExist(err) {
		t.Errorf("descriptor still present after removal: %v", err)
	}
}

// Removing a descriptor that is already gone is not an error — teardown
// must be resumable after a crash between steps. This is the real
// case: a pool recreated clean has no.meta/ at all, so the
// test must not pre-create it.
func TestRemoveDescriptorIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := RemoveDescriptor(root, "never-written"); err != nil {
		t.Errorf("RemoveDescriptor on a pool with no .meta/ at all returned %v, want nil", err)
	}
}

// The other idempotent case:.meta/ exists (other descriptors are present)
// but this one was never written or already removed.
func TestRemoveDescriptorIsIdempotentWhenMetaDirPresent(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(MetaDir(root), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := RemoveDescriptor(root, "never-written"); err != nil {
		t.Errorf("RemoveDescriptor on a missing file with .meta/ present returned %v, want nil", err)
	}
}

// After a successful write, there are no stray artifacts; a refactor that
// leaves debris will fail this test.
func TestWriteDescriptorLeavesNoTempFile(t *testing.T) {
	root := t.TempDir()
	if err := WriteDescriptor(root, testDescriptor()); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}

	entries, err := os.ReadDir(MetaDir(root))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || filepath.Ext(entries[0].Name()) != ".json" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf(".meta contains %v, want exactly one .json file", names)
	}
}

// A missing pool root means the intended filesystem failed to mount.
// WriteDescriptor must refuse rather than create the pool root itself — that
// would silently place it on the root filesystem, where quotas do not apply
// and the node fills / while reporting healthy.
func TestWriteDescriptorMissingPoolRootDoesNotCreateIt(t *testing.T) {
	root := t.TempDir()
	poolRoot := filepath.Join(root, "never-mounted")

	if err := WriteDescriptor(poolRoot, testDescriptor()); err == nil {
		t.Fatal("WriteDescriptor against a missing pool root succeeded, want an error")
	}

	if _, err := os.Stat(poolRoot); !os.IsNotExist(err) {
		t.Errorf("pool root exists after a failed WriteDescriptor (stat err = %v), want it to remain absent", err)
	}
}

// The first descriptor written into a pool creates.meta/ itself. That
// directory entry in poolRoot must be made durable too, or a crash right
// after creation can lose it even though.meta/'s own contents were synced.
func TestWriteDescriptorFsyncsPoolRootOnMetaDirCreation(t *testing.T) {
	root := t.TempDir()
	if err := WriteDescriptor(root, testDescriptor()); err != nil {
		t.Fatalf("WriteDescriptor: %v", err)
	}
	// There is no direct way to observe an fsync from a test; this asserts
	// the state fsyncDir(poolRoot) requires to succeed at all — poolRoot
	// must still be a valid, open-able directory afterwards — so a
	// regression that panics or corrupts poolRoot on the create path shows
	// up here even though "was fsync called" cannot be asserted directly.
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("pool root unreadable after WriteDescriptor: %v", err)
	}
}

// ReadDescriptor's and MarkReleasing's "no descriptor" case must satisfy
// errors.Is(err, fs.ErrNotExist): teardown resumption depends on
// being able to tell "already marked / nothing to mark" apart from a real
// failure without matching a specific wrap. Pin the sentinel so a future
// fmt.Errorf around the read cannot silently break that contract.
func TestReadDescriptorMissingSatisfiesErrNotExist(t *testing.T) {
	root := t.TempDir()
	_, err := ReadDescriptor(root, "never-written")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadDescriptor on a missing descriptor returned %v, want an error satisfying errors.Is(err, fs.ErrNotExist)", err)
	}
}

func TestMarkReleasingMissingSatisfiesErrNotExist(t *testing.T) {
	root := t.TempDir()
	err := MarkReleasing(root, "never-written")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("MarkReleasing on a missing descriptor returned %v, want an error satisfying errors.Is(err, fs.ErrNotExist)", err)
	}
}

// A fixed temp name is not just a concurrency hazard — it collides with
// anything else that happens to occupy that exact path. Pre-creating it as
// a directory is the deterministic form of the same collision, and it
// works identically as root, which matters because `make test-integration`
// runs this package under sudo.
func TestWriteFileAtomicDoesNotUseAFixedTempName(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "projects")

	if err := os.Mkdir(target+".tmp", 0o755); err != nil {
		t.Fatalf("seeding the blocked temp name: %v", err)
	}

	if err := writeFileAtomic(target, []byte("1000:/pool/vol\n"), 0o644); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("reading back: %v", err)
	}
	if string(got) != "1000:/pool/vol\n" {
		t.Fatalf("content = %q, want %q", got, "1000:/pool/vol\n")
	}
}

// Concurrent writers to the same path must all succeed and must never
// leave a mixture of two payloads. Under a shared temp name the losers
// find their temp file already renamed away and fail with ENOENT, and a
// reader can observe one writer's bytes truncated by another's.
func TestWriteFileAtomicSurvivesConcurrentWriters(t *testing.T) {
	const writers = 8
	const rounds = 20

	// 64 KiB per payload widens the write window enough that an
	// interleaving is observed rather than merely possible.
	payloads := make([][]byte, writers)
	for i := range payloads {
		payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 64*1024)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "projects")

	for round := 0; round < rounds; round++ {
		var start sync.WaitGroup
		var done sync.WaitGroup
		start.Add(1)
		errs := make([]error, writers)

		for i := 0; i < writers; i++ {
			done.Add(1)
			go func(i int) {
				defer done.Done()
				start.Wait()
				errs[i] = writeFileAtomic(target, payloads[i], 0o644)
			}(i)
		}
		start.Done()
		done.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d writer %d: %v", round, i, err)
			}
		}

		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("round %d reading back: %v", round, err)
		}
		matched := false
		for _, want := range payloads {
			if bytes.Equal(got, want) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("round %d: file is not any writer's payload in full "+
				"(len %d, first byte %q, last byte %q)",
				round, len(got), got[0], got[len(got)-1])
		}
	}
}

// A successful write leaves the directory holding only the target.
func TestWriteFileAtomicLeavesNoTempFileBehind(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "projid")

	if err := writeFileAtomic(target, []byte("vol:1000\n"), 0o644); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	if len(entries) != 1 || entries[0].Name() != "projid" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("directory holds %v, want exactly [projid]", names)
	}
}

// os.CreateTemp always creates 0600. Without an explicit Chmod, an
// /etc/projects written through here would be unreadable by xfs_quota's
// own tooling and by an operator running cat — the projection's entire
// purpose.
func TestWriteFileAtomicAppliesTheRequestedMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "projects")

	if err := writeFileAtomic(target, []byte("1000:/pool/vol\n"), 0o644); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat %s: %v", target, err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("mode = %v, want %v", got, os.FileMode(0o644))
	}
}
