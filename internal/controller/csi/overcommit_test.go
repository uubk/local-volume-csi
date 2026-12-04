// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func testPVC(namespace, name string, annotations map[string]string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   namespace,
			Name:        name,
			Annotations: annotations,
		},
	}
}

func TestResolveOvercommit(t *testing.T) {
	ctx := context.Background()
	claim := &v1alpha1.ClaimRef{Namespace: "prod", Name: "data-postgres-0"}

	cases := []struct {
		name       string
		params     *Params
		maxPercent int32
		pvc        *corev1.PersistentVolumeClaim
		want       int32
		wantErr    bool
		catches    string
	}{
		{
			name:       "nothing set anywhere is 100",
			params:     &Params{PoolName: "default"},
			maxPercent: 100,
			want:       100,
			catches:    "an implementation returning 0, which reservationFor would then have to defend against; the default belongs here",
		},
		{
			name:       "the StorageClass value is used as-is",
			params:     &Params{PoolName: "default", OvercommitPercent: 400},
			maxPercent: 100,
			want:       400,
			catches:    "an implementation that clamps the StorageClass value by maxOvercommitPercent. Both are admin-owned, so clamping one by the other silently overrides an explicit choice. Note max is 100 here and the answer is still 400",
		},
		{
			name:       "the PVC annotation overrides the StorageClass value",
			params:     &Params{PoolName: "default", OvercommitPercent: 400, Claim: claim},
			maxPercent: 800,
			pvc:        testPVC("prod", "data-postgres-0", map[string]string{AnnotationOvercommitPercent: "200"}),
			want:       200,
			catches:    "an implementation where the StorageClass wins; 400, 800 and 200 are all different, so no two of them coincide",
		},
		{
			name:       "the annotation is clamped by maxOvercommitPercent",
			params:     &Params{PoolName: "default", Claim: claim},
			maxPercent: 100,
			pvc:        testPVC("prod", "data-postgres-0", map[string]string{AnnotationOvercommitPercent: "10000"}),
			want:       100,
			catches:    "an unclamped annotation, which is a cross-tenant denial of service: the tenant books almost nothing against the pool while holding a large hard limit, exhausts the real disk, and makes OTHER tenants' volumes fail writes",
		},
		{
			name:       "a pool with no maxOvercommitPercent clamps to 100",
			params:     &Params{PoolName: "default", Claim: claim},
			maxPercent: 0,
			pvc:        testPVC("prod", "data-postgres-0", map[string]string{AnnotationOvercommitPercent: "10000"}),
			want:       100,
			catches:    "an implementation that treats an unset max as unlimited. The CRD defaults it to 100, but an object written before that default, or by a test, has 0 -- and reading 0 as 'no ceiling' inverts the safe default exactly where it matters",
		},
		{
			name:       "an unparseable annotation is rejected",
			params:     &Params{PoolName: "default", Claim: claim},
			maxPercent: 800,
			pvc:        testPVC("prod", "data-postgres-0", map[string]string{AnnotationOvercommitPercent: "loads"}),
			wantErr:    true,
			catches:    "an implementation that swallows the parse error and falls back to 100; a tenant who mistypes their annotation should be told, not silently ignored",
		},
		{
			name:       "an annotation below 100 is rejected",
			params:     &Params{PoolName: "default", Claim: claim},
			maxPercent: 800,
			pvc:        testPVC("prod", "data-postgres-0", map[string]string{AnnotationOvercommitPercent: "50"}),
			wantErr:    true,
			catches:    "an implementation that accepts any integer; the CRD's Minimum=100 would reject the object later, as an opaque admission failure rather than a named annotation",
		},
		{
			name:       "a PVC that no longer exists falls back to the StorageClass value",
			params:     &Params{PoolName: "default", OvercommitPercent: 400, Claim: claim},
			maxPercent: 800,
			pvc:        nil,
			want:       400,
			catches:    "an implementation that errors when the PVC is gone. CreateVolume is retried by external-provisioner and the PVC can legitimately vanish mid-flight; failing the whole provision over an optional annotation would turn a deleted PVC into a stuck volume",
		},
		{
			name:       "no claim at all skips the PVC lookup",
			params:     &Params{PoolName: "default", OvercommitPercent: 400},
			maxPercent: 800,
			pvc:        testPVC("prod", "data-postgres-0", map[string]string{AnnotationOvercommitPercent: "200"}),
			want:       400,
			catches:    "an implementation that guesses the PVC's identity rather than using the CO-supplied claim. The annotated PVC exists here and must NOT be consulted, because without --extra-create-metadata we do not know which PVC this is",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
				p.Spec.MaxOvercommitPercent = tc.maxPercent
			})

			objects := []client.Object{pool}
			if tc.pvc != nil {
				objects = append(objects, tc.pvc)
			}
			c := newTestController(t, objects...)

			got, err := c.resolveOvercommit(ctx, tc.params, pool)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveOvercommit = %d, want an error\ncatches: %s", got, tc.catches)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveOvercommit: %v\ncatches: %s", err, tc.catches)
			}
			if got != tc.want {
				t.Fatalf("resolveOvercommit = %d, want %d\ncatches: %s", got, tc.want, tc.catches)
			}
		})
	}
}

// The asymmetry, asserted as arithmetic rather than as prose. A
// tenant clamped DOWN books more, never less, so the clamp only ever
// needs to stop them going up.
func TestClampingDownwardsBooksMoreNotLess(t *testing.T) {
	const requested = 8 << 30

	unclamped := v1alpha1.ReservationFor(requested, 400)
	clamped := v1alpha1.ReservationFor(requested, 100)

	if !(clamped > unclamped) {
		t.Fatalf("clamping 400%% down to 100%% changed the reservation from %d to %d; "+
			"it must INCREASE, which is why a tenant clamped downwards cannot harm the pool "+
			"", unclamped, clamped)
	}
}
