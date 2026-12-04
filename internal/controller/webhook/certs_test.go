// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A fixed instant. Nothing here reads the wall clock: a certificate test
// that asks "is it valid now" cannot observe the boundary it exists to
// pin: a time-based test that reads the wall clock cannot see what it asserts.
var testNow = time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)

var testDNSNames = []string{
	"local-volume-csi-webhook.kube-system.svc",
	"local-volume-csi-webhook.kube-system.svc.cluster.local",
}

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// The leaf must chain to the CA the bundle publishes, or the apiserver
// trusts a caBundle that cannot verify the certificate we serve -- which
// under failurePolicy: Fail is a cluster-wide write outage that no unit
// test would otherwise catch.
func TestGeneratedLeafChainsToThePublishedCA(t *testing.T) {
	b, err := GenerateCertBundle(testDNSNames, testNow)
	if err != nil {
		t.Fatalf("GenerateCertBundle: %v", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b.CAPEM) {
		t.Fatal("CAPEM is not a parseable certificate")
	}
	block, _ := pem.Decode(b.CertPEM)
	if block == nil {
		t.Fatal("CertPEM is not PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parsing the leaf: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:       pool,
		CurrentTime: testNow,
		DNSName:     testDNSNames[0],
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("the leaf does not verify against the published CA: %v", err)
	}
}

// The lifetime, asserted at both ends. The far edge is the point:
// a bundle that expired in a year would put a fuse in the tree that no
// test would find until it burned.
func TestBundleValiditySpansTheRuledLifetime(t *testing.T) {
	b, err := GenerateCertBundle(testDNSNames, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		at      time.Time
		wantErr bool
	}{
		{"at issue", testNow, false},
		{"one year in", testNow.AddDate(1, 0, 0), false},
		{"just inside the lifetime", testNow.Add(CertLifetime - 24*time.Hour), false},
		{"past the lifetime", testNow.Add(CertLifetime + 24*time.Hour), true},
		{"before it was issued", testNow.AddDate(0, 0, -2), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := b.Valid(testDNSNames, tc.at)
			if tc.wantErr && err == nil {
				t.Error("Valid accepted a certificate outside its validity window")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Valid rejected a certificate inside its window: %v", err)
			}
		})
	}
}

// A Service renamed or moved namespace changes the SANs. Serving the old
// certificate would fail the apiserver's hostname check with an opaque
// x509 error, so this is what triggers regeneration.
func TestBundleIsInvalidForDifferentDNSNames(t *testing.T) {
	b, err := GenerateCertBundle(testDNSNames, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Valid([]string{"someone-else.default.svc"}, testNow); err == nil {
		t.Fatal("Valid accepted a certificate that does not cover the requested name")
	}
}

func TestEnsureCertSecretCreatesTheSecretWhenAbsent(t *testing.T) {
	c := newFakeClient(t)
	key := client.ObjectKey{Namespace: "kube-system", Name: "webhook-cert"}

	b, err := EnsureCertSecret(context.Background(), c, key, testDNSNames, testNow)
	if err != nil {
		t.Fatalf("EnsureCertSecret: %v", err)
	}
	if err := b.Valid(testDNSNames, testNow); err != nil {
		t.Fatalf("the returned bundle is not valid: %v", err)
	}

	var stored corev1.Secret
	if err := c.Get(context.Background(), key, &stored); err != nil {
		t.Fatalf("the Secret was not created: %v", err)
	}
	// The layout must match what cert-manager writes, so the two cert
	// paths agree and a CertDir mount is drop-in.
	for _, k := range []string{"tls.crt", "tls.key", "ca.crt"} {
		if len(stored.Data[k]) == 0 {
			t.Errorf("Secret is missing key %q", k)
		}
	}
}

// The second replica must ADOPT the first's certificate, not mint its
// own. If both served their own, the caBundle could carry only one CA and
// the other replica's admission calls would fail at TLS.
func TestEnsureCertSecretReusesAnExistingValidSecret(t *testing.T) {
	c := newFakeClient(t)
	key := client.ObjectKey{Namespace: "kube-system", Name: "webhook-cert"}

	first, err := EnsureCertSecret(context.Background(), c, key, testDNSNames, testNow)
	if err != nil {
		t.Fatal(err)
	}
	second, err := EnsureCertSecret(context.Background(), c, key, testDNSNames, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.CertPEM, second.CertPEM) {
		t.Fatal("the second call minted a new certificate instead of adopting the stored one")
	}
	if !bytes.Equal(first.CAPEM, second.CAPEM) {
		t.Fatal("the second call published a different CA")
	}
}

// The actual claim, forced deterministically rather than raced:
// when a peer wins the create, we adopt the winner's bundle. The
// interceptor makes the Create return AlreadyExists exactly once, which
// is the state a real replica sees when it loses.
func TestEnsureCertSecretAdoptsTheWinnersBundleOnAlreadyExists(t *testing.T) {
	key := client.ObjectKey{Namespace: "kube-system", Name: "webhook-cert"}

	// The peer's bundle, already stored by the time our Create lands.
	peer, err := GenerateCertBundle(testDNSNames, testNow)
	if err != nil {
		t.Fatal(err)
	}
	peerSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data: map[string][]byte{
			"tls.crt": peer.CertPEM, "tls.key": peer.KeyPEM, "ca.crt": peer.CAPEM,
		},
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var hidden = true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(peerSecret).
		WithInterceptorFuncs(interceptor.Funcs{
			// The first Get sees nothing -- we are the replica that
			// checked before the peer wrote. Every later Get sees the
			// peer's object, so our Create loses.
			Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if hidden && k == key {
					hidden = false
					return apierrors.NewNotFound(corev1.Resource("secrets"), k.Name)
				}
				return cl.Get(ctx, k, obj, opts...)
			},
		}).Build()

	got, err := EnsureCertSecret(context.Background(), c, key, testDNSNames, testNow)
	if err != nil {
		t.Fatalf("EnsureCertSecret lost the race and did not recover: %v", err)
	}
	if !bytes.Equal(got.CertPEM, peer.CertPEM) {
		t.Fatal("the loser served its own certificate instead of adopting the winner's")
	}
}

// An expired stored bundle must be replaced, or the pod comes up serving
// a certificate the apiserver will reject.
func TestEnsureCertSecretReplacesAnExpiredBundle(t *testing.T) {
	key := client.ObjectKey{Namespace: "kube-system", Name: "webhook-cert"}
	old, err := GenerateCertBundle(testDNSNames, testNow)
	if err != nil {
		t.Fatal(err)
	}
	c := newFakeClient(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data: map[string][]byte{
			"tls.crt": old.CertPEM, "tls.key": old.KeyPEM, "ca.crt": old.CAPEM,
		},
	})

	later := testNow.Add(CertLifetime + 24*time.Hour)
	got, err := EnsureCertSecret(context.Background(), c, key, testDNSNames, later)
	if err != nil {
		t.Fatalf("EnsureCertSecret: %v", err)
	}
	if bytes.Equal(got.CertPEM, old.CertPEM) {
		t.Fatal("an expired certificate was reused")
	}
	if err := got.Valid(testDNSNames, later); err != nil {
		t.Fatalf("the replacement is not valid at the time it was minted: %v", err)
	}
}

// A Secret whose contents are garbage must be replaced rather than
// crashing the process: the natural cause is a hand-edit or a partially
// written object, and refusing to start would take out the controller.
func TestEnsureCertSecretReplacesAnUnparseableBundle(t *testing.T) {
	key := client.ObjectKey{Namespace: "kube-system", Name: "webhook-cert"}
	c := newFakeClient(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Data: map[string][]byte{
			"tls.crt": []byte("not a certificate"),
			"tls.key": []byte("not a key"),
			"ca.crt":  []byte("not a CA"),
		},
	})

	got, err := EnsureCertSecret(context.Background(), c, key, testDNSNames, testNow)
	if err != nil {
		t.Fatalf("EnsureCertSecret: %v", err)
	}
	if err := got.Valid(testDNSNames, testNow); err != nil {
		t.Fatalf("the replacement is not valid: %v", err)
	}
}
