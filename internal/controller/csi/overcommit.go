// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// defaultOvercommitPercent is no overcommit.
const defaultOvercommitPercent int32 = 100

// resolveOvercommit determines the factor this volume books against the
// pool.
func (c *Controller) resolveOvercommit(
	ctx context.Context, params *Params, pool *v1alpha1.LocalVolumePool,
) (int32, error) {
	fromClass := params.OvercommitPercent
	if fromClass <= 0 {
		fromClass = defaultOvercommitPercent
	}

	// Without --extra-create-metadata we do not know which PVC this is,
	// and guessing would mean reading an unrelated tenant's annotation.
	if params.Claim == nil {
		return fromClass, nil
	}

	var pvc corev1.PersistentVolumeClaim
	key := client.ObjectKey{Namespace: params.Claim.Namespace, Name: params.Claim.Name}
	if err := c.Client.Get(ctx, key, &pvc); err != nil {
		if apierrors.IsNotFound(err) {
			// external-provisioner retries CreateVolume, and a PVC can
			// legitimately vanish mid-flight. Failing the whole provision
			// over an optional annotation would turn a deleted PVC into a
			// stuck volume.
			return fromClass, nil
		}
		return 0, status.Errorf(codes.Internal, "reading PVC %s: %v", key, err)
	}

	raw, ok := pvc.Annotations[AnnotationOvercommitPercent]
	if !ok {
		return fromClass, nil
	}

	requested, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, status.Errorf(codes.InvalidArgument,
			"PVC %s annotation %s=%q is not an integer: %v",
			key, AnnotationOvercommitPercent, raw, err)
	}
	if requested < int64(defaultOvercommitPercent) {
		return 0, status.Errorf(codes.InvalidArgument,
			"PVC %s annotation %s=%d is below 100; 100 means no overcommit and lower "+
				"values would reserve more than the volume can hold",
			key, AnnotationOvercommitPercent, requested)
	}

	// An unset ceiling clamps to 100, not to infinity. The CRD defaults
	// maxOvercommitPercent to 100, but an object written before that
	// default -- or by a test -- carries 0, and reading 0 as "no ceiling"
	// inverts the safe default in exactly the place it matters.
	ceiling := pool.Spec.MaxOvercommitPercent
	if ceiling <= 0 {
		ceiling = defaultOvercommitPercent
	}
	if requested > int64(ceiling) {
		return ceiling, nil
	}
	return int32(requested), nil
}
