// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// Mount is one line of /proc/<pid>/mountinfo (proc(5)).
type Mount struct {
	Device     string // major:minor
	Root       string // the directory of the filesystem mounted here; "/" for a whole filesystem
	MountPoint string
	FSType     string
	Source     string
	Options    string // per-mount options, then the superblock's
}

// ParseMountInfo reads mountinfo lines. Mount points and roots are unescaped
// from the kernel's octal form (a space is \040).
func ParseMountInfo(r io.Reader) ([]Mount, error) {
	var mounts []Mount
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		// The optional fields end at a lone "-", followed by fstype, source
		// and super options.
		sep := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i
				break
			}
		}
		if len(fields) < 7 || sep < 0 || len(fields) < sep+3 {
			return nil, fmt.Errorf("mountinfo line %d: malformed: %q", n, line)
		}
		m := Mount{
			Device:     fields[2],
			Root:       unescape(fields[3]),
			MountPoint: unescape(fields[4]),
			FSType:     fields[sep+1],
			Source:     unescape(fields[sep+2]),
			Options:    fields[5],
		}
		if len(fields) > sep+3 {
			m.Options += "," + fields[sep+3]
		}
		mounts = append(mounts, m)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading mountinfo: %w", err)
	}
	return mounts, nil
}

func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// diskFSTypes are the filesystem types reported as candidates. Pseudo and
// read-only image filesystems (tmpfs, overlay, squashfs, vfat EFI partitions)
// cannot back a pool and would only bury the answer.
var diskFSTypes = map[string]bool{
	"xfs": true, "ext2": true, "ext3": true, "ext4": true,
	"btrfs": true, "f2fs": true, "zfs": true, "bcachefs": true,
}

// excludedMountPrefixes hold mounts that belong to someone else: other
// drivers' volumes under the kubelet directory, container runtime state,
// and the boot partition.
var excludedMountPrefixes = []string{
	"/boot",
	"/var/lib/kubelet",
	"/var/lib/containerd",
	"/var/lib/docker",
	"/var/lib/rancher/k3s/agent",
	"/run",
}

// InfrastructurePaths are the host paths reported in Filesystem.Holds.
var InfrastructurePaths = []string{
	"/",
	"/var/lib/kubelet",
	"/var/lib/containerd",
	"/var/lib/docker",
	"/var/lib/rancher",
	"/var/log",
}

// Candidates returns the disk-backed filesystems in mounts, one per device at
// its shortest mount point. Bind mounts of a subdirectory (Root other than
// "/") are skipped: they show part of a filesystem already listed.
func Candidates(mounts []Mount) []Mount {
	best := map[string]int{}
	var order []string
	for i, m := range mounts {
		if m.Root != "/" || !diskFSTypes[m.FSType] || excluded(m.MountPoint) {
			continue
		}
		j, seen := best[m.Device]
		if !seen {
			order = append(order, m.Device)
			best[m.Device] = i
			continue
		}
		if len(m.MountPoint) < len(mounts[j].MountPoint) {
			best[m.Device] = i
		}
	}
	out := make([]Mount, 0, len(order))
	for _, dev := range order {
		out = append(out, mounts[best[dev]])
	}
	return out
}

func excluded(mountPoint string) bool {
	for _, p := range excludedMountPrefixes {
		if within(mountPoint, p) {
			return true
		}
	}
	return false
}

// within reports whether p is dir or below it, by path component.
func within(p, dir string) bool {
	if dir == "/" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// OwningMount returns the mount that serves hostPath: the longest mount point
// containing it, and among equal ones the last, which hides the others.
func OwningMount(mounts []Mount, hostPath string) (Mount, bool) {
	hostPath = path.Clean(hostPath)
	best := -1
	for i, m := range mounts {
		if !within(hostPath, m.MountPoint) {
			continue
		}
		if best < 0 || len(m.MountPoint) >= len(mounts[best].MountPoint) {
			best = i
		}
	}
	if best < 0 {
		return Mount{}, false
	}
	return mounts[best], true
}

// Holds returns the InfrastructurePaths whose owning mount is on device.
func Holds(mounts []Mount, device string) []string {
	var out []string
	for _, p := range InfrastructurePaths {
		if m, ok := OwningMount(mounts, p); ok && m.Device == device {
			out = append(out, p)
		}
	}
	return out
}

// SuggestedPoolPath proposes a pool directory on the filesystem mounted at
// mountPoint: a subdirectory, because a pool on the mount point itself can
// never get a second pool beside it.
func SuggestedPoolPath(mountPoint string) string {
	return path.Join(mountPoint, "default")
}

// PreparePoolCommand creates a pool directory with the mode the agent requires.
func PreparePoolCommand(p string) string {
	return "install -d -o root -g root -m 0700 " + p
}

// FixPoolModeCommand corrects an existing directory's mode and owner.
func FixPoolModeCommand(p string) string {
	return fmt.Sprintf("chmod 0700 %s && chown root:root %s", p, p)
}
