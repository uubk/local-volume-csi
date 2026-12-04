// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

func testPool(name string, selector map[string]string, identityKey string) v1alpha1.LocalVolumePool {
	return v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            "/opt/" + name,
			NodeSelector:    selector,
			NodeIdentityKey: identityKey,
		},
	}
}

func TestIdentityKeyForAgreeingPools(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{
		testPool("a", nil, "example.com/stable-id"),
		testPool("b", nil, "example.com/stable-id"),
	}

	got, err := IdentityKeyFor(all)
	if err != nil {
		t.Fatalf("IdentityKeyFor: %v", err)
	}
	if got != "example.com/stable-id" {
		t.Errorf("key = %q, want %q", got, "example.com/stable-id")
	}
}

// Two pools on one node may name different keys — the identity argument shows
// a pool cannot disagree with itself, not that two pools agree. Without
// this check the agent's identity depends on iteration order.
func TestIdentityKeyForConflictingPoolsFails(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{
		testPool("a", nil, "kubernetes.io/hostname"),
		testPool("b", nil, "example.com/stable-id"),
	}

	_, err := IdentityKeyFor(all)
	if err == nil {
		t.Fatal("IdentityKeyFor accepted conflicting keys, want failure")
	}
	if got := ReasonForError(err); got != ReasonConflictingNodeIdentityKey {
		t.Errorf("reason = %q, want %q", got, ReasonConflictingNodeIdentityKey)
	}
	for _, name := range []string{"a", "b"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name pool %q", err.Error(), name)
		}
	}
}

// An unset key means the CRD default. Defaulting is normally the
// apiserver's job, but a pool object can reach this code from a cache
// populated before a CRD update, and an empty key would resolve every
// node to NodeIdentityUnresolved.
func TestIdentityKeyForEmptyKeyUsesDefault(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{testPool("a", nil, "")}

	got, err := IdentityKeyFor(all)
	if err != nil {
		t.Fatalf("IdentityKeyFor: %v", err)
	}
	if got != pools.DefaultNodeIdentityKey {
		t.Errorf("key = %q, want %q", got, pools.DefaultNodeIdentityKey)
	}
}

// No pools is not an error: a node outside every selector is correctly
// configured and simply has nothing to serve.
func TestIdentityKeyForNoPoolsUsesDefault(t *testing.T) {
	got, err := IdentityKeyFor(nil)
	if err != nil {
		t.Fatalf("IdentityKeyFor(nil): %v", err)
	}
	if got != pools.DefaultNodeIdentityKey {
		t.Errorf("key = %q, want %q", got, pools.DefaultNodeIdentityKey)
	}
}

// Error messages must be deterministic regardless of input order, or the
// condition message churns between equivalent errors.
func TestIdentityKeyForConflictingMessageIsDeterministic(t *testing.T) {
	ordered := []v1alpha1.LocalVolumePool{
		testPool("a", nil, "kubernetes.io/hostname"),
		testPool("b", nil, "example.com/stable-id"),
	}
	reversed := []v1alpha1.LocalVolumePool{
		testPool("b", nil, "example.com/stable-id"),
		testPool("a", nil, "kubernetes.io/hostname"),
	}

	_, err1 := IdentityKeyFor(ordered)
	_, err2 := IdentityKeyFor(reversed)

	if err1 == nil || err2 == nil {
		t.Fatal("IdentityKeyFor should have failed on both inputs")
	}

	msg1 := err1.Error()
	msg2 := err2.Error()
	if msg1 != msg2 {
		t.Errorf("error messages differ based on input order:\n  ordered: %q\n  reversed: %q", msg1, msg2)
	}
}
