// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Identity is who this agent is, as far as the rest of the system is
// concerned.
type Identity struct {
	// NodeName is the Kubernetes object name. It names the
	// LocalVolumeNode and anchors its ownerReference.
	NodeName string
	NodeUID  types.UID

	// NodeID is the resolved value of Key. Under the default key it
	// equals NodeName; under a custom one it need not, and everything
	// downstream — PV nodeAffinity, LocalVolume.spec.nodeID, which CRs
	// this agent claims — follows NodeID rather than NodeName.
	NodeID string
	Key    string
}

// ResolveIdentity reads this node's identity off its own labels. It is
// pure label reading — no API call — so it is cheap enough to run on every
// reconcile and picks up a relabelled node immediately.
func ResolveIdentity(node *corev1.Node, identityKey string) (*Identity, error) {
	value := node.Labels[identityKey]
	if value == "" {
		return nil, &IdentityError{
			Reason: ReasonNodeIdentityUnresolved,
			Message: fmt.Sprintf(
				"node %q has no value for nodeIdentityKey %q; set the label, "+
					"or point the pool at a key this node carries. The node name is "+
					"deliberately not used as a fallback: a custom key exists because "+
					"node names are not stable here",
				node.Name, identityKey),
		}
	}

	return &Identity{
		NodeName: node.Name,
		NodeUID:  node.UID,
		NodeID:   value,
		Key:      identityKey,
	}, nil
}

// ScanForDuplicateIdentity reports a split brain: another Node carrying
// this identity's value. Both agents would claim the same volumes against
// different disks, so neither serves.
func ScanForDuplicateIdentity(ctx context.Context, api client.Reader, identity *Identity) error {
	var peers corev1.NodeList
	if err := api.List(ctx, &peers, client.MatchingLabels{identity.Key: identity.NodeID}); err != nil {
		return fmt.Errorf("listing nodes with %s=%s: %w", identity.Key, identity.NodeID, err)
	}

	var duplicates []string
	for _, peer := range peers.Items {
		if peer.Name != identity.NodeName {
			duplicates = append(duplicates, peer.Name)
		}
	}
	if len(duplicates) == 0 {
		return nil
	}
	sort.Strings(duplicates)

	return &IdentityError{
		Reason: ReasonDuplicateNodeIdentity,
		Message: fmt.Sprintf(
			"node identity %s=%s is also claimed by %v; both agents would claim "+
				"the same volumes against different disks, so neither serves",
			identity.Key, identity.NodeID, duplicates),
	}
}
