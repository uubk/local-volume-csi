//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const (
	// e2ePoolPath and e2ePoolName mirror test/e2e/values.yaml's pool.path
	// and pool.name -- the one LocalVolumePool this suite's install
	// actually creates, and the only thing a "nested pool" test can
	// nest inside.
	e2ePoolPath = "/var/lib/local-volume"
	e2ePoolName = "default"
)

// TestTheDriverRegistersAndEveryNodeReportsItsPools is the first
// behavioural proof of the node agent's own behaviour.
func TestTheDriverRegistersAndEveryNodeReportsItsPools(t *testing.T) {
	ctx := context.Background()

	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing nodes: %v", err)
	}
	if len(nodes.Items) == 0 {
		t.Fatalf("the cluster has no nodes")
	}

	for _, node := range nodes.Items {
		name := node.Name

		eventually(t, 3*time.Minute, fmt.Sprintf("CSINode/%s to carry %s", name, driverName),
			func(ctx context.Context) (bool, string, error) {
				csiNode, err := clientset.StorageV1().CSINodes().Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return false, fmt.Sprintf("getting CSINode: %v", err), nil
				}
				var seen []string
				for _, driver := range csiNode.Spec.Drivers {
					seen = append(seen, driver.Name)
					if driver.Name != driverName {
						continue
					}
					if driver.NodeID != name {
						return false, fmt.Sprintf("nodeID is %q, want %q", driver.NodeID, name), nil
					}
					return true, "", nil
				}
				return false, fmt.Sprintf("CSINode drivers = %v", seen), nil
			})

		eventually(t, 3*time.Minute, fmt.Sprintf("LocalVolumeNode/%s to report Ready", name),
			func(ctx context.Context) (bool, string, error) {
				var lvn v1alpha1.LocalVolumeNode
				if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &lvn); err != nil {
					return false, fmt.Sprintf("getting LocalVolumeNode: %v", err), nil
				}
				for _, condition := range lvn.Status.Conditions {
					if condition.Type != "Ready" {
						continue
					}
					if condition.Status == metav1.ConditionTrue {
						return true, "", nil
					}
					// This message is the whole value of the assertion:
					// The failure arrives here, naming a pool
					// path that plainly exists on the node.
					return false, fmt.Sprintf("Ready=%s reason=%s message=%q",
						condition.Status, condition.Reason, condition.Message), nil
				}
				return false, fmt.Sprintf("no Ready condition; pools=%d", len(lvn.Status.Pools)), nil
			})
	}

	eventually(t, 3*time.Minute, "the node DaemonSet to be fully ready",
		func(ctx context.Context) (bool, string, error) {
			ds, err := clientset.AppsV1().DaemonSets(driverNamespace).
				Get(ctx, "local-volume-csi-node", metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("getting the DaemonSet: %v", err), nil
			}
			ready := ds.Status.NumberReady
			want := ds.Status.DesiredNumberScheduled
			if want > 0 && ready == want {
				return true, "", nil
			}
			return false, fmt.Sprintf("%d/%d ready", ready, want), nil
		})
}

// TestValidatingWebhookConfigurationCABundleIsInjected is the first
// assertion, and the single most consequential one in this
// file: it proves a chain envtest cannot reach at all, because envtest
// nils out `.Service` and never dials a real webhook endpoint.
func TestValidatingWebhookConfigurationCABundleIsInjected(t *testing.T) {
	eventually(t, 2*time.Minute, "ValidatingWebhookConfiguration/local-volume-csi to carry a non-empty caBundle on every entry",
		func(ctx context.Context) (bool, string, error) {
			vwc, err := clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().
				Get(ctx, "local-volume-csi", metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("getting the ValidatingWebhookConfiguration: %v", err), nil
			}
			if len(vwc.Webhooks) == 0 {
				return false, "the ValidatingWebhookConfiguration has no webhook entries at all", nil
			}
			var empty []string
			for _, webhook := range vwc.Webhooks {
				if len(webhook.ClientConfig.CABundle) == 0 {
					empty = append(empty, webhook.Name)
				}
			}
			if len(empty) > 0 {
				return false, fmt.Sprintf("caBundle still empty on: %v (of %d entries)", empty, len(vwc.Webhooks)), nil
			}
			return true, "", nil
		})
}

// TestNestingLocalVolumePoolIsRefused exercises the pool webhook end to
// end against the live install, which is also what makes
// TestWebhookClientConfigNamesTheServiceThatActuallyExists in
// test/deploy worth having: a wrong clientConfig.service.name or
// .namespace would only ever surface as THIS create hanging or failing
// for the wrong reason (a timeout, not a clean admission Denied), since
// nothing else in this suite drives an admission-guarded write.
func TestNestingLocalVolumePoolIsRefused(t *testing.T) {
	ctx := context.Background()

	nested := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "lv-e2e-nested-pool"},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path: e2ePoolPath + "/nested",
			// NodeSelector left nil/empty deliberately -- see the
			// doc comment above.
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 900000, End: 999999},
		},
	}

	err := crClient.Create(ctx, nested)
	if err == nil {
		// The allow path executed against the LIVE pool the quota
		// scenario depends on. Clean up immediately: a regression here
		// must not also leave a phantom pool sitting on top of that
		// data for every test that runs after this one.
		if delErr := crClient.Delete(context.Background(), nested); delErr != nil {
			t.Logf("cleaning up wrongly-admitted pool %s: %v", nested.Name, delErr)
		}
		t.Fatalf("creating a LocalVolumePool nested inside pool %q at %q SUCCEEDED; "+
			"the nesting guard did not fire against a real apiserver", e2ePoolName, e2ePoolPath)
	}
	if !strings.Contains(err.Error(), "nests with pool") || !strings.Contains(err.Error(), e2ePoolName) {
		t.Fatalf("nested pool create was refused, but the error does not name pool %q as the "+
			"conflict (internal/controller/webhook/localvolumepool.go's refuseNesting message shape): %v",
			e2ePoolName, err)
	}
}
