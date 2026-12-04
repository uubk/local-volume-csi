// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"context"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/swap"
)

// pendingDesc is a COUNT aggregated by state, deliberately not one series per
// LocalVolume. Cardinality is the smaller half of the argument; the larger is that
// a duplicate series makes Gather() fail, which takes the WHOLE /metrics endpoint
// down along with every other collector sharing this registry.
var pendingDesc = prometheus.NewDesc(
	"localvolume_swap_pending",
	"LocalVolumes with a Tier 3 swap requested but not yet completed, counted by "+
		"state: a refusal reason from evaluate.go's Refusal vocabulary, InFlight for a step "+
		"that is progressing or expected to clear on its own in the ordinary course, or "+
		"Wedged for a step nothing in this reconciler, or any other controller this design "+
		"depends on, is expected to move within a bounded time.",
	[]string{"state"}, nil,
)

// Collector is the swap burn-down collector.
type Collector struct {
	Reader client.Reader
	// APIReader is used ONLY for the per-namespace Pod List Collect
	// issues once per claim namespace with a swap actually requested --
	// see this type's own doc for why that List must stay uncached.
	APIReader client.Reader
}

var _ prometheus.Collector = (*Collector)(nil)

// Describe sends the one series descriptor unconditionally, which is
// what makes this a CHECKED collector under the registry's consistency
// check -- Collect can never emit a metric against a Desc that was not
// declared here.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) { ch <- pendingDesc }

// classify turns one volume's policy.Evaluate verdict into the gauge's state label, or
// reports that the volume should not be counted at all.
func classify(
	volume *v1alpha1.LocalVolume, pv *corev1.PersistentVolume, claim *corev1.PersistentVolumeClaim, verdict policy.Verdict,
	poolNames, storageClassNames map[string]bool,
) (state string, ok bool) {
	switch verdict.Step {
	case policy.StepIgnore:
		// policy.StepIgnore's own doc: "this volume is not
		// mid-swap and nothing asked for one. Silent by design." A gauge
		// counting these would report every untouched Adopted volume in
		// the cluster as pending.
		return "", false

	case policy.StepRefuse:
		return string(verdict.Refusal), true

	case policy.StepWait:
		// Not Wedged for every policy.StepWait cause uniformly: that reads Wedged on EVERY
		// successful swap, because one of policy.StepWait's causes is the ordinary aftermath
		// of a healthy sequence, and a label that fires on every success trains an
		// operator to ignore it.
		if _, _, bad := policy.PreconditionFailure(volume); bad {
			return "Wedged", true
		}
		// A terminating claim (policy.Evaluate's DeletionTimestamp branch)
		// can genuinely wedge: the Evicted-pods trap names kubelet
		// leaving the pvc-protection finalizer on a claim indefinitely
		// when the pod that used it was Evicted rather than deleted
		// normally. Wedged.
		if claim != nil && !claim.DeletionTimestamp.IsZero() {
			return "Wedged", true
		}
		// A claim naming this PV and not Bound, while the PV's claimRef carries a
		// non-empty UID that is NOT this claim's, is the FailedBinding shape measured
		// live: the binder treats the PV as bound to a claim that no longer exists
		// and will never bind this one. A claimRef UID equal to the claim's is the
		// binder's own mid-bind state and stays InFlight.
		if pv != nil && claim != nil &&
			claim.Spec.VolumeName == pv.Name &&
			claim.Status.Phase != corev1.ClaimBound &&
			pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.UID != "" &&
			pv.Spec.ClaimRef.UID != claim.UID {
			return "Wedged", true
		}
		// The only remaining path to policy.StepWait is what every row 4 -> row 5 transition
		// passes through while the binder catches up: every successful swap's
		// ordinary aftermath. InFlight.
		return "InFlight", true

	case policy.StepCapture:
		// capture() reaches this exact step and immediately refuses when claim ==
		// nil, a check policy.Evaluate's row-0 branch never makes. Replicated here because
		// nothing upstream screens the state out and policy.Verdict does not carry it.
		if claim == nil {
			return string(policy.RefusalSwapNoClaim), true
		}
		// capture()'s own second decision site, added for the same reason as the pool
		// check below: policy.Evaluate's signature carries no StorageClass list, so this
		// refusal is invisible to a gauge that only calls policy.Evaluate. An empty class
		// name mirrors capture()'s fallback — there is no name to be wrong.
		className := ""
		if claim.Spec.StorageClassName != nil {
			className = *claim.Spec.StorageClassName
		}
		if className != "" && !storageClassNames[className] {
			return string(policy.RefusalNoStorageClass), true
		}
		return "InFlight", true

	case policy.StepCreateReplacement:
		// createReplacement's own pool Get, the second decision site that would
		// otherwise be invisible here. This is the probe's worst case: reached only
		// once both the tenant's PV and PVC are gone and spec.swap is the only record
		// of how to rebuild them.
		if !poolNames[volume.Spec.PoolName] {
			return string(policy.RefusalPoolMissing), true
		}
		return "InFlight", true

	case policy.StepDeleteVolume:
		// deleteVolume preconditions its Delete on the captured FormerPVUID rather
		// than the live PV's UID. A live PV's UID is never empty, so an empty
		// FormerPVUID can never satisfy that precondition: every pass's Delete fails
		// as a Conflict and policy.Evaluate returns the same step again with nothing
		// changed. A gauge forwarding Step names alone would read that as progress.
		if volume.Spec.Swap != nil && volume.Spec.Swap.FormerPVUID == "" {
			return "Wedged", true
		}
		return "InFlight", true

	case policy.StepDeleteClaim, policy.StepRecreateClaim, policy.StepComplete:
		// Each has an executor in reconciler.go's Reconcile switch that
		// either completes this pass or is safely retried next pass
		// (deleteClaim swallows IsNotFound for exactly that
		// re-entrancy); none of the three can wedge the way policy.StepWait,
		// policy.StepCreateReplacement's missing pool, policy.StepCapture's missing
		// class, or policy.StepDeleteVolume's empty FormerPVUID can.
		return "InFlight", true

	default:
		// Matches reconciler.go's own Reconcile switch, which fails
		// loudly on a Step it does not recognize rather than dropping a
		// mid-swap volume on the floor. This gauge has no per-volume
		// error channel, so it counts an unrecognized future Step as
		// InFlight rather than silently excluding it from every series.
		return "InFlight", true
	}
}

// Collect Lists every cluster-wide object policy.Evaluate and classify need up front,
// evaluates every LocalVolume with a swap requested or in flight, and derives the
// aggregated counts. A List error is reported through prometheus.NewInvalidMetric
// rather than swallowed: an absent metric family is indistinguishable from "nothing
// is pending", so a List failure must not read as clean.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx := context.Background()

	var volumes v1alpha1.LocalVolumeList
	if err := c.Reader.List(ctx, &volumes); err != nil {
		ch <- prometheus.NewInvalidMetric(pendingDesc, fmt.Errorf("listing LocalVolumes: %w", err))
		return
	}
	var pvs corev1.PersistentVolumeList
	if err := c.Reader.List(ctx, &pvs); err != nil {
		ch <- prometheus.NewInvalidMetric(pendingDesc, fmt.Errorf("listing PersistentVolumes: %w", err))
		return
	}
	var claims corev1.PersistentVolumeClaimList
	if err := c.Reader.List(ctx, &claims); err != nil {
		ch <- prometheus.NewInvalidMetric(pendingDesc, fmt.Errorf("listing PersistentVolumeClaims: %w", err))
		return
	}
	var pools v1alpha1.LocalVolumePoolList
	if err := c.Reader.List(ctx, &pools); err != nil {
		ch <- prometheus.NewInvalidMetric(pendingDesc, fmt.Errorf("listing LocalVolumePools: %w", err))
		return
	}
	var classes storagev1.StorageClassList
	if err := c.Reader.List(ctx, &classes); err != nil {
		ch <- prometheus.NewInvalidMetric(pendingDesc, fmt.Errorf("listing StorageClasses: %w", err))
		return
	}

	pvByName := make(map[string]*corev1.PersistentVolume, len(pvs.Items))
	for i := range pvs.Items {
		pvByName[pvs.Items[i].Name] = &pvs.Items[i]
	}
	claimByKey := make(map[string]*corev1.PersistentVolumeClaim, len(claims.Items))
	for i := range claims.Items {
		claim := &claims.Items[i]
		claimByKey[claim.Namespace+"/"+claim.Name] = claim
	}
	poolNames := make(map[string]bool, len(pools.Items))
	for i := range pools.Items {
		poolNames[pools.Items[i].Name] = true
	}
	storageClassNames := make(map[string]bool, len(classes.Items))
	for i := range classes.Items {
		storageClassNames[classes.Items[i].Name] = true
	}

	counts := map[string]int{}
	// Populated lazily, at most once per distinct claim namespace this
	// pass actually needs -- see this file's Collector doc for why that
	// bound (rather than one cluster-wide List) is the point.
	podsByNamespace := map[string][]corev1.Pod{}

	for i := range volumes.Items {
		volume := &volumes.Items[i]

		var pv *corev1.PersistentVolume
		if found, ok := pvByName[volume.Name]; ok {
			pv = found
		}

		// Use the captured claim when present, just as the reconciler does.
		var claim *corev1.PersistentVolumeClaim
		namespace, name, hasClaim := policy.ClaimName(volume)
		if hasClaim {
			claim = claimByKey[namespace+"/"+name]
		}

		// Mirrors Reconcile's own gate on its Pod List exactly, so this does not run on
		// every pass of every swap-eligible volume nobody has asked to swap. policy.Evaluate's
		// podsUsing check is unreachable outside the same condition, so nil here never
		// hides a pod that would have changed the verdict.
		var pods []corev1.Pod
		if claim != nil && (volume.Spec.Swap != nil || policy.Triggered(pv)) {
			cached, ok := podsByNamespace[namespace]
			if !ok {
				var podList corev1.PodList
				if err := c.APIReader.List(ctx, &podList, client.InNamespace(namespace)); err != nil {
					ch <- prometheus.NewInvalidMetric(
						pendingDesc, fmt.Errorf("listing Pods in %s: %w", namespace, err))
					return
				}
				cached = podList.Items
				podsByNamespace[namespace] = cached
			}
			pods = cached
		}

		verdict := policy.Evaluate(volume, pv, claim, pods)
		state, ok := classify(volume, pv, claim, verdict, poolNames, storageClassNames)
		if !ok {
			continue
		}
		counts[state]++
	}

	for state, n := range counts {
		ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(n), state)
	}
}
