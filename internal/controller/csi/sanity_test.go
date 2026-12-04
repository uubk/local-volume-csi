// SPDX-License-Identifier: Apache-2.0

package csi_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/controller/csi"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	nodecsi "github.com/uubk/local-volume-csi/internal/node/csi"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// TestCSISanity runs kubernetes-csi/csi-test against the real Identity
// and Controller services.
func TestCSISanity(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	// A real directory, because NodePublishVolume chmods the volume's
	// own path and the stand-in below creates it. /opt/local-volume does
	// not exist on a test machine, and until the Node service was
	// registered here nothing in this suite ever touched the filesystem.
	poolRoot, err := os.MkdirTemp("", "lvcsi-sanity-pool")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(poolRoot) })

	now := metav1.NewTime(time.Now())
	seed := []client.Object{
		&v1alpha1.LocalVolumePool{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec: v1alpha1.LocalVolumePoolSpec{
				Path:                 poolRoot,
				NodeIdentityKey:      "kubernetes.io/hostname",
				DefaultQuotaMode:     v1alpha1.QuotaModeEnforce,
				MaxOvercommitPercent: 100,
				MinInodesPerVolume:   8192,
				MaxInodeLimitPerGiB:  262144,
				ProjectIDRange:       v1alpha1.ProjectIDRange{Start: 70000, End: 99999},
			},
		},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{"kubernetes.io/hostname": "worker-01"},
		}},
		&v1alpha1.LocalVolumeNode{
			ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
			Status: v1alpha1.LocalVolumeNodeStatus{
				ObservedAt: now,
				NodeID:     "worker-01",
				PoolCount:  1,
				Pools: []v1alpha1.PoolStatus{{
					Name:                 "default",
					Path:                 poolRoot,
					FilesystemID:         "0x801",
					TotalBytes:           1 << 42,
					FilesystemAvailBytes: 1 << 42,
					PoolLimitBytes:       1 << 42,
					AllocatableBytes:     1 << 42,
				}},
				Conditions: []metav1.Condition{{
					Type: "Ready", Status: metav1.ConditionTrue,
					Reason: "Ready", LastTransitionTime: now,
				}},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LocalVolume{}, &v1alpha1.LocalVolumeNode{}).
		WithObjects(seed...).
		Build()

	service := &csi.Controller{
		Client:    fakeClient,
		APIReader: fakeClient,
		// csi-sanity creates and deletes volumes back to back, so the
		// waits must resolve in milliseconds. The driver goroutine below
		// is what makes them resolve at all.
		PollInterval:     2 * time.Millisecond,
		ProvisionTimeout: 10 * time.Second,
		NodeStatusMaxAge: time.Hour,
	}

	// Stands in for the node agent, whose behaviour is the node package's
	// and is proven against a real apiserver and a real XFS elsewhere.
	// All this has to do is close the loop CreateVolume and DeleteVolume
	// wait on.
	driverCtx, stopDriver := context.WithCancel(context.Background())
	driverDone := make(chan struct{})
	go func() {
		defer close(driverDone)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-driverCtx.Done():
				return
			case <-ticker.C:
				driveSanityVolumes(driverCtx, fakeClient)
			}
		}
	}()
	t.Cleanup(func() { stopDriver(); <-driverDone })

	// os.MkdirTemp rather than t.TempDir(): a unix socket address is
	// capped at 104 bytes on Darwin and t.TempDir() embeds the test
	// function's name, which pushes a path under /var/folders/... past the
	// cap. The same constraint applies in internal/csi's server tests.
	dir, err := os.MkdirTemp("", "lvcsi-sanity")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "csi.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}

	srv := grpc.NewServer()
	csispec.RegisterIdentityServer(srv, &localcsi.IdentityService{
		Capabilities: localcsi.ControllerPluginCapabilities(),
	})
	csispec.RegisterControllerServer(srv, service)
	csispec.RegisterNodeServer(srv, &nodecsi.Node{
		Client:    fakeClient,
		APIReader: fakeClient,
		// The mount itself is faked: csi-sanity runs on any platform,
		// including the macOS laptop this is developed on, and a bind
		// mount is a privileged Linux syscall. What this layer proves is
		// CSI CONFORMANCE — gRPC codes, idempotency, capability
		// consistency — while the mount is proven for real by the
		// privileged suite.
		Mounter:  newSanityMounter(),
		FS:       sanityVolumeFilesystem{},
		NodeName: "worker-01",
		// csi-sanity creates and expands back to back, so the
		// convergence wait must resolve in milliseconds. The driver
		// goroutine below is what makes it resolve at all.
		PollInterval:  2 * time.Millisecond,
		ExpandTimeout: 10 * time.Second,
	})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	cfg := sanity.NewTestConfig()
	cfg.Address = "unix://" + sock
	cfg.TargetPath = filepath.Join(dir, "mount")
	cfg.StagingPath = filepath.Join(dir, "staging")
	cfg.TestVolumeSize = 1 << 30
	cfg.TestVolumeParameters = map[string]string{csi.ParamPool: "default"}

	// sanity.Test would call RunSpecs itself with no way to filter.
	// Register the specs, then run them ourselves.
	sanity.GinkgoTest(&cfg)
	gomega.RegisterFailHandler(ginkgo.Fail)
	suiteCfg, reporterCfg := ginkgo.GinkgoConfiguration()
	ginkgo.RunSpecs(t, "CSI Sanity", suiteCfg, reporterCfg)
}

// sanityMounter records mounts in memory. csi-sanity runs on any
// platform and a bind mount does not, so this stands in for the syscall
// — and only for the syscall.
type sanityMounter struct {
	mounted map[string]string
}

func newSanityMounter() *sanityMounter {
	return &sanityMounter{mounted: map[string]string{}}
}

func (m *sanityMounter) Mount(source, target string, _ bool) error {
	m.mounted[target] = source
	return nil
}

func (m *sanityMounter) Unmount(target string) error {
	if _, ok := m.mounted[target]; !ok {
		return fmt.Errorf("%s is not a mount point", target)
	}
	delete(m.mounted, target)
	return nil
}

func (m *sanityMounter) IsMountPoint(target string) (bool, error) {
	_, ok := m.mounted[target]
	return ok, nil
}

// sanityVolumeFilesystem answers quota reads with a fixed, non-zero
// usage. csi-sanity asserts that NodeGetVolumeStats returns a usage
// block, not what is in it; the real numbers are proven against a real
// XFS by the loopback suite.
type sanityVolumeFilesystem struct{}

func (sanityVolumeFilesystem) Stamp(string, uint32) error                       { return nil }
func (sanityVolumeFilesystem) VerifyStamp(string) (uint32, error)               { return 0, nil }
func (sanityVolumeFilesystem) ApplyLimits(string, uint32, uint64, uint64) error { return nil }

func (sanityVolumeFilesystem) ReadUsage(string, uint32) (*agent.VolumeUsage, error) {
	return &agent.VolumeUsage{BlockBytes: 1 << 20, InodeCount: 12}, nil
}

// StampTree is not exercised by the sanity suite -- it never adopts a
// volume, so this stub reports a completed no-op walk, matching every
// other method here.
func (sanityVolumeFilesystem) StampTree(context.Context, string, uint32, agent.StampOptions) (*agent.StampProgress, error) {
	return &agent.StampProgress{InodesStamped: 1, Cursor: ".", Completed: true}, nil
}

// driveSanityVolumes is the node agent's half of the protocol, reduced to
// what the controller observes.
func driveSanityVolumes(ctx context.Context, c client.Client) {
	var volumes v1alpha1.LocalVolumeList
	if err := c.List(ctx, &volumes); err != nil {
		return
	}
	for i := range volumes.Items {
		volume := &volumes.Items[i]

		if volume.DeletionTimestamp != nil {
			if len(volume.Finalizers) > 0 {
				volume.Finalizers = nil
				_ = c.Update(ctx, volume)
			}
			continue
		}
		if len(volume.Finalizers) == 0 {
			volume.Finalizers = []string{"localvolume.k8s.maxf.dev/node-cleanup"}
			if err := c.Update(ctx, volume); err != nil {
				continue
			}
		}
		// Failed is terminal. Kept identical to
		// create_test.go's driveVolumes, which carries the same guard --
		// this is the THIRD copy of this stand-in in the branch.
		if volume.Status.Phase == v1alpha1.VolumePhaseFailed {
			continue
		}
		if volume.Status.Phase != v1alpha1.VolumePhaseReady ||
			volume.Status.ObservedGeneration < volume.Generation {
			// The real agent creates the directory before reporting
			// Ready, and NodePublishVolume now depends on it existing:
			// it chmods spec.path. This is the agent's
			// behaviour reproduced, not a test convenience.
			_ = volumefs.CreateVolumeDir(volume.Spec.Path)

			volume.Status.Phase = v1alpha1.VolumePhaseReady
			volume.Status.ProjectID = 70000
			volume.Status.InodeLimit = 262144
			volume.Status.AppliedQuotaBytes = volume.Spec.RequestedBytes
			// NodeExpandVolume waits on this and nothing else.
			//A stand-in that leaves it at zero makes every
			// expansion wait out its deadline — which is precisely the
			// hang the design forbids, arrived at from the test side.
			volume.Status.ObservedGeneration = volume.Generation
			_ = c.Status().Update(ctx, volume)
		}
	}
}
