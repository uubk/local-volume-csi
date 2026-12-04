// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testNode(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			UID:    types.UID("uid-" + name),
			Labels: labels,
		},
	}
}

func newFakeReader(objs ...runtime.Object) client.Reader {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
}

func TestResolveIdentityReadsTheLabelValue(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})

	got, err := ResolveIdentity(node, "kubernetes.io/hostname")
	if err != nil {
		t.Fatalf("ResolveIdentity: %v", err)
	}
	if got.NodeID != "worker-07" {
		t.Errorf("NodeID = %q, want %q", got.NodeID, "worker-07")
	}
	if got.NodeName != "worker-07" {
		t.Errorf("NodeName = %q, want %q", got.NodeName, "worker-07")
	}
}

// The identity is the label VALUE, not the object name. With a custom key
// the two differ, and everything downstream follows the identity — so a
// resolver that quietly returned the name would look correct under the
// default key and break exactly where the feature matters.
func TestResolveIdentityUsesValueNotObjectName(t *testing.T) {
	node := testNode("ip-10-0-1-7.ec2.internal", map[string]string{
		"example.com/stable-id": "rack3-slot9",
	})

	got, err := ResolveIdentity(node, "example.com/stable-id")
	if err != nil {
		t.Fatalf("ResolveIdentity: %v", err)
	}
	if got.NodeID != "rack3-slot9" {
		t.Errorf("NodeID = %q, want the label value %q", got.NodeID, "rack3-slot9")
	}
}

func TestResolveIdentityMissingLabelIsUnresolved(t *testing.T) {
	node := testNode("worker-07", map[string]string{"other": "value"})

	_, err := ResolveIdentity(node, "example.com/stable-id")
	if err == nil {
		t.Fatal("ResolveIdentity succeeded with the key absent, want failure")
	}
	if got := ReasonForError(err); got != ReasonNodeIdentityUnresolved {
		t.Errorf("reason = %q, want %q", got, ReasonNodeIdentityUnresolved)
	}
}

// An empty label value is as unusable as an absent one.
func TestResolveIdentityEmptyLabelValueIsUnresolved(t *testing.T) {
	node := testNode("worker-07", map[string]string{"example.com/stable-id": ""})

	_, err := ResolveIdentity(node, "example.com/stable-id")
	if err == nil {
		t.Fatal("ResolveIdentity succeeded with an empty label value, want failure")
	}
	if got := ReasonForError(err); got != ReasonNodeIdentityUnresolved {
		t.Errorf("reason = %q, want %q", got, ReasonNodeIdentityUnresolved)
	}
}

// Two nodes sharing an identity is a split brain: both agents would claim
// the same volumes against different disks.
func TestScanForDuplicateIdentityDetectsDuplicate(t *testing.T) {
	mine := testNode("worker-07", map[string]string{"example.com/stable-id": "rack3-slot9"})
	theirs := testNode("worker-12", map[string]string{"example.com/stable-id": "rack3-slot9"})
	reader := newFakeReader(mine, theirs)

	identity, err := ResolveIdentity(mine, "example.com/stable-id")
	if err != nil {
		t.Fatalf("ResolveIdentity: %v", err)
	}

	err = ScanForDuplicateIdentity(context.Background(), reader, identity)
	if err == nil {
		t.Fatal("ScanForDuplicateIdentity succeeded with a duplicate identity, want failure")
	}
	if got := ReasonForError(err); got != ReasonDuplicateNodeIdentity {
		t.Errorf("reason = %q, want %q", got, ReasonDuplicateNodeIdentity)
	}
	// The peer must be named — an operator cannot act on "there is a
	// duplicate somewhere".
	if !strings.Contains(err.Error(), "worker-12") {
		t.Errorf("error %q does not name the conflicting node", err.Error())
	}
}

// Finding only ourselves is the normal case and must not trip the check.
func TestScanForDuplicateIdentityIgnoresSelf(t *testing.T) {
	mine := testNode("worker-07", map[string]string{"example.com/stable-id": "rack3-slot9"})
	reader := newFakeReader(mine)

	identity, err := ResolveIdentity(mine, "example.com/stable-id")
	if err != nil {
		t.Fatalf("ResolveIdentity: %v", err)
	}

	if err := ScanForDuplicateIdentity(context.Background(), reader, identity); err != nil {
		t.Fatalf("ScanForDuplicateIdentity flagged the node as its own duplicate: %v", err)
	}
}

// A node carrying the same KEY with a DIFFERENT value is not a duplicate.
// A label-selector scan that matched on the key alone would flag every
// node in the cluster.
func TestScanForDuplicateIdentityDifferentValueIsNotDuplicate(t *testing.T) {
	mine := testNode("worker-07", map[string]string{"example.com/stable-id": "rack3-slot9"})
	other := testNode("worker-12", map[string]string{"example.com/stable-id": "rack4-slot1"})
	reader := newFakeReader(mine, other)

	identity, err := ResolveIdentity(mine, "example.com/stable-id")
	if err != nil {
		t.Fatalf("ResolveIdentity: %v", err)
	}

	if err := ScanForDuplicateIdentity(context.Background(), reader, identity); err != nil {
		t.Fatalf("ScanForDuplicateIdentity flagged a different value as a duplicate: %v", err)
	}
}
