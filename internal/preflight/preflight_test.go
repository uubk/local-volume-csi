// SPDX-License-Identifier: Apache-2.0

package preflight

import (
	"reflect"
	"strings"
	"testing"
)

// A trimmed mountinfo from a node with / on ext4, a dedicated XFS data disk
// mounted twice (once through a bind of its root), a bind of a subdirectory,
// an XFS /boot, another driver's volume under the kubelet directory, and the
// usual pseudo filesystems.
const sampleMountInfo = `21 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
22 21 0:5 / /proc rw,nosuid shared:2 - proc proc rw
23 21 0:20 / /run rw,nosuid shared:3 - tmpfs tmpfs rw
24 21 8:2 / /boot rw,relatime shared:4 - xfs /dev/sda2 rw,attr2
25 21 8:16 / /srv/data rw,relatime shared:5 - xfs /dev/sdb rw,attr2,inode64,prjquota
26 21 8:16 / /srv/data/also\040here rw,relatime shared:5 - xfs /dev/sdb rw,prjquota
27 21 8:16 /sub /opt/sub rw,relatime shared:5 - xfs /dev/sdb rw,prjquota
28 21 8:32 / /var/lib/kubelet/plugins/kubernetes.io/csi/x/globalmount rw shared:6 - xfs /dev/sdc rw
29 21 7:0 / /snap/core/1 ro shared:7 - squashfs /dev/loop0 ro
30 21 0:30 / /var/lib/containerd/overlay rw - overlay overlay rw,lowerdir=/a
`

func parseSample(t *testing.T) []Mount {
	t.Helper()
	mounts, err := ParseMountInfo(strings.NewReader(sampleMountInfo))
	if err != nil {
		t.Fatal(err)
	}
	return mounts
}

func TestParseMountInfo(t *testing.T) {
	mounts := parseSample(t)
	if len(mounts) != 10 {
		t.Fatalf("parsed %d mounts, want 10", len(mounts))
	}
	want := Mount{Device: "8:16", Root: "/", MountPoint: "/srv/data/also here", FSType: "xfs",
		Source: "/dev/sdb", Options: "rw,relatime,rw,prjquota"}
	if mounts[5] != want {
		t.Errorf("mount[5] = %+v, want %+v", mounts[5], want)
	}
	if mounts[6].Root != "/sub" {
		t.Errorf("bind root = %q, want /sub", mounts[6].Root)
	}
}

func TestParseMountInfoRejectsMalformed(t *testing.T) {
	for _, line := range []string{
		"21 1 8:1 / / rw",                 // no separator
		"21 1 8:1 / / rw shared:1 - ext4", // no source
		"21 1 8:1 / / rw shared:1 -",      // nothing after separator
	} {
		if _, err := ParseMountInfo(strings.NewReader(line + "\n")); err == nil {
			t.Errorf("ParseMountInfo(%q) succeeded", line)
		}
	}
}

func TestCandidates(t *testing.T) {
	var got []string
	for _, m := range Candidates(parseSample(t)) {
		got = append(got, m.MountPoint)
	}
	// / (ext4), and the data disk once at its shortest mount point. /boot,
	// the kubelet volume, the bind of /sub, squashfs and pseudo filesystems
	// are not candidates.
	want := []string{"/", "/srv/data"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Candidates = %v, want %v", got, want)
	}
}

func TestCandidatesKeepsShortestMountPointWhicheverComesFirst(t *testing.T) {
	mounts := []Mount{
		{Device: "8:16", Root: "/", MountPoint: "/srv/data/long", FSType: "xfs"},
		{Device: "8:16", Root: "/", MountPoint: "/srv/data", FSType: "xfs"},
	}
	got := Candidates(mounts)
	if len(got) != 1 || got[0].MountPoint != "/srv/data" {
		t.Errorf("Candidates = %+v", got)
	}
}

func TestHolds(t *testing.T) {
	mounts := parseSample(t)
	root := Holds(mounts, "8:1")
	// Everything but /var/lib/kubelet's sub-mounts lives on /.
	want := []string{"/", "/var/lib/kubelet", "/var/lib/containerd", "/var/lib/docker", "/var/lib/rancher", "/var/log"}
	if !reflect.DeepEqual(root, want) {
		t.Errorf("Holds(root) = %v, want %v", root, want)
	}
	if got := Holds(mounts, "8:16"); got != nil {
		t.Errorf("Holds(data) = %v, want none", got)
	}

	// A dedicated kubelet filesystem moves /var/lib/kubelet off /.
	mounts = append(mounts, Mount{Device: "8:48", Root: "/", MountPoint: "/var/lib/kubelet", FSType: "xfs"})
	if got := Holds(mounts, "8:48"); !reflect.DeepEqual(got, []string{"/var/lib/kubelet"}) {
		t.Errorf("Holds(kubelet disk) = %v", got)
	}
}

func TestOwningMountMatchesByComponent(t *testing.T) {
	mounts := []Mount{
		{Device: "1", MountPoint: "/"},
		{Device: "2", MountPoint: "/var/lib/kube"},
	}
	if m, _ := OwningMount(mounts, "/var/lib/kubelet"); m.Device != "1" {
		t.Errorf("/var/lib/kubelet owned by %+v, want the root mount", m)
	}
	// Two mounts at one point: the later hides the earlier.
	mounts = append(mounts, Mount{Device: "3", MountPoint: "/var/lib/kube"})
	if m, _ := OwningMount(mounts, "/var/lib/kube/x"); m.Device != "3" {
		t.Errorf("over-mounted path owned by %+v, want the later mount", m)
	}
}

func TestSuggestedPoolPath(t *testing.T) {
	for mp, want := range map[string]string{
		"/var/lib/local-volume": "/var/lib/local-volume/default",
		"/srv/data/":            "/srv/data/default",
	} {
		if got := SuggestedPoolPath(mp); got != want {
			t.Errorf("SuggestedPoolPath(%q) = %q, want %q", mp, got, want)
		}
	}
}

func TestKernelSupported(t *testing.T) {
	for release, want := range map[string]bool{
		"5.14.0-427.el9.x86_64": true,
		"5.13.19":               false,
		"5.15":                  true,
		"6.1.0-21-amd64":        true,
		"4.19.0":                false,
		"5.14-rc3":              true,
		"5.4.0-150-generic":     false,
	} {
		got, err := KernelSupported(release)
		if err != nil || got != want {
			t.Errorf("KernelSupported(%q) = %v, %v; want %v", release, got, err, want)
		}
	}
	for _, bad := range []string{"", "6", "x.y"} {
		if _, err := KernelSupported(bad); err == nil {
			t.Errorf("KernelSupported(%q) succeeded", bad)
		}
	}
}
