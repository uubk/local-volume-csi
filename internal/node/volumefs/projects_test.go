// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"os"
	"path/filepath"
	"testing"
)

// managedRange covers the IDs entries() uses.
func managedRange() []ProjectIDRange {
	return []ProjectIDRange{{Start: 70000, End: 99999}}
}

func entries() []ProjectEntry {
	return []ProjectEntry{
		{ID: 74213, Name: "pvc-3f2c1b9e", Path: "/opt/local-volume/pvc-3f2c1b9e"},
		{ID: 70001, Name: "pvc-8a41ff02", Path: "/opt/local-volume/pvc-8a41ff02"},
	}
}

// xfs_quota's formats are fixed: /etc/projects is id:path, /etc/projid is
// name:id.
func TestSyncProjectFilesWritesXfsQuotaFormats(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("SyncProjectFiles: %v", err)
	}

	gotProjects, err := os.ReadFile(projects)
	if err != nil {
		t.Fatalf("read projects: %v", err)
	}
	wantProjects := "70001:/opt/local-volume/pvc-8a41ff02\n74213:/opt/local-volume/pvc-3f2c1b9e\n"
	if string(gotProjects) != wantProjects {
		t.Errorf("projects =\n%q\nwant\n%q", gotProjects, wantProjects)
	}

	gotProjid, err := os.ReadFile(projid)
	if err != nil {
		t.Fatalf("read projid: %v", err)
	}
	wantProjid := "pvc-3f2c1b9e:74213\npvc-8a41ff02:70001\n"
	if string(gotProjid) != wantProjid {
		t.Errorf("projid =\n%q\nwant\n%q", gotProjid, wantProjid)
	}
}

// Within the managed range, a removed volume disappears rather than
// lingering — the projection is wholesale for IDs we manage, even though
// it is additive for IDs we do not.
func TestSyncProjectFilesReplacesPreviousContentWithinManagedRange(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if err := SyncProjectFiles(projects, projid, managedRange(), entries()[:1]); err != nil {
		t.Fatalf("second sync: %v", err)
	}

	got, err := os.ReadFile(projects)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := "74213:/opt/local-volume/pvc-3f2c1b9e\n"
	if string(got) != want {
		t.Errorf("projects = %q, want %q — stale entries within the managed range were not removed", got, want)
	}
}

func TestSyncProjectFilesWithNoEntriesTruncatesManagedRange(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if err := SyncProjectFiles(projects, projid, managedRange(), nil); err != nil {
		t.Fatalf("empty sync: %v", err)
	}

	got, err := os.ReadFile(projects)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("projects = %q, want empty", got)
	}
}

// An unwritable path must return an error rather than panicking. The
// caller treats it as non-fatal — these files are a projection, never a
// source of truth — but that decision belongs to the caller,
// so this function must report honestly.
func TestSyncProjectFilesReportsAnUnwritablePath(t *testing.T) {
	dir := t.TempDir()
	unwritable := filepath.Join(dir, "no-such-dir", "projects")

	err := SyncProjectFiles(unwritable, filepath.Join(dir, "projid"), managedRange(), entries())
	if err == nil {
		t.Error("SyncProjectFiles on an unwritable path returned nil, want an error")
	}
}

// After a successful write, there are no stray artifacts; a refactor that
// leaves debris will fail this test.
func TestSyncProjectFilesLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	if err := SyncProjectFiles(filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), managedRange(), entries()); err != nil {
		t.Fatalf("SyncProjectFiles: %v", err)
	}

	found, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(found) != 2 {
		names := make([]string, len(found))
		for i, e := range found {
			names[i] = e.Name()
		}
		t.Errorf("directory contains %v, want exactly projects and projid", names)
	}
}

// A failed write must leave no debris. This is what the temp-and-rename
// protocol buys that a bare os.WriteFile does not: the final path is
// either the old content or the new one, never a partial file, and a
// failure leaves nothing behind to confuse the next reader.
func TestWriteFileAtomicCleansUpAfterAFailedRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "occupied")

	// A directory at the target makes os.Rename fail.
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("pre-create: %v", err)
	}

	if err := writeFileAtomic(target, []byte("payload"), 0o644); err == nil {
		t.Fatal("writeFileAtomic over a directory returned nil, want an error")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	if len(entries) != 1 || entries[0].Name() != "occupied" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("directory holds %v, want exactly [occupied]", names)
	}
}

// The projection must be additive, not exclusive: kubelet's own fsquota and
// an admin's hand-maintained entries share these node-global files with us.
// A line whose ID falls outside every managed range is someone
// else's and must survive a sync untouched.
func TestSyncProjectFilesPreservesForeignEntryOutsideManagedRange(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	foreignProjectsLine := "5000:/var/lib/kubelet/pods/foo"
	foreignProjidLine := "kubelet-ephemeral-storage:5000"
	if err := os.WriteFile(projects, []byte(foreignProjectsLine+"\n"), 0o644); err != nil {
		t.Fatalf("seed projects: %v", err)
	}
	if err := os.WriteFile(projid, []byte(foreignProjidLine+"\n"), 0o644); err != nil {
		t.Fatalf("seed projid: %v", err)
	}

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("SyncProjectFiles: %v", err)
	}

	gotProjects, err := os.ReadFile(projects)
	if err != nil {
		t.Fatalf("read projects: %v", err)
	}
	if !containsLine(string(gotProjects), foreignProjectsLine) {
		t.Errorf("projects =\n%q\nwant the foreign line %q preserved", gotProjects, foreignProjectsLine)
	}

	gotProjid, err := os.ReadFile(projid)
	if err != nil {
		t.Fatalf("read projid: %v", err)
	}
	if !containsLine(string(gotProjid), foreignProjidLine) {
		t.Errorf("projid =\n%q\nwant the foreign line %q preserved", gotProjid, foreignProjidLine)
	}
}

// An entry inside the managed range but no longer present in the caller's
// set is ours and stale — it must be dropped, which is what lets a deleted
// volume's line disappear.
func TestSyncProjectFilesRemovesEntryInsideRangeButAbsentFromEntries(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	staleLine := "74999:/opt/local-volume/pvc-deleted"
	staleProjidLine := "pvc-deleted:74999"
	if err := os.WriteFile(projects, []byte(staleLine+"\n"), 0o644); err != nil {
		t.Fatalf("seed projects: %v", err)
	}
	if err := os.WriteFile(projid, []byte(staleProjidLine+"\n"), 0o644); err != nil {
		t.Fatalf("seed projid: %v", err)
	}

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("SyncProjectFiles: %v", err)
	}

	gotProjects, err := os.ReadFile(projects)
	if err != nil {
		t.Fatalf("read projects: %v", err)
	}
	if containsLine(string(gotProjects), staleLine) {
		t.Errorf("projects =\n%q\nwant the stale in-range line %q removed", gotProjects, staleLine)
	}

	gotProjid, err := os.ReadFile(projid)
	if err != nil {
		t.Fatalf("read projid: %v", err)
	}
	if containsLine(string(gotProjid), staleProjidLine) {
		t.Errorf("projid =\n%q\nwant the stale in-range line %q removed", gotProjid, staleProjidLine)
	}
}

// A line SyncProjectFiles cannot parse is assumed to belong to someone
// else's format, not treated as safe to discard.
func TestSyncProjectFilesPreservesUnparseableLine(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	garbageProjects := "# a hand-written comment, not id:path"
	garbageProjid := "not-a-valid-line-at-all"
	if err := os.WriteFile(projects, []byte(garbageProjects+"\n"), 0o644); err != nil {
		t.Fatalf("seed projects: %v", err)
	}
	if err := os.WriteFile(projid, []byte(garbageProjid+"\n"), 0o644); err != nil {
		t.Fatalf("seed projid: %v", err)
	}

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("SyncProjectFiles: %v", err)
	}

	gotProjects, err := os.ReadFile(projects)
	if err != nil {
		t.Fatalf("read projects: %v", err)
	}
	if !containsLine(string(gotProjects), garbageProjects) {
		t.Errorf("projects =\n%q\nwant the unparseable line %q preserved", gotProjects, garbageProjects)
	}

	gotProjid, err := os.ReadFile(projid)
	if err != nil {
		t.Fatalf("read projid: %v", err)
	}
	if !containsLine(string(gotProjid), garbageProjid) {
		t.Errorf("projid =\n%q\nwant the unparseable line %q preserved", gotProjid, garbageProjid)
	}
}

// A missing file is not an error and is treated as empty, so provisioning
// the very first volume on a node with no prior /etc/projects works.
func TestSyncProjectFilesMissingFileIsTreatedAsEmpty(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")

	if err := SyncProjectFiles(projects, projid, managedRange(), entries()); err != nil {
		t.Fatalf("SyncProjectFiles against files that do not yet exist: %v", err)
	}
	if _, err := os.Stat(projects); err != nil {
		t.Errorf("projects not created: %v", err)
	}
}

func containsLine(content, line string) bool {
	for _, l := range splitLines(content) {
		if l == line {
			return true
		}
	}
	return false
}

func splitLines(content string) []string {
	var lines []string
	start := 0
	for i, c := range content {
		if c == '\n' {
			lines = append(lines, content[start:i])
			start = i + 1
		}
	}
	if start < len(content) {
		lines = append(lines, content[start:])
	}
	return lines
}
