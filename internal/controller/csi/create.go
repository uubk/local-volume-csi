// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"path/filepath"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"
)

// volumePath derives a volume's directory under its pool root.
func volumePath(pool *v1alpha1.LocalVolumePool, volumeID string) string {
	return filepath.Join(pool.Spec.Path, volumeID)
}

// rejectVolumeContentSource refuses a non-nil
// CreateVolumeRequest.volume_content_source instead of silently
// ignoring it.
func rejectVolumeContentSource(source *csispec.VolumeContentSource) error {
	if source == nil {
		return nil
	}

	var described string
	switch typed := source.GetType().(type) {
	case *csispec.VolumeContentSource_Snapshot:
		described = "a snapshot source (snapshot_id " + typed.Snapshot.GetSnapshotId() + ")"
	case *csispec.VolumeContentSource_Volume:
		described = "a volume clone source (volume_id " + typed.Volume.GetVolumeId() + ")"
	default:
		described = "an unrecognised content source"
	}

	return status.Errorf(codes.InvalidArgument,
		"volume_content_source names %s, and this driver populates no volume from any source: "+
			"it advertises neither CREATE_DELETE_SNAPSHOT nor CLONE_VOLUME. "+
			"Serving the request would hand back an EMPTY volume presented as a restored one. "+
			"Remove the dataSource from the PersistentVolumeClaim.", described)
}

// CreateVolume provisions one volume.
func (c *Controller) CreateVolume(
	ctx context.Context, req *csispec.CreateVolumeRequest,
) (*csispec.CreateVolumeResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := localcsi.ValidateVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, err
	}
	if err := rejectVolumeContentSource(req.GetVolumeContentSource()); err != nil {
		return nil, err
	}

	size, err := requestedSize(req.GetCapacityRange(), c.defaultVolumeSize())
	if err != nil {
		return nil, err
	}

	params, err := parseParams(req.GetParameters())
	if err != nil {
		return nil, err
	}

	// Idempotency is on the CR name. external-provisioner
	// retries, and a retry that arrived after the object was created but
	// before the agent finished must fall straight through to the wait
	// rather than re-deciding placement -- re-deciding could land on a
	// different node while the first one is already stamping a directory.
	existing := &v1alpha1.LocalVolume{}
	switch err := c.Client.Get(ctx, client.ObjectKey{Name: req.GetName()}, existing); {
	case err == nil:
		if err := sameRequest(existing, size, params.PoolName); err != nil {
			return nil, err
		}
		key, err := c.identityKeyForVolume(ctx, existing)
		if err != nil {
			return nil, err
		}
		return c.awaitAndRespond(ctx, existing, key)
	case !apierrors.IsNotFound(err):
		return nil, status.Errorf(codes.Internal, "reading volume %q: %v", req.GetName(), err)
	}

	// Placement needs the reservation, and the reservation needs the
	// pool's clamp, which lives on the pool placement resolves. So the
	// overcommit factor is resolved in two passes: once optimistically
	// from the StorageClass to size the placement search, and once
	// properly against the resolved pool.
	placement, err := c.resolvePlacement(ctx, params.PoolName,
		req.GetAccessibilityRequirements(),
		v1alpha1.ReservationFor(size, params.OvercommitPercent))
	if err != nil {
		return nil, err
	}

	overcommit, err := c.resolveOvercommit(ctx, params, placement.Pool)
	if err != nil {
		return nil, err
	}

	volume := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: req.GetName()},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:   placement.NodeID,
			PoolName: placement.Pool.Name,
			Path:     volumePath(placement.Pool, req.GetName()),

			RequestedBytes:    size,
			OvercommitPercent: overcommit,
			InodeLimitPerGiB:  params.InodeLimitPerGiB,

			// Native volumes start empty, so there is no enforcement risk
			// and no reason to wait -- which is why the default follows
			// provenance rather than a single cluster-wide switch.
			Provenance: v1alpha1.ProvenanceNative,
			QuotaMode:  quotaModeFor(placement.Pool),

			Claim: params.Claim,
		},
		// No finalizer. The node agent adds
		// localvolume.k8s.maxf.dev/node-cleanup on its first reconcile,
		// and two writers of one finalizer is two owners of the deletion
		// protocol.
	}

	release, err := c.reserve(ctx, admission{
		node: placement.Node, poolName: placement.Pool.Name,
		reservationBytes: v1alpha1.ReservationFor(size, overcommit),
		creating:         volume.Name,
		shortfallCode:    codes.ResourceExhausted,
	})
	if err != nil {
		return nil, err
	}
	err = c.Client.Create(ctx, volume)
	release()
	if err != nil {
		switch {
		case apierrors.IsAlreadyExists(err):
			// Two CreateVolume calls raced, or the cache has not seen an
			// earlier attempt's volume yet. Either way this one re-reads it,
			// uncached, and joins the wait, which is what idempotency on the
			// CR name means in practice.
			if err := c.APIReader.Get(ctx, client.ObjectKey{Name: req.GetName()}, existing); err != nil {
				return nil, status.Errorf(codes.Internal, "re-reading volume %q after a create race: %v",
					req.GetName(), err)
			}
			if err := sameRequest(existing, size, params.PoolName); err != nil {
				return nil, err
			}
			key, err := c.identityKeyForVolume(ctx, existing)
			if err != nil {
				return nil, err
			}
			return c.awaitAndRespond(ctx, existing, key)

		case apierrors.IsInvalid(err):
			// The name or a field failed apiserver validation. Reported
			// rather than pre-checked, so that the apiserver stays the
			// single authority on what a valid object is.
			return nil, status.Errorf(codes.InvalidArgument,
				"volume %q was rejected by the API server: %v", req.GetName(), err)

		default:
			return nil, status.Errorf(codes.Internal, "creating volume %q: %v", req.GetName(), err)
		}
	}

	log.FromContext(ctx).V(1).Info("created volume",
		"volume", volume.Name, "node", placement.NodeID, "pool", placement.Pool.Name,
		"requestedBytes", size, "overcommitPercent", overcommit)

	// The fresh-create path already resolved the identity key as part of
	// resolvePlacement -- threading it through here means awaitAndRespond
	// never needs to re-read the pool to get an answer it already has.
	return c.awaitAndRespond(ctx, volume, placement.IdentityKey)
}

// awaitAndRespond waits for the node agent and builds the response
// once the node agent has provisioned it.
func (c *Controller) awaitAndRespond(
	ctx context.Context, volume *v1alpha1.LocalVolume, identityKey string,
) (*csispec.CreateVolumeResponse, error) {
	ready, err := c.waitForReady(ctx, volume.Name)
	if err != nil {
		return nil, err
	}

	placement := &Placement{NodeID: ready.Spec.NodeID, IdentityKey: identityKey}

	return &csispec.CreateVolumeResponse{Volume: &csispec.Volume{
		VolumeId:      ready.Name,
		CapacityBytes: ready.Spec.RequestedBytes,

		// external-provisioner writes this into
		// PV.spec.nodeAffinity and the scheduler's VolumeBinding plugin
		// filters on it at every attempt. This is the hard guarantee that
		// the pod lands on the node holding its data.
		AccessibleTopology: []*csispec.Topology{placement.Topology()},

		// Deliberately empty. VolumeContext lands in
		// PV.spec.csi.volumeAttributes, which an operator can edit, and
		// comes back on NodePublishVolume -- so publishing the path here
		// would recreate the exact hazard the design was corrected to
		// describe. The LocalVolume CR is the source of truth.
	}}, nil
}

// waitForReady blocks until the owning node's agent has provisioned the
// volume.
func (c *Controller) waitForReady(ctx context.Context, name string) (*v1alpha1.LocalVolume, error) {
	// The deadline is the caller's, and
	// external-provisioner always sets one. provisionTimeout is the
	// backstop for callers that do not, so it must never override a
	// deadline the caller did set.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.provisionTimeout())
		defer cancel()
	}

	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()

	for {
		var volume v1alpha1.LocalVolume
		err := c.Client.Get(ctx, client.ObjectKey{Name: name}, &volume)
		if apierrors.IsNotFound(err) {
			// The cache may not have seen a volume created moments ago. Only
			// the API server can say that it is gone.
			err = c.APIReader.Get(ctx, client.ObjectKey{Name: name}, &volume)
		}
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, status.Errorf(codes.Internal, "reading volume %q: %v", name, err)
			}
			// Deleted underneath us -- an admin, or a DeleteVolume that
			// raced this call. Reporting Aborted asks the CO to retry the
			// whole operation, which is the honest answer: we no longer
			// know what happened to it.
			return nil, status.Errorf(codes.Aborted, "volume %q disappeared while provisioning", name)
		}

		switch volume.Status.Phase {
		case v1alpha1.VolumePhaseReady:
			return &volume, nil

		case v1alpha1.VolumePhaseFailed:
			// Terminal: the two routes into Failed are cases
			// where continuing would overwrite another allocator's quota
			// or present empty storage to a workload expecting its data.
			// Waiting out the deadline would turn a clear, actionable
			// fault into an opaque timeout.
			reason, message := "Failed", "see the volume's Ready condition"
			if ready := meta.FindStatusCondition(volume.Status.Conditions, conditionReady); ready != nil {
				reason, message = ready.Reason, ready.Message
			}
			return nil, status.Errorf(codes.FailedPrecondition,
				"volume %q failed provisioning (%s): %s", name, reason, message)
		}

		select {
		case <-ctx.Done():
			// external-provisioner retries and finds the CR
			// already progressing, so the object is deliberately left in
			// place. Removing it would restart provisioning from scratch
			// and could orphan a directory the agent had begun.
			return nil, status.Errorf(codes.DeadlineExceeded,
				"volume %q did not become Ready in time; it is still provisioning and "+
					"a retry will resume it (phase %q)", name, volume.Status.Phase)
		case <-ticker.C:
		}
	}
}

// requestedSize resolves the capacity range.
func requestedSize(capacityRange *csispec.CapacityRange, fallback int64) (int64, error) {
	required := capacityRange.GetRequiredBytes()
	limit := capacityRange.GetLimitBytes()

	if required <= 0 {
		// The CSI spec leaves the size to the plugin when no range is
		// given. Unreachable through Kubernetes, where
		// external-provisioner always sets it from the PVC.
		required = fallback
	}
	if limit > 0 && required > limit {
		// OutOfRange, not InvalidArgument: CSI reserves it for a capacity
		// the plugin cannot satisfy, and a CO distinguishes the two.
		return 0, status.Errorf(codes.OutOfRange,
			"required_bytes %d exceeds limit_bytes %d", required, limit)
	}
	return required, nil
}

// quotaModeFor is the mode a natively provisioned volume starts in.
func quotaModeFor(pool *v1alpha1.LocalVolumePool) v1alpha1.QuotaMode {
	if pool.Spec.DefaultQuotaMode != "" {
		return pool.Spec.DefaultQuotaMode
	}
	return v1alpha1.QuotaModeEnforce
}

// sameRequest reports whether an existing volume matches this request.
func sameRequest(existing *v1alpha1.LocalVolume, size int64, poolName string) error {
	var mismatch string
	switch {
	case existing.Spec.RequestedBytes != size:
		mismatch = "size"
	case existing.Spec.PoolName != poolName:
		mismatch = "pool"
	default:
		return nil
	}
	return status.Errorf(codes.AlreadyExists,
		"volume %q already exists with a different %s (have %d bytes in pool %q, "+
			"asked for %d bytes in pool %q)",
		existing.Name, mismatch, existing.Spec.RequestedBytes, existing.Spec.PoolName, size, poolName)
}
