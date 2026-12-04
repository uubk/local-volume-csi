// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Where xfs_quota looks by default.
const (
	DefaultProjectsPath = "/etc/projects"
	DefaultProjidPath   = "/etc/projid"
)

// ProjectEntry is one volume's projection into the xfs_quota project files.
type ProjectEntry struct {
	ID   uint32
	Name string
	Path string
}

// ProjectIDRange bounds the IDs one pool may allocate. Lines outside every
// managed range are preserved verbatim by SyncProjectFiles: they belong to
// some other allocator (kubelet's fsquota, containerd's overlay2 quotas, or
// an admin's own entry), not to us.
type ProjectIDRange struct {
	Start uint32
	End   uint32
}

func (r ProjectIDRange) contains(id uint32) bool { return id >= r.Start && id <= r.End }

func inAnyRange(id uint32, ranges []ProjectIDRange) bool {
	for _, r := range ranges {
		if r.contains(id) {
			return true
		}
	}
	return false
}

// SyncProjectFiles merges the supplied set into both files.
func SyncProjectFiles(projectsPath, projidPath string, managed []ProjectIDRange, entries []ProjectEntry) error {
	byID := append([]ProjectEntry(nil), entries...)
	sort.Slice(byID, func(i, j int) bool { return byID[i].ID < byID[j].ID })

	byName := append([]ProjectEntry(nil), entries...)
	sort.Slice(byName, func(i, j int) bool { return byName[i].Name < byName[j].Name })

	foreignProjects, err := foreignLines(projectsPath, managed, projectsLineID)
	if err != nil {
		return err
	}
	foreignProjid, err := foreignLines(projidPath, managed, projidLineID)
	if err != nil {
		return err
	}

	var projects strings.Builder
	for _, line := range foreignProjects {
		fmt.Fprintf(&projects, "%s\n", line)
	}
	for _, e := range byID {
		fmt.Fprintf(&projects, "%d:%s\n", e.ID, e.Path)
	}

	var projid strings.Builder
	for _, line := range foreignProjid {
		fmt.Fprintf(&projid, "%s\n", line)
	}
	for _, e := range byName {
		fmt.Fprintf(&projid, "%s:%d\n", e.Name, e.ID)
	}

	if err := writeFileAtomic(projectsPath, []byte(projects.String()), 0o644); err != nil {
		return err
	}
	return writeFileAtomic(projidPath, []byte(projid.String()), 0o644)
}

// projectsLineID extracts the project ID from an /etc/projects line
// (id:path). ok is false when the line does not parse, in which case the
// caller preserves it verbatim rather than guessing it is safe to drop.
func projectsLineID(line string) (id uint32, ok bool) {
	idx := strings.Index(line, ":")
	if idx <= 0 {
		return 0, false
	}
	parsed, err := strconv.ParseUint(line[:idx], 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(parsed), true
}

// projidLineID extracts the project ID from an /etc/projid line (name:id).
// It splits on the last colon: xfs project names are conventionally simple,
// but the ID field is always the trailing decimal run, so anchoring there is
// the more robust parse.
func projidLineID(line string) (id uint32, ok bool) {
	idx := strings.LastIndex(line, ":")
	if idx < 0 || idx == len(line)-1 {
		return 0, false
	}
	parsed, err := strconv.ParseUint(line[idx+1:], 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(parsed), true
}

// foreignLines reads an existing project file and returns the lines that
// must survive a sync: anything that fails to parse, plus anything whose ID
// parses but falls outside every managed range. A missing file is treated
// as empty, not an error.
func foreignLines(path string, managed []ProjectIDRange, idOf func(string) (uint32, bool)) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		if id, ok := idOf(line); ok && inAnyRange(id, managed) {
			continue // ours: replaced below by the caller's current set.
		}
		kept = append(kept, line)
	}
	return kept, nil
}
