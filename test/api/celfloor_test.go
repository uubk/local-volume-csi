// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Everything below pins the measurement -- "CEL cannot close the
// CREATE hole" -- AT THIS PROJECT'S DECLARED 1.27 FLOOR. The measurement was
// measured against the live local-volume-e2e VM, which runs Kubernetes
// 1.36.4. That is evidence about 1.36, not about 1.27: `make test-api`

const (
	celFloorGroup    = "celfloor.local-volume-csi.test"
	celFloorVersion  = "v1"
	celFloorKind     = "ScratchTransition"
	celFloorListKind = "ScratchTransitionList"
	celFloorPlural   = "scratchtransitions"
	celFloorSingular = "scratchtransition"
)

// nonTransitionCELCRD is a scratch CRD carrying exactly one validation: the
// non-transition rule form probed, `!(self.provenance ==
// 'Adopted' && self.quotaMode == 'Enforce')`. "Non-transition" means the
// rule never mentions oldSelf -- the only rule shape the apiserver evaluates
// on CREATE at all, since oldSelf is undefined there.
func nonTransitionCELCRD() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata": map[string]interface{}{
			"name": celFloorPlural + "." + celFloorGroup,
		},
		"spec": map[string]interface{}{
			"group": celFloorGroup,
			"scope": "Cluster",
			"names": map[string]interface{}{
				"plural":   celFloorPlural,
				"singular": celFloorSingular,
				"kind":     celFloorKind,
				"listKind": celFloorListKind,
			},
			"versions": []interface{}{
				map[string]interface{}{
					"name":    celFloorVersion,
					"served":  true,
					"storage": true,
					"schema": map[string]interface{}{
						"openAPIV3Schema": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"provenance": map[string]interface{}{"type": "string"},
								"quotaMode":  map[string]interface{}{"type": "string"},
							},
							"required": []interface{}{"provenance", "quotaMode"},
							"x-kubernetes-validations": []interface{}{
								map[string]interface{}{
									"rule": "!(self.provenance == 'Adopted' && self.quotaMode == 'Enforce')",
									"message": "a non-transition rule: this re-evaluates the WHOLE " +
										"object on every write, CREATE included, and so cannot tell " +
										"'created already Adopted+Enforce' apart from 'legitimately " +
										"transitioned into it'",
								},
							},
						},
					},
				},
			},
		},
	}}
}

// scratchTransition builds one instance of the scratch kind. provenance and
// quotaMode are always supplied explicitly -- the schema requires both, so
// there is never a fixture whose refusal (or admission) could be credited
// to a missing field instead of the rule under test.
func scratchTransition(name, provenance, quotaMode string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": celFloorGroup + "/" + celFloorVersion,
		"kind":       celFloorKind,
		"metadata":   map[string]interface{}{"name": name},
		"provenance": provenance,
		"quotaMode":  quotaMode,
	}}
}

// waitForCRDEstablished blocks until the scratch CRD's Established
// condition reads True and the client can map its kind. envtest runs no
// controller-manager, but CRD establishment is handled by the apiextensions
// machinery embedded in kube-apiserver itself, so this needs no extra
// component -- only a short poll, rather than pulling in a new wait-package
// dependency for one call site. Discovery is updated after Established, so a
// create straight after it can fail with "no matches for kind"; each failed
// RESTMapping reloads the group, so polling it waits that out.
func waitForCRDEstablished(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastConditions interface{}
	for time.Now().Before(deadline) {
		var got unstructured.Unstructured
		got.SetAPIVersion("apiextensions.k8s.io/v1")
		got.SetKind("CustomResourceDefinition")
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &got); err == nil {
			conditions, found, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
			lastConditions = conditions
			if found {
				for _, c := range conditions {
					cond, ok := c.(map[string]interface{})
					if ok && cond["type"] == "Established" && cond["status"] == "True" && kindMapped(&got) {
						return
					}
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("scratch CRD %q never became Established and mapped by the client; last observed: %+v",
		name, lastConditions)
}

// kindMapped reports whether the client's RESTMapper resolves the CRD's kind.
func kindMapped(crd *unstructured.Unstructured) bool {
	group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
	kind, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "kind")
	_, err := k8sClient.RESTMapper().RESTMapping(schema.GroupKind{Group: group, Kind: kind})
	return err == nil
}

// At the Kubernetes 1.27.1 floor a non-transition rule applies on both CREATE and UPDATE.
func TestNonTransitionCELRuleAt127AlsoRefusesTheLegitimateTransition(t *testing.T) {
	crd := nonTransitionCELCRD()
	if err := k8sClient.Create(ctx, crd); err != nil {
		t.Fatalf("creating the scratch CRD: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), crd) })
	waitForCRDEstablished(t, crd.GetName())

	t.Run("CREATE of Adopted+Enforce is refused", func(t *testing.T) {
		obj := scratchTransition("adopted-enforce", "Adopted", "Enforce")
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), obj) })
			t.Fatal("a non-transition CEL rule of the form !(self.provenance == 'Adopted' && " +
				"self.quotaMode == 'Enforce') did NOT refuse CREATE of Adopted+Enforce at 1.27.1")
		}
		t.Logf("measured at 1.27.1: CREATE of Adopted+Enforce refused: %v", err)
	})

	t.Run("CREATE of Adopted+Account, then UPDATE to Enforce is ALSO refused", func(t *testing.T) {
		const name = "adopted-account-then-enforce"
		obj := scratchTransition(name, "Adopted", "Account")
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatalf("CREATE of Adopted+Account -- a legitimate object under the same rule -- "+
				"was itself refused, which would invalidate this row entirely: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), obj) })

		var latest unstructured.Unstructured
		latest.SetAPIVersion(celFloorGroup + "/" + celFloorVersion)
		latest.SetKind(celFloorKind)
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
			t.Fatalf("re-fetching the scratch object: %v", err)
		}
		if err := unstructured.SetNestedField(latest.Object, "Enforce", "quotaMode"); err != nil {
			t.Fatalf("setting quotaMode on the fetched object: %v", err)
		}

		// THE MEASUREMENT. A non-transition rule re-checks the new object
		// on every write with no memory of oldSelf, so if it refused
		// CREATE above it has no way to distinguish this legitimate
		// transition from that CREATE -- UNLESS 1.27.1 evaluates this
		// rule shape differently than 1.36 did, which is exactly the gap
		// this test exists to close.
		err := k8sClient.Update(ctx, &latest)
		if err == nil {
			t.Fatal("non-transition CEL rule admitted Account->Enforce on Kubernetes 1.27.1; want the same refusal as on CREATE")
		}
		t.Logf("measured at 1.27.1: the SAME rule also refused the legitimate transition: %v", err)
	})
}

// ---------------------------------------------------------------------
// The other half of the argument -- that the CREATE hole
// CANNOT be closed by some cleverer CEL shape -- was, before this round,
// asserted only in prose (this file's own doc comments and
// ValidateCreate's doc comment). Nobody had measured it.

// scratchCRDWithRule is nonTransitionCELCRD generalised to an arbitrary
// kind and CEL rule, so the two probes below can each install their own
// scratch CRD without colliding with the first one or each other.
// provenance and quotaMode stay REQUIRED, for the same reason
// nonTransitionCELCRD's doc comment gives: no fixture here has to reason
// about what an absent field evaluates to in CEL.
func scratchCRDWithRule(kind, plural, singular, rule, message string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata": map[string]interface{}{
			"name": plural + "." + celFloorGroup,
		},
		"spec": map[string]interface{}{
			"group": celFloorGroup,
			"scope": "Cluster",
			"names": map[string]interface{}{
				"plural":   plural,
				"singular": singular,
				"kind":     kind,
				"listKind": kind + "List",
			},
			"versions": []interface{}{
				map[string]interface{}{
					"name":    celFloorVersion,
					"served":  true,
					"storage": true,
					"schema": map[string]interface{}{
						"openAPIV3Schema": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"provenance": map[string]interface{}{"type": "string"},
								"quotaMode":  map[string]interface{}{"type": "string"},
							},
							"required": []interface{}{"provenance", "quotaMode"},
							"x-kubernetes-validations": []interface{}{
								map[string]interface{}{
									"rule":    rule,
									"message": message,
								},
							},
						},
					},
				},
			},
		},
	}}
}

// scratchObjectOfKind is scratchTransition generalised to an arbitrary
// scratch kind under the same throwaway group/version.
func scratchObjectOfKind(kind, name, provenance, quotaMode string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": celFloorGroup + "/" + celFloorVersion,
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": name},
		"provenance": provenance,
		"quotaMode":  quotaMode,
	}}
}

const (
	alwaysFalseKind     = "ScratchAlwaysFalseTransition"
	alwaysFalsePlural   = "scratchalwaysfalsetransitions"
	alwaysFalseSingular = "scratchalwaysfalsetransition"
)

// A CEL rule mentioning oldSelf is a transition rule and is skipped on CREATE.
func TestOldSelfMentioningRuleIsSkippedOnCreate(t *testing.T) {
	crd := scratchCRDWithRule(alwaysFalseKind, alwaysFalsePlural, alwaysFalseSingular,
		"self.provenance == oldSelf.provenance && false",
		"unconditionally false once evaluated -- mentions oldSelf, so it must be SKIPPED, not "+
			"merely lenient, on CREATE")
	if err := k8sClient.Create(ctx, crd); err != nil {
		t.Fatalf("creating the scratch CRD: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), crd) })
	waitForCRDEstablished(t, crd.GetName())

	const name = "always-false-transition"

	t.Run("CREATE is admitted despite the rule being unconditionally false", func(t *testing.T) {
		obj := scratchObjectOfKind(alwaysFalseKind, name, "Adopted", "Enforce")
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatalf("CREATE was refused by a rule that mentions oldSelf: %v -- transition rules "+
				"must be SKIPPED on CREATE, not merely evaluated leniently", err)
		}
		t.Log("measured at 1.27.1: CREATE admitted despite an always-false transition rule")
	})

	t.Run("the SAME rule refuses an UPDATE, proving it does fire once oldSelf exists", func(t *testing.T) {
		var latest unstructured.Unstructured
		latest.SetAPIVersion(celFloorGroup + "/" + celFloorVersion)
		latest.SetKind(alwaysFalseKind)
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
			t.Fatalf("re-fetching the scratch object: %v", err)
		}
		// Change a field the rule does not even inspect, to show it
		// refuses ANY update once oldSelf is defined -- ruling out "the
		// rule never runs at all" as an alternative explanation for the
		// CREATE above being admitted.
		if err := unstructured.SetNestedField(latest.Object, "Account", "quotaMode"); err != nil {
			t.Fatalf("setting quotaMode: %v", err)
		}
		err := k8sClient.Update(ctx, &latest)
		if err == nil {
			t.Fatal("an update was admitted by a rule that unconditionally evaluates to false -- " +
				"either the rule never ran, or false stopped meaning refused")
		}
		t.Logf("measured at 1.27.1: UPDATE refused by the same rule: %v", err)
	})
}

const (
	hybridKind     = "ScratchHybridTransition"
	hybridPlural   = "scratchhybridtransitions"
	hybridSingular = "scratchhybridtransition"
)

// TestHybridRuleFailsBothHalves pins the natural next attempt once both
// halves above are known: combine a non-transition clause (to try to
// catch CREATE) with a transition clause (to try to still admit the
// legitimate move), joined by ||, so the rule mentions oldSelf and gets
// a chance to see it on UPDATE while still constraining the new object
// on CREATE. Measured: this does not work, and fails
// BOTH ways at once.
func TestHybridRuleFailsBothHalves(t *testing.T) {
	crd := scratchCRDWithRule(hybridKind, hybridPlural, hybridSingular,
		"!(self.provenance == 'Adopted' && self.quotaMode == 'Enforce') || oldSelf.quotaMode == 'Enforce'",
		"hybrid non-transition/transition rule -- measured to fail both halves at 1.27.1")
	if err := k8sClient.Create(ctx, crd); err != nil {
		t.Fatalf("creating the scratch CRD: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), crd) })
	waitForCRDEstablished(t, crd.GetName())

	t.Run("CREATE of Adopted+Enforce is WRONGLY admitted", func(t *testing.T) {
		const name = "hybrid-create-adopted-enforce"
		obj := scratchObjectOfKind(hybridKind, name, "Adopted", "Enforce")
		err := k8sClient.Create(ctx, obj)
		if err != nil {
			t.Fatalf("the hybrid rule refused CREATE of Adopted+Enforce (%v) -- if this ever "+
				"starts happening, the premise this test pins has changed and needs re-reading, "+
				"not just re-running", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), obj) })
		t.Log("measured at 1.27.1: the hybrid rule does NOT catch this CREATE -- oldSelf anywhere " +
			"in the expression skips the whole rule, syntactically, regardless of reachability")
	})

	t.Run("the legitimate Account->Enforce UPDATE is WRONGLY refused", func(t *testing.T) {
		const name = "hybrid-legitimate-transition"
		obj := scratchObjectOfKind(hybridKind, name, "Adopted", "Account")
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatalf("CREATE of Adopted+Account -- a legitimate object -- was refused: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), obj) })

		var latest unstructured.Unstructured
		latest.SetAPIVersion(celFloorGroup + "/" + celFloorVersion)
		latest.SetKind(hybridKind)
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
			t.Fatalf("re-fetching: %v", err)
		}
		if err := unstructured.SetNestedField(latest.Object, "Enforce", "quotaMode"); err != nil {
			t.Fatalf("setting quotaMode: %v", err)
		}
		err := k8sClient.Update(ctx, &latest)
		if err == nil {
			t.Fatal("the hybrid rule admitted the legitimate transition -- if this ever starts " +
				"happening, the premise this test pins has changed and needs re-reading, not just " +
				"re-running")
		}
		t.Log("measured at 1.27.1: the hybrid rule ALSO wrongly refuses the legitimate transition")
	})
}
