// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
)

// mainTestScheme is run/runAdoptable/runStatus's own scheme, built the
// same way run() builds it -- clientgoscheme plus v1alpha1 -- so a fake
// client built against it exercises the exact same object registrations
// the real binary relies on.
func mainTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("adding client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding v1alpha1 scheme: %v", err)
	}
	return scheme
}

// forbiddenList returns an interceptor.Funcs List that reports
// apierrors.IsForbidden for exactly the ObjectList kinds named, and
// falls through to the real fake client for everything else --
// mirroring internal/controller/metrics's own TestCollectorListErrorIsReportedNotPanicked
// pattern for forcing a List failure a normal fixture cannot reach.
func forbiddenList(forbidPVCs, forbidClasses, forbidPVs bool) interceptor.Funcs {
	return interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			switch list.(type) {
			case *corev1.PersistentVolumeClaimList:
				if forbidPVCs {
					return apierrors.NewForbidden(
						corev1.Resource("persistentvolumeclaims"), "", errors.New("RBAC denies list"))
				}
			case *storagev1.StorageClassList:
				if forbidClasses {
					return apierrors.NewForbidden(
						storagev1.Resource("storageclasses"), "", errors.New("RBAC denies list"))
				}
			case *corev1.PersistentVolumeList:
				if forbidPVs {
					return apierrors.NewForbidden(
						corev1.Resource("persistentvolumes"), "", errors.New("RBAC denies list"))
				}
			}
			return cl.List(ctx, list, opts...)
		},
	}
}

// Without permission to list PVCs or StorageClasses, status still reports
// LocalVolume usage. GROWTOACTUAL is Unknown, not blank or a checked verdict.
func TestRunStatusDegradesGracefullyWhenPVCsAndStorageClassesAreForbidden(t *testing.T) {
	lv := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-exceeds-request"},
		Spec: v1alpha1.LocalVolumeSpec{
			Provenance:     v1alpha1.ProvenanceAdopted,
			QuotaMode:      v1alpha1.QuotaModeAccount,
			RequestedBytes: 1 << 30,
			Claim:          &v1alpha1.ClaimRef{Namespace: "tenant", Name: "data"},
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:      v1alpha1.VolumePhaseReady,
			ProjectID:  17,
			InodeLimit: 1000,
			UsedBytes:  50 << 30, // over the 1Gi request
			InodesUsed: 5,
		},
	}

	c := fake.NewClientBuilder().WithScheme(mainTestScheme(t)).WithObjects(lv).
		WithInterceptorFuncs(forbiddenList(true, true, false)).Build()

	var buf bytes.Buffer
	if err := runStatus(context.Background(), c, &buf); err != nil {
		t.Fatalf("runStatus returned an error when only the GrowToActual prediction's inputs "+
			"(PersistentVolumeClaims, StorageClasses) were forbidden: %v -- every other column "+
			"needs neither Kind", err)
	}

	out := buf.String()
	for _, want := range []string{
		"pvc-exceeds-request", "Account", "Ready",
		"53687091200", // usedBytes, verbatim
		"UsageExceedsRequest",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("LocalVolume-derived output missing %q when PVCs/StorageClasses were "+
				"forbidden; want every other column populated regardless. Got:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "Unknown") {
		t.Fatalf("GROWTOACTUAL does not read as a distinct Unknown token when its inputs were "+
			"forbidden; got:\n%s", out)
	}
}

// TestRunStatusFailsOnANonForbiddenListError pins the OTHER half of the
// fix: only apierrors.IsForbidden degrades. A genuine transport failure
// on the same List is not an RBAC scoping choice this tool can route
// around, and must still fail the command the way it always did --
// silently swallowing it would leave an operator staring at a table that
// looks complete but was built against a cluster the tool could not
// actually reach.
func TestRunStatusFailsOnANonForbiddenListError(t *testing.T) {
	lv := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-a"},
		Spec:       v1alpha1.LocalVolumeSpec{Provenance: v1alpha1.ProvenanceAdopted},
	}
	boom := errors.New("boom: apiserver unreachable")

	c := fake.NewClientBuilder().WithScheme(mainTestScheme(t)).WithObjects(lv).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
					return boom
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()

	var buf bytes.Buffer
	err := runStatus(context.Background(), c, &buf)
	if err == nil {
		t.Fatal("runStatus swallowed a non-Forbidden PersistentVolumeClaims List error " +
			"instead of failing the command")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("runStatus's error %q does not carry the underlying failure", err)
	}
}

// An empty selector must list both labelled and unlabelled PVs.
func TestRunAdoptableSelectorDefaultIsANoOp(t *testing.T) {
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	newPV := func(name string, labels map[string]string) *corev1.PersistentVolume {
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec: corev1.PersistentVolumeSpec{
				NodeAffinity: hostnameAffinity("some-node"),
			},
		}
		pv.Spec.HostPath = &corev1.HostPathVolumeSource{
			Path: "/var/lib/local-volume/pvc-x_default_x", Type: &dirOrCreate,
		}
		return pv
	}

	unlabelled := newPV("pvc-selector-unlabelled", nil)
	labelled := newPV("pvc-selector-labelled", map[string]string{"team": "storage"})

	c := fake.NewClientBuilder().WithScheme(mainTestScheme(t)).
		WithObjects(unlabelled, labelled).Build()

	var buf bytes.Buffer
	if err := runAdoptable(context.Background(), c, &buf, "", ""); err != nil {
		t.Fatalf("runAdoptable: %v", err)
	}

	out := buf.String()
	for _, want := range []string{"pvc-selector-unlabelled", "pvc-selector-labelled"} {
		if !strings.Contains(out, want) {
			t.Fatalf("empty --selector: rendered table missing %q:\n%s", want, out)
		}
	}
}

// The report is the operator's preview of what the controller will say, so what makes
// a PV unadoptable counts whether or not the operator asked to see it: a second PV
// outside the selection, or a LocalVolume, which is no row at all.
func TestRunAdoptableReportsACollisionWithAnObjectOutsideTheSelection(t *testing.T) {
	node, pool, status := &oneNode()[0], &onePool()[0], readyStatus()[testNode]
	selected := requestedPV("pvc-selected", legacyPath)
	selected.Labels = map[string]string{"team": "storage"}
	overPV := requestedPV("pvc-unselected", legacyPath)
	overVolume := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-volume"},
		Spec:       v1alpha1.LocalVolumeSpec{NodeID: testNode, PoolName: testPoolName, Path: legacyPath + "/nested"},
	}

	for _, other := range []client.Object{overPV, overVolume} {
		t.Run(other.GetName(), func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(mainTestScheme(t)).
				WithObjects(node, pool, status, selected.DeepCopy(), other).Build()

			var buf bytes.Buffer
			if err := runAdoptable(context.Background(), c, &buf, "team=storage", ""); err != nil {
				t.Fatalf("runAdoptable: %v", err)
			}

			table, _, _ := strings.Cut(buf.String(), "\n\n")
			rows := strings.Split(table, "\n")[1:]
			if len(rows) != 1 || !strings.HasPrefix(rows[0], selected.Name) {
				t.Fatalf("rows = %q, want exactly the selected PersistentVolume's", rows)
			}
			for _, want := range []string{string(adoption.RefusalPathCollision), other.GetName()} {
				if !strings.Contains(rows[0], want) {
					t.Errorf("row does not contain %q: %s", want, rows[0])
				}
			}
		})
	}
}

// TestVersionFlagPrintsTheStampedVersion pins --version's contract: it must
// print the stamped version variable, and that variable must default to
// something that reads as a development build rather than an empty string
// that could pass for a real release.
func TestVersionFlagPrintsTheStampedVersion(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"--version"}, &out); err != nil {
		t.Fatalf("run --version: %v", err)
	}
	got := strings.TrimSpace(out.String())
	if !strings.Contains(got, version) {
		t.Errorf("--version printed %q, which does not contain the stamped version %q", got, version)
	}
	// An unstamped development build must say so rather than printing an
	// empty string that looks like a release.
	if version == "" {
		t.Error("the version variable defaults to empty; it must default to something that reads as a development build")
	}
}

// LocalVolumeNode and LocalVolume are required; a forbidden PV list leaves
// RECLAIM unknown rather than failing the consumers command.
func TestRunConsumersDegradesWhenPVsAreForbidden(t *testing.T) {
	lvn := v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-07"},
		Status: v1alpha1.LocalVolumeNodeStatus{
			NodeID: "w07",
			Pools:  []v1alpha1.PoolStatus{{Name: "default"}},
		},
	}
	lv := v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-a"},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: "w07", PoolName: "default", Provenance: v1alpha1.ProvenanceNative,
			Claim: &v1alpha1.ClaimRef{Namespace: "ns", Name: "c-a"},
		},
		Status: v1alpha1.LocalVolumeStatus{Phase: v1alpha1.VolumePhaseReady, UsedBytes: 100},
	}

	c := fake.NewClientBuilder().WithScheme(mainTestScheme(t)).WithObjects(&lvn, &lv).
		WithInterceptorFuncs(forbiddenList(false, false, true)).Build()

	var buf bytes.Buffer
	if err := runConsumers(context.Background(), c, &buf, "", ""); err != nil {
		t.Fatalf("runConsumers returned an error when only PersistentVolumes were forbidden: %v -- "+
			"LocalVolumeNode and LocalVolume are required and neither was forbidden here", err)
	}

	out := buf.String()
	if !strings.Contains(out, "Unknown (PersistentVolumes not readable)") {
		t.Fatalf("RECLAIM does not read as the distinct Unknown token when PersistentVolumes were "+
			"forbidden; got:\n%s", out)
	}
}
