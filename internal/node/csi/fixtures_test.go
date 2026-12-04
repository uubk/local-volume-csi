// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/mount"
	"github.com/uubk/local-volume-csi/internal/node/agent"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// newTestNode builds a Node over a fake client seeded with objects.
func newTestNode(t *testing.T, nodeName string, m mount.Mounter, objects ...client.Object) *Node {
	t.Helper()

	c := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithStatusSubresource(&v1alpha1.LocalVolume{}, &v1alpha1.LocalVolumeNode{}).
		WithObjects(objects...).
		Build()

	return &Node{
		Client:    c,
		APIReader: c,
		Mounter:   m,
		FS:        newFakeVolumeFilesystem(),
		NodeName:  nodeName,
		// Short enough that a convergence-wait test finishes quickly,
		// long enough not to be a busy loop under -race.
		PollInterval:  5 * time.Millisecond,
		ExpandTimeout: 2 * time.Second,
	}
}

func testPool(name, path string, mutate ...func(*v1alpha1.LocalVolumePool)) *v1alpha1.LocalVolumePool {
	pool := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:                 path,
			NodeIdentityKey:      "kubernetes.io/hostname",
			DefaultQuotaMode:     v1alpha1.QuotaModeEnforce,
			MaxOvercommitPercent: 100,
			MinInodesPerVolume:   8192,
			MaxInodeLimitPerGiB:  262144,
			ProjectIDRange:       v1alpha1.ProjectIDRange{Start: 70000, End: 99999},
		},
	}
	for _, m := range mutate {
		m(pool)
	}
	return pool
}

func testNode(name string, labels map[string]string) *corev1.Node {
	if labels == nil {
		labels = map[string]string{}
	}
	if _, ok := labels["kubernetes.io/hostname"]; !ok {
		labels["kubernetes.io/hostname"] = name
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func testVolume(name, nodeID, poolName, path string, mutate ...func(*v1alpha1.LocalVolume)) *v1alpha1.LocalVolume {
	volume := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            nodeID,
			PoolName:          poolName,
			Path:              path,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:      v1alpha1.VolumePhaseReady,
			ProjectID:  70001,
			InodeLimit: 262144,
		},
	}
	for _, m := range mutate {
		m(volume)
	}
	return volume
}

// fakeMounter records mounts in memory. It does NOT create or remove the
// target directory: that is the service's own os call, deliberately not
// behind the seam, and faking it here would make csi-sanity's
// "should remove target path" prove nothing.
type fakeMounter struct {
	mounted  map[string]string // target -> source
	readOnly map[string]bool

	// mountCalls counts every call to Mount, including failed ones. The
	// map above records at most one entry per target and so cannot see
	// a target mounted twice (a stack); this can.
	mountCalls int

	mountErr   error
	unmountErr error
	isMountErr error

	// dead is how many mounts of a filesystem that has shut down are stacked
	// on a target. The kernel answers EIO about such a target and still
	// detaches one mount per unmount.
	dead map[string]int
	// unmountCalls counts every call to Unmount, including failed ones.
	unmountCalls int
}

func newFakeMounter() *fakeMounter {
	return &fakeMounter{mounted: map[string]string{}, readOnly: map[string]bool{}, dead: map[string]int{}}
}

func (f *fakeMounter) Mount(source, target string, readOnly bool) error {
	f.mountCalls++
	if f.mountErr != nil {
		return f.mountErr
	}
	f.mounted[target] = source
	f.readOnly[target] = readOnly
	return nil
}

func (f *fakeMounter) Unmount(target string) error {
	f.unmountCalls++
	if f.unmountErr != nil {
		return f.unmountErr
	}
	if f.dead[target] > 0 {
		f.dead[target]--
		return nil
	}
	if _, ok := f.mounted[target]; !ok {
		// The real mounter returns EINVAL here, and the bounded loop in
		// NodeUnpublishVolume depends on the difference between "already
		// clean" and "would not detach".
		return fmt.Errorf("fakeMounter: %s is not a mount point", target)
	}
	delete(f.mounted, target)
	delete(f.readOnly, target)
	return nil
}

func (f *fakeMounter) IsMountPoint(target string) (bool, error) {
	if f.isMountErr != nil {
		return false, f.isMountErr
	}
	if f.dead[target] > 0 {
		return false, fmt.Errorf("statx %s: %w", target, syscall.EIO)
	}
	_, ok := f.mounted[target]
	return ok, nil
}

// fakeVolumeFilesystem serves pre-programmed quota answers. It is a
// second copy of the one in internal/node/agent because Go cannot share
// test helpers across packages; it implements the same interface, and
// the compiler is what keeps the two in step.
type fakeVolumeFilesystem struct {
	usage    map[uint32]agent.VolumeUsage
	usageErr error

	// lastReadUsagePoolPath records the poolPath argument of the most
	// recent ReadUsage call. The map above keys purely on project ID, so
	// it cannot see WHICH path a caller passed — a caller that reads the
	// volume's directory instead of the pool's would get exactly the
	// same answer from it.
	lastReadUsagePoolPath string
}

func newFakeVolumeFilesystem() *fakeVolumeFilesystem {
	return &fakeVolumeFilesystem{usage: map[uint32]agent.VolumeUsage{}}
}

func (f *fakeVolumeFilesystem) Stamp(string, uint32) error                       { return nil }
func (f *fakeVolumeFilesystem) VerifyStamp(string) (uint32, error)               { return 0, nil }
func (f *fakeVolumeFilesystem) ApplyLimits(string, uint32, uint64, uint64) error { return nil }

func (f *fakeVolumeFilesystem) ReadUsage(poolPath string, projectID uint32) (*agent.VolumeUsage, error) {
	f.lastReadUsagePoolPath = poolPath
	if f.usageErr != nil {
		return nil, f.usageErr
	}
	usage := f.usage[projectID]
	return &usage, nil
}

// StampTree is not exercised by anything in this package -- the node service never
// drives the adoption walk, that is VolumeReconciler's job -- so this
// stub reports a completed no-op walk, matching every other method here.
func (f *fakeVolumeFilesystem) StampTree(context.Context, string, uint32, agent.StampOptions) (*agent.StampProgress, error) {
	return &agent.StampProgress{InodesStamped: 1, Cursor: ".", Completed: true}, nil
}
