// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func webhookConfig(name string, caBundles ...[]byte) *admissionv1.ValidatingWebhookConfiguration {
	cfg := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
	for i, ca := range caBundles {
		cfg.Webhooks = append(cfg.Webhooks, admissionv1.ValidatingWebhook{
			Name:         "hook-" + string(rune('a'+i)) + ".localvolume.k8s.maxf.dev",
			ClientConfig: admissionv1.WebhookClientConfig{CABundle: ca},
		})
	}
	return cfg
}

func reconcileOnce(t *testing.T, r *CABundleReconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

// The chart renders no caBundle at all, so the steady state
// on a fresh install is an empty field on every webhook entry.
func TestCABundleIsPatchedOntoEveryWebhookEntry(t *testing.T) {
	cfg := webhookConfig("local-volume-csi", nil, nil, nil)
	c := newFakeClient(t, cfg)

	r := &CABundleReconciler{Client: c, ConfigName: "local-volume-csi", CA: []byte("THE-CA")}
	reconcileOnce(t, r, "local-volume-csi")

	var got admissionv1.ValidatingWebhookConfiguration
	if err := c.Get(context.Background(), client.ObjectKey{Name: "local-volume-csi"}, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Webhooks) != 3 {
		t.Fatalf("expected 3 webhook entries, got %d", len(got.Webhooks))
	}
	// EVERY entry, not just the first. A loop that patches index 0 and
	// returns would pass a single-entry fixture and ship broken.
	for i, w := range got.Webhooks {
		if !bytes.Equal(w.ClientConfig.CABundle, []byte("THE-CA")) {
			t.Errorf("webhook[%d] %q has caBundle %q, want THE-CA", i, w.Name, w.ClientConfig.CABundle)
		}
	}
}

// The failure mode: a helm upgrade that blanks the field must
// self-heal, which is why this is a watch and not a startup one-shot.
func TestCABundleIsRestoredAfterItIsBlanked(t *testing.T) {
	cfg := webhookConfig("local-volume-csi", []byte("STALE"))
	c := newFakeClient(t, cfg)

	r := &CABundleReconciler{Client: c, ConfigName: "local-volume-csi", CA: []byte("THE-CA")}
	reconcileOnce(t, r, "local-volume-csi")

	var got admissionv1.ValidatingWebhookConfiguration
	if err := c.Get(context.Background(), client.ObjectKey{Name: "local-volume-csi"}, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Webhooks[0].ClientConfig.CABundle, []byte("THE-CA")) {
		t.Fatalf("a stale bundle was not replaced: %q", got.Webhooks[0].ClientConfig.CABundle)
	}
}

// Deleting the ValidatingWebhookConfiguration is the documented
// break-glass. A reconciler that re-created it would defeat that at the
// worst possible moment -- which is precisely when someone is restarting
// things.
func TestCABundleReconcilerNeverCreatesAMissingConfiguration(t *testing.T) {
	c := newFakeClient(t)

	r := &CABundleReconciler{Client: c, ConfigName: "local-volume-csi", CA: []byte("THE-CA")}
	reconcileOnce(t, r, "local-volume-csi") // must not error

	var got admissionv1.ValidatingWebhookConfiguration
	err := c.Get(context.Background(), client.ObjectKey{Name: "local-volume-csi"}, &got)
	if err == nil {
		t.Fatal("the reconciler re-created a deleted webhook configuration, defeating break-glass")
	}
}

// Both replicas may reconcile across a leadership handover. Writing an
// unchanged object every pass would churn the audit log and the
// resourceVersion for nothing.
func TestCABundleReconcilerDoesNotWriteWhenAlreadyCorrect(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := webhookConfig("local-volume-csi", []byte("THE-CA"))

	var updates int
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cfg).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updates++
				return cl.Update(ctx, obj, opts...)
			},
		}).Build()

	r := &CABundleReconciler{Client: c, ConfigName: "local-volume-csi", CA: []byte("THE-CA")}
	reconcileOnce(t, r, "local-volume-csi")

	if updates != 0 {
		t.Fatalf("the reconciler wrote %d time(s) to an already-correct object", updates)
	}
}

// A request for some OTHER webhook configuration in the cluster must be
// ignored. The cache is name-restricted in cmd/controller, but that
// restriction is configuration; this is the behaviour.
func TestCABundleReconcilerIgnoresOtherConfigurations(t *testing.T) {
	other := webhookConfig("somebody-elses-webhook", nil)
	c := newFakeClient(t, other)

	r := &CABundleReconciler{Client: c, ConfigName: "local-volume-csi", CA: []byte("THE-CA")}
	reconcileOnce(t, r, "somebody-elses-webhook")

	var got admissionv1.ValidatingWebhookConfiguration
	if err := c.Get(context.Background(), client.ObjectKey{Name: "somebody-elses-webhook"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Webhooks[0].ClientConfig.CABundle != nil {
		t.Fatalf("patched an unrelated webhook configuration: %q", got.Webhooks[0].ClientConfig.CABundle)
	}
}
