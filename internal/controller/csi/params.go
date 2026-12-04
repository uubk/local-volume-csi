// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// StorageClass parameter names.
const (
	// ParamPool names the pool this StorageClass provisions from. The
	// mapping is 1:1 and explicit, which is what keeps CreateVolume free
	// of any placement policy of its own and makes each
	// CSIStorageCapacity object correspond to exactly one
	// (StorageClass, node) pair.
	ParamPool = "pool"

	// ParamOvercommitPercent is the admin-controlled overcommit factor,
	// the primary mechanism.
	ParamOvercommitPercent = "overcommitPercent"

	// ParamInodeLimitPerGiB overrides the pool's inode ratio, clamped by
	// the pool's maxInodeLimitPerGiB. There is deliberately no PVC
	// annotation counterpart: a self-granted unlimited inode budget is
	// precisely the escape hatch mandatory inode limits close, so a
	// tenant needing a different ratio uses a different StorageClass.
	ParamInodeLimitPerGiB = "inodeLimitPerGiB"
)

// AnnotationOvercommitPercent is the tenant-facing overcommit override.
const AnnotationOvercommitPercent = "localvolume.k8s.maxf.dev/overcommit-percent"

// coParameterPrefix marks keys the Container Orchestrator owns.
const coParameterPrefix = "csi.storage.k8s.io/"

// CO-supplied keys this driver reads.
const (
	coParamPVCName      = coParameterPrefix + "pvc/name"
	coParamPVCNamespace = coParameterPrefix + "pvc/namespace"
)

// Params is everything CreateVolume resolves out of the StorageClass
// before it reads a single object.
type Params struct {
	PoolName string

	// OvercommitPercent is zero when the StorageClass did not set one,
	// which is distinct from an explicit 100. That distinction is only
	// about what this FIELD holds, not about when resolveOvercommit
	// consults the rest: the PVC annotation, when present,
	// REPLACES this value outright -- clamped by the pool's
	// maxOvercommitPercent -- whether or not the StorageClass set one
	// explicitly.
	OvercommitPercent int32

	// InodeLimitPerGiB is zero when unset, which is the same sentinel
	// LocalVolumePool and LocalVolume use: "derive it".
	InodeLimitPerGiB int64

	// Claim is populated only when the CO supplied BOTH the PVC name and
	// namespace. A half-populated claim would be rejected by the CRD,
	// turning a missing --extra-create-metadata flag into a failed
	// provision rather than the honest null the descriptor is designed to
	// carry.
	Claim *v1alpha1.ClaimRef
}

// parseParams reads the StorageClass parameters.
func parseParams(params map[string]string) (*Params, error) {
	out := &Params{}

	var claimName, claimNamespace string
	for key, value := range params {
		switch {
		case key == ParamPool:
			out.PoolName = value

		case key == ParamOvercommitPercent:
			percent, err := strconv.ParseInt(value, 10, 32)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument,
					"StorageClass parameter %s=%q is not an integer: %v",
					ParamOvercommitPercent, value, err)
			}
			// Below 100 books MORE against the pool than the volume can
			// ever consume (reservation = requested * 100 / percent), and
			// the CRD rejects it anyway — where it would surface as an
			// opaque admission failure rather than a named parameter.
			if percent < 100 {
				return nil, status.Errorf(codes.InvalidArgument,
					"StorageClass parameter %s=%d is below 100; 100 means no overcommit "+
						"and lower values would reserve more than the volume can hold",
					ParamOvercommitPercent, percent)
			}
			out.OvercommitPercent = int32(percent)

		case key == ParamInodeLimitPerGiB:
			ratio, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument,
					"StorageClass parameter %s=%q is not an integer: %v",
					ParamInodeLimitPerGiB, value, err)
			}
			if ratio < 0 {
				return nil, status.Errorf(codes.InvalidArgument,
					"StorageClass parameter %s=%d is negative; 0 means derive from the pool",
					ParamInodeLimitPerGiB, ratio)
			}
			out.InodeLimitPerGiB = ratio

		case key == coParamPVCName:
			claimName = value
		case key == coParamPVCNamespace:
			claimNamespace = value

		case strings.HasPrefix(key, coParameterPrefix):
			// The CO owns this namespace and extends it between
			// releases. Ignoring the rest is the only forward-compatible
			// choice.

		default:
			return nil, status.Errorf(codes.InvalidArgument,
				"unknown StorageClass parameter %q; this driver accepts %s, %s and %s. "+
					"Unknown parameters are refused rather than ignored, because a "+
					"setting that silently does nothing is worse than one that fails",
				key, ParamPool, ParamOvercommitPercent, ParamInodeLimitPerGiB)
		}
	}

	if out.PoolName == "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"StorageClass parameter %s is required; the StorageClass-to-pool mapping is "+
				"1:1 and explicit, and a pool is never chosen at provisioning time",
			ParamPool)
	}

	if claimName != "" && claimNamespace != "" {
		out.Claim = &v1alpha1.ClaimRef{Namespace: claimNamespace, Name: claimName}
	}
	return out, nil
}
