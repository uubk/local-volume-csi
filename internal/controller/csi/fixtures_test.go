// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// testNow anchors every fixture's timestamps so staleness can be tested
// by construction rather than by sleeping. metav1.Time serialises at
// whole-second precision, so a test that aged a status by sleeping would
// have to sleep for minutes.
var testNow = time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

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

// newTestController builds a Controller over a fake client seeded with
// objects.
func newTestController(t *testing.T, objects ...client.Object) *Controller {
	t.Helper()

	c := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithStatusSubresource(&v1alpha1.LocalVolume{}, &v1alpha1.LocalVolumeNode{}).
		WithObjects(objects...).
		Build()

	return &Controller{
		Client:    c,
		APIReader: c,
		Now:       func() time.Time { return testNow },
		// Short enough that a convergence-wait test finishes quickly, long
		// enough that it is not a busy loop under -race.
		PollInterval:     5 * time.Millisecond,
		ProvisionTimeout: 2 * time.Second,
	}
}

// testPool returns a usable pool. Values that matter to a test are set by
// the mutators, so a fixture change never silently rewrites another
// test's expectation.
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

// testNodeStatus returns a LocalVolumeNode that is Ready, fresh as of
// testNow, and hosting one pool with the given allocatable capacity.
func testNodeStatus(
	name, nodeID, poolName string, allocatable int64,
	mutate ...func(*v1alpha1.LocalVolumeNode),
) *v1alpha1.LocalVolumeNode {
	node := &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: v1alpha1.LocalVolumeNodeStatus{
			ObservedAt: metav1.NewTime(testNow),
			NodeID:     nodeID,
			Pools: []v1alpha1.PoolStatus{{
				Name:                 poolName,
				Path:                 "/opt/local-volume",
				FilesystemID:         "0x801",
				TotalBytes:           1 << 40,
				FilesystemAvailBytes: allocatable,
				PoolLimitBytes:       1 << 40,
				AllocatableBytes:     allocatable,
			}},
			Conditions: []metav1.Condition{{
				Type:               "Ready",
				Status:             metav1.ConditionTrue,
				Reason:             "Ready",
				LastTransitionTime: metav1.NewTime(testNow),
			}},
		},
	}
	for _, m := range mutate {
		m(node)
	}

	// Derive the aggregate fields the way the agent does, rather than
	// hand-setting them. GetCapacity's no-pool path now reads
	// status.allocatableBytes, so a fixture that hand-set the per-pool
	// figures and left the rollup at zero would test the controller
	// against a status no agent could ever publish -- and would let the
	// two filesystem-dedup rules diverge again without any test noticing.
	rolled := agent.Rollup(node.Status.Pools)
	rolled.NodeID = node.Status.NodeID
	rolled.ObservedAt = node.Status.ObservedAt
	rolled.Pools = node.Status.Pools
	rolled.Conditions = node.Status.Conditions
	node.Status = rolled
	return node
}

func testVolume(name string, requestedBytes int64, mutate ...func(*v1alpha1.LocalVolume)) *v1alpha1.LocalVolume {
	volume := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            "worker-01",
			PoolName:          "default",
			Path:              "/opt/local-volume/" + name,
			RequestedBytes:    requestedBytes,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
		},
	}
	for _, m := range mutate {
		m(volume)
	}
	return volume
}
