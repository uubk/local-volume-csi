// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

func TestSetAndGetProjectID(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})
	dir := filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := quota.SetProjectID(dir, 74213); err != nil {
		t.Fatalf("SetProjectID: %v", err)
	}
	got, err := quota.GetProjectID(dir)
	if err != nil {
		t.Fatalf("GetProjectID: %v", err)
	}
	if got != 74213 {
		t.Errorf("got project %d, want 74213", got)
	}
}

// PROJINHERIT is what makes the O(1) stamping strategy work: new files pick
// up the project without us touching them.
func TestNewFilesInheritProjectID(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})
	dir := filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := quota.SetProjectID(dir, 4242); err != nil {
		t.Fatal(err)
	}

	child := filepath.Join(dir, "created-after.txt")
	if err := os.WriteFile(child, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := quota.GetProjectID(child)
	if err != nil {
		t.Fatalf("GetProjectID(child): %v", err)
	}
	if got != 4242 {
		t.Errorf("child has project %d, want 4242 inherited", got)
	}
}

// The mirror image, and the reason adoption needs a tree walk: files that
// already existed keep project 0.
func TestPreexistingFilesDoNotInheritProjectID(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})
	dir := filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(dir, "created-before.txt")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := quota.SetProjectID(dir, 4242); err != nil {
		t.Fatal(err)
	}

	got, err := quota.GetProjectID(existing)
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Errorf("pre-existing file has project %d, want 0 (walk required)", got)
	}
}

func TestSetProjectIDIsIdempotent(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})
	dir := filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := quota.SetProjectID(dir, 99); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	got, _ := quota.GetProjectID(dir)
	if got != 99 {
		t.Errorf("got %d after repeated sets, want 99", got)
	}
}
