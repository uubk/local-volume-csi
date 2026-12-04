// SPDX-License-Identifier: Apache-2.0

// Package adoption is the controller half of adoption: it watches
// PersistentVolumes for the adopt annotation, asks internal/policy/adoption
// whether one is adoptable, and turns an adoptable PV into a LocalVolume
// CR. It owns the controller-runtime wiring -- the watch, the predicate,
// the resync -- and never itself decides adoptability.
package adoption

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/adoption"
)

// DefaultResyncPeriod is how often a recoverable refusal is retried when
// ResyncPeriod is left at its zero value. The controller keeps its own default
// to avoid linking node filesystem and quota code.
const DefaultResyncPeriod = 60 * time.Second

// Reconciler turns an adopt-annotated PersistentVolume into a LocalVolume
// CR. It never creates a
// finalizer of its own: the node agent adds node-cleanup on its first
// reconcile of the resulting CR, and two writers of one finalizer is two
// owners of the deletion protocol.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder

	// ResyncPeriod governs the retry timer for recoverable refusals. Zero
	// falls back to DefaultResyncPeriod -- the same convention
	// VolumeReconciler.ResyncPeriod uses, so a caller (main.go included)
	// that never sets this still gets a working retry rather than
	// controller-runtime's ten-hour default resync.
	ResyncPeriod time.Duration
}

func (r *Reconciler) resyncPeriod() time.Duration {
	if r.ResyncPeriod > 0 {
		return r.ResyncPeriod
	}
	return DefaultResyncPeriod
}

// recoverable reports whether a refusal can clear without anyone touching this
// PersistentVolume again: a pool is created, a node agent publishes Ready, or the
// other object naming the directory is deleted. Only this PV's own events reach the
// watch, and this manager sets no SyncPeriod, so without a timer recovery would wait
// on controller-runtime's default TEN-HOUR resync.
func recoverable(refusal policy.Refusal) bool {
	switch refusal {
	case policy.RefusalNoPoolsOnNode, policy.RefusalPoolNotServing, policy.RefusalPathCollision:
		return true
	default:
		return false
	}
}

// claimFrom snapshots the PV's claimRef, or nil when it is absent or
// partial. ClaimRef carries MinLength=1 on both Namespace and Name, so a
// partial claim is not representable and must not be faked.
func claimFrom(pv *corev1.PersistentVolume) *v1alpha1.ClaimRef {
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.Namespace == "" || ref.Name == "" {
		return nil
	}
	return &v1alpha1.ClaimRef{Namespace: ref.Namespace, Name: ref.Name, UID: string(ref.UID)}
}

// Reconcile resolves the PV's node and pool, then creates the CR.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	// Read uncached (APIReader, not Client): an adoption decision against
	// a stale informer would create a CR for a PV that has since changed
	// -- for instance one this reconciler itself already annotated on a
	// previous pass that the cache has not yet caught up with.
	var pv corev1.PersistentVolume
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &pv); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading PersistentVolume %s: %w", req.Name, err)
	}

	if !policy.Requested(&pv) || policy.AlreadyAdopted(&pv) {
		return reconcile.Result{}, nil
	}

	// A PV on its way out is never adopted. Nothing about the annotation
	// stops firing once someone deletes the object -- pv-protection can
	// hold a PV in Terminating for a long time -- and adopting one
	// produces a LocalVolume whose PersistentVolume then disappears out
	// from under it.
	if !pv.DeletionTimestamp.IsZero() {
		log.FromContext(ctx).Info(
			"refusing to adopt a PersistentVolume that is being deleted",
			"pv", pv.Name, "deletionTimestamp", pv.DeletionTimestamp)
		return reconcile.Result{}, nil
	}

	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing Nodes: %w", err)
	}
	var poolList v1alpha1.LocalVolumePoolList
	if err := r.Client.List(ctx, &poolList); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumePools: %w", err)
	}
	var nodeStatusList v1alpha1.LocalVolumeNodeList
	if err := r.Client.List(ctx, &nodeStatusList); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumeNodes: %w", err)
	}
	statusByNode := make(map[string]*v1alpha1.LocalVolumeNode, len(nodeStatusList.Items))
	for i := range nodeStatusList.Items {
		statusByNode[nodeStatusList.Items[i].Name] = &nodeStatusList.Items[i]
	}

	// evaluate reads the objects whose paths this PV's is compared with through
	// reader, so the one decision can be taken on cached and on live data.
	evaluate := func(reader client.Reader) (policy.Verdict, error) {
		var allPVs corev1.PersistentVolumeList
		if err := reader.List(ctx, &allPVs); err != nil {
			return policy.Verdict{}, fmt.Errorf("listing PersistentVolumes: %w", err)
		}
		var allVolumes v1alpha1.LocalVolumeList
		if err := reader.List(ctx, &allVolumes); err != nil {
			return policy.Verdict{}, fmt.Errorf("listing LocalVolumes: %w", err)
		}
		return policy.Evaluate(
			&pv, nodes.Items, poolList.Items, statusByNode, allPVs.Items, allVolumes.Items), nil
	}

	// Decided again on live data once the cache says yes: a PV or LocalVolume that
	// claimed the same directory moments ago is exactly what an informer has not
	// delivered yet. A refusal needs no second opinion; it is retried.
	verdict, err := evaluate(r.Client)
	if err == nil && verdict.Adoptable {
		verdict, err = evaluate(r.APIReader)
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	if !verdict.Adoptable {
		// An event, not a condition: a PersistentVolume has no condition
		// array of ours to write, and an event is what an operator sees
		// in `kubectl describe pv`. Refusals are also the ONLY signal
		// here -- there is no object of ours yet to carry a status.
		r.Recorder.Event(&pv, corev1.EventTypeWarning, string(verdict.Refusal), verdict.Message)

		if recoverable(verdict.Refusal) {
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		}
		return reconcile.Result{}, nil
	}

	volume := &v1alpha1.LocalVolume{
		// The delete guard finds the PV by NAME and reads
		// NotFound as "allow", so a CR named anything else silently turns
		// the destroy-this-data guard into a no-op for exactly the
		// volumes carrying migrated production data -- and it fails in
		// the ALLOW direction, with nothing logged and every test green.
		ObjectMeta: metav1.ObjectMeta{Name: pv.Name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:   verdict.NodeID,
			PoolName: verdict.Pool.Name,

			// Copied verbatim. Upstream's directory is
			// <pv>_<ns>_<pvc> by default and configurable besides, so
			// reconstructing it from the pool root and the CR name would
			// point at a directory that does not exist -- which the node
			// agent would then CREATE, stamp empty, and report as 0 bytes
			// used while the real data sits unaccounted beside it.
			Path: verdict.Path,

			RequestedBytes: pv.Spec.Capacity.Storage().Value(),

			// The overcommit annotation is a provisioning-time
			// placement input and adoption places nothing -- the data is
			// already on the disk.
			OvercommitPercent: 100,

			Provenance: v1alpha1.ProvenanceAdopted,

			// Deliberately not quotaModeFor(pool): the default follows provenance rather
			// than a cluster-wide switch, so a staged rollout cannot force legacy volumes
			// into enforcement.
			QuotaMode: v1alpha1.QuotaModeAccount,

			InodeLimitPerGiB: 0,
			Claim:            claimFrom(&pv),
		},
	}

	if err := r.Client.Create(ctx, volume); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return reconcile.Result{}, fmt.Errorf("creating LocalVolume %s: %w", pv.Name, err)
		}

		// Something already carries this name. Which of two writers put it
		// there changes what AlreadyExists means, so re-read (uncached, for
		// the same reason the PV above is) rather than assume it is the
		// recoverable case the comment below describes.
		var existing v1alpha1.LocalVolume
		if getErr := r.APIReader.Get(ctx, client.ObjectKey{Name: pv.Name}, &existing); getErr != nil {
			return reconcile.Result{}, fmt.Errorf("reading existing LocalVolume %s: %w", pv.Name, getErr)
		}

		// internal/controller/legacygc's marked cleanup record (spec.legacyCleanup)
		// occupies this name. That is the OPPOSITE of a previous adoption
		// pass having created the CR: legacy GC is in the middle of
		// deleting the directory this PV points at, via the same
		// node-cleanup release path adoption itself relies on.
		if existing.Spec.LegacyCleanup {
			r.Recorder.Event(&pv, corev1.EventTypeWarning, "LegacyGCCollecting",
				fmt.Sprintf(
					"legacy GC is currently collecting PersistentVolume %s (a marked cleanup "+
						"LocalVolume already exists under this name); refusing to adopt it. "+
						"If this volume should have been adopted instead, patch "+
						"persistentVolumeReclaimPolicy: Retain onto it BEFORE annotating it "+
						"%s=true next time -- the migration runbook's ordering exists to "+
						"prevent this race",
					pv.Name, policy.AnnotationAdopt))
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		}

		// Otherwise unmarked: a previous adoption pass created this exact
		// CR and failed before annotating, which is exactly the state the
		// ordering below exists to make recoverable. Fall through.
	}

	// Annotated only AFTER the CR exists. The reverse order has a window
	// in which a crash leaves the PV marked adopted with no CR behind it:
	// the reconciler then skips it forever, adoption silently never
	// happens, and the operator's burn-down list shows a volume as done
	// that was never touched.
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[policy.AnnotationAdoptedAt] = time.Now().UTC().Format(time.RFC3339)
	if err := r.Client.Update(ctx, &pv); err != nil {
		return reconcile.Result{}, fmt.Errorf("annotating PersistentVolume %s as adopted: %w", pv.Name, err)
	}

	return reconcile.Result{}, nil
}

// SetupWithManager registers the reconciler, predicated on the adopt
// annotation so a PV that never asked for adoption never triggers a
// reconcile -- the same memory argument cmd/controller's managerOptions
// already makes for excluding PersistentVolumeClaims from the cache.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("adoption").
		For(&corev1.PersistentVolume{}, builder.WithPredicates(predicate.NewPredicateFuncs(
			func(obj client.Object) bool {
				pv, ok := obj.(*corev1.PersistentVolume)
				return ok && policy.Requested(pv)
			},
		))).
		Complete(r)
}
