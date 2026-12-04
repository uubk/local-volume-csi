// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The Service name the apiserver dials, and the configuration the chart
// renders. Both are the real strings, not placeholders: the gate compares
// the certificate's SANs against the first, so a row that passed with a
// stand-in name would prove nothing about the deployed shape.
const (
	readinessConfigName = "local-volume-csi"
	readinessServiceDNS = "local-volume-csi-webhook.kube-system.svc"
)

func mustBundle(t *testing.T, dnsNames []string, at time.Time) *CertBundle {
	t.Helper()
	b, err := GenerateCertBundle(dnsNames, at)
	if err != nil {
		t.Fatalf("GenerateCertBundle(%v): %v", dnsNames, err)
	}
	return b
}

// mustChain mints root -> intermediate -> leaf, which GenerateCertBundle
// cannot: it self-signs one CA and signs one leaf directly off it. This is the
// shape cert-manager produces for an issuer with an intermediate: tls.crt
// holds the leaf followed by the chain up to but NOT including the root, and
// the injected caBundle holds the root alone. Kept here rather than in
// certs.go because nothing in production mints a three-tier chain.
func mustChain(t *testing.T, dnsName string, at time.Time) (rootPEM, intermediatePEM, leafPEM []byte) {
	t.Helper()
	notBefore, notAfter := at.Add(-time.Hour), at.Add(CertLifetime)

	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generating a key: %v", err)
		}
		return key
	}
	sign := func(tmpl, parent *x509.Certificate, pub any, by crypto.Signer) ([]byte, *x509.Certificate) {
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, by)
		if err != nil {
			t.Fatalf("signing %q: %v", tmpl.Subject.CommonName, err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatalf("parsing %q: %v", tmpl.Subject.CommonName, err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert
	}
	caTemplate := func(commonName string, serial int64) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: commonName},
			NotBefore:             notBefore,
			NotAfter:              notAfter,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
	}

	rootKey, intermediateKey, leafKey := newKey(), newKey(), newKey()

	root := caTemplate("test root CA", 1)
	rootPEM, rootCert := sign(root, root, &rootKey.PublicKey, rootKey) // self-signed
	intermediatePEM, intermediateCert := sign(
		caTemplate("test intermediate CA", 2), rootCert, &intermediateKey.PublicKey, rootKey)
	leafPEM, _ = sign(&x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, intermediateCert, &leafKey.PublicKey, intermediateKey)

	return rootPEM, intermediatePEM, leafPEM
}

// The gate's whole reason to exist: between a replica reporting Ready and
// somebody writing the caBundle, the apiserver rejects the webhook with an
// x509 error, and under failurePolicy: Fail that is every write to our CRDs
// failing cluster-wide. Each row below names, in `catches`, a wrong gate this
// row would fail -- not necessarily one no other row would also fail; every
// claim here was checked by mutating Check and watching which rows died. A row
// that catches nothing is marked as the positive control and nothing else.
func TestReadinessGateCheck(t *testing.T) {
	now := time.Now()

	// What this replica serves.
	served := mustBundle(t, []string{readinessServiceDNS}, now)
	// The same DNS names under a DIFFERENT CA: the misrotation, where the
	// bundle is present, well-formed and wrong.
	foreign := mustBundle(t, []string{readinessServiceDNS}, now)
	// A certificate that chains to its own CA but carries the wrong SAN.
	otherName := mustBundle(t, []string{"other.kube-system.svc"}, now)
	// The cert-manager-with-an-intermediate shape: the served file carries the
	// leaf and the intermediate, the caBundle carries the root alone.
	rootPEM, intermediatePEM, chainLeafPEM := mustChain(t, readinessServiceDNS, now)

	servedLeaf := func() ([]byte, error) { return served.CertPEM, nil }

	// Distinguishable entry names come from webhookConfig in cabundle_test.go:
	// hook-a..., hook-b..., which is what lets row 5 assert the SECOND entry.
	const secondEntry = "hook-b.localvolume.k8s.maxf.dev"

	rows := []struct {
		name    string
		catches string
		objs    []client.Object
		leaf    func() ([]byte, error)
		wantErr string // "" means the gate must report Ready
	}{
		{
			name:    "no configuration object at all is Ready",
			catches: "a gate that demands the configuration exist, which would stall the rollout that break-glass exists to allow",
			objs:    nil,
			leaf:    servedLeaf,
		},
		{
			name:    "one entry carrying the CA we serve under is Ready",
			catches: "nothing on its own; the positive control",
			objs:    []client.Object{webhookConfig(readinessConfigName, served.CAPEM)},
			leaf:    servedLeaf,
		},
		{
			name:    "an empty caBundle is not Ready",
			catches: "a gate that only checks the configuration exists",
			objs:    []client.Object{webhookConfig(readinessConfigName, nil)},
			leaf:    servedLeaf,
			wantErr: "carries no caBundle yet",
		},
		{
			name:    "a caBundle from a foreign CA is not Ready",
			catches: "a gate that only checks the caBundle is non-empty -- the misrotation this gate exists for",
			objs:    []client.Object{webhookConfig(readinessConfigName, foreign.CAPEM)},
			leaf:    servedLeaf,
			wantErr: "does not trust the certificate this replica serves",
		},
		{
			name:    "a good first entry does not excuse a bad second entry",
			catches: "a gate that stops at the first entry it likes",
			objs:    []client.Object{webhookConfig(readinessConfigName, served.CAPEM, nil)},
			leaf:    servedLeaf,
			wantErr: secondEntry,
		},
		{
			// The configuration is present and correct on purpose: with no
			// object at all, row 1's break-glass path would return nil before
			// the leaf is ever read, and this row would pass a gate that never
			// calls Leaf.
			name:    "an unreadable served certificate is not Ready",
			catches: "a gate that treats an unreadable leaf as ready",
			objs:    []client.Object{webhookConfig(readinessConfigName, served.CAPEM)},
			leaf:    func() ([]byte, error) { return nil, fmt.Errorf("no such file or directory") },
			wantErr: "reading the served certificate",
		},
		{
			name:    "a caBundle that is not PEM is not Ready",
			catches: "a gate that treats unparseable bytes as trusted",
			objs:    []client.Object{webhookConfig(readinessConfigName, []byte("not a certificate"))},
			leaf:    servedLeaf,
			wantErr: "not parseable PEM",
		},
		{
			// The chain is perfect here; only the name is wrong. This is the
			// hostname check the apiserver performs, and it is the half of
			// verification a Roots-only gate silently drops.
			name:    "a certificate for the wrong DNS name is not Ready",
			catches: "a gate that verifies the chain but not the name the apiserver dials",
			objs:    []client.Object{webhookConfig(readinessConfigName, otherName.CAPEM)},
			leaf:    func() ([]byte, error) { return otherName.CertPEM, nil },
			wantErr: "does not trust the certificate this replica serves for",
		},
		{
			// The apiserver accepts this chain: the intermediate travels in the
			// TLS handshake, and the caBundle's root is what signed it. A gate
			// that read only the first PEM block would refuse it, so the pod
			// would never go Ready on exactly the install this gate protects.
			name:    "a leaf plus its intermediate is Ready against a root-only caBundle",
			catches: "a gate that verifies only the first PEM block, with no intermediates -- the shape that turns this gate into an outage under a cert-manager issuer with an intermediate",
			objs:    []client.Object{webhookConfig(readinessConfigName, rootPEM)},
			leaf:    func() ([]byte, error) { return bytes.Join([][]byte{chainLeafPEM, intermediatePEM}, nil), nil },
		},
		{
			// Chain, bundle and DNS name are all the row above's; the ONE
			// variable is whether the intermediate was served. A gate that
			// enforced the verify only when it had found an intermediate --
			// treating a bare leaf as nothing to judge -- would pass row 9 and
			// fail here.
			name:    "a leaf without its intermediate is not Ready against a root-only caBundle",
			catches: "a gate that enforces the verify only when an intermediate was served",
			objs:    []client.Object{webhookConfig(readinessConfigName, rootPEM)},
			leaf:    func() ([]byte, error) { return chainLeafPEM, nil },
			wantErr: "does not trust the certificate this replica serves",
		},
		{
			// Brief step 4's other half: a configuration the chart rendered with
			// no entries leaves the apiserver nothing to call, so there is
			// nothing to wait for. A gate that demanded at least one trusted
			// entry would hold the pod out of the endpoints forever here.
			name:    "a configuration with zero webhook entries is Ready",
			catches: "a gate that requires at least one entry to have passed",
			objs:    []client.Object{webhookConfig(readinessConfigName)},
			leaf:    servedLeaf,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			gate := &ReadinessGate{
				Reader:     newFakeClient(t, row.objs...),
				ConfigName: readinessConfigName,
				DNSName:    readinessServiceDNS,
				Leaf:       row.leaf,
			}

			assertVerdict(t, gate.Check(context.Background()), row.wantErr, "the gate", row.catches)
		})
	}
}

// assertVerdict compares one Check result against what a row wants: an empty
// `want` means Ready, anything else a substring the error must contain.
// `stage` names WHICH call this was, which is the whole difference between the
// two calls a latch row takes.
func assertVerdict(t *testing.T, err error, want, stage, catches string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("%s reported not-ready but should have been ready: %v (catches: %s)", stage, err, catches)
	case want != "" && err == nil:
		t.Fatalf("%s reported ready; wanted an error containing %q (catches: %s)", stage, want, catches)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Fatalf("%s error %q does not contain %q (catches: %s)", stage, err, want, catches)
	}
}

// newFlakyClient reads objs back normally until *failing goes true, from when
// its Get returns a transient apiserver error. interceptor.Funcs is how this
// package's other tests reach into the fake client; one switchable client
// rather than two keeps ONE gate -- and therefore one latch -- across the
// before and after calls a latch row needs.
func newFlakyClient(t *testing.T, failing *bool, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				if *failing {
					// Deliberately NOT a NotFound: absence is the break-glass
					// path and means Ready, which is the opposite of what a
					// failed read should mean.
					return apierrors.NewServiceUnavailable("etcdserver: request timed out")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
}

// A readiness probe is not an oracle. The chart polls every 10 s with
// timeoutSeconds 5 and the default failureThreshold 3, so about 20 to 30
// seconds of slow or failing GETs would drop a HEALTHY replica out of the
// webhook Service's endpoints -- denied writes under failurePolicy: Fail,
// which is the very outage this gate exists to prevent. A read that failed
// carries no information about the caBundle, so the gate answers with its last
// DEFINITIVE verdict. Until there is one, a failed read still gates: a pod
// that has never reached the apiserver has nothing to stand on.
func TestReadinessGateLatchesItsLastVerdict(t *testing.T) {
	now := time.Now()
	served := mustBundle(t, []string{readinessServiceDNS}, now)

	rows := []struct {
		name    string
		catches string
		objs    []client.Object
		// leaf overrides what this replica serves; nil means the good
		// certificate, which is what every row but the Leaf-error one wants.
		leaf func() ([]byte, error)
		// prime takes a Check BEFORE the reads start failing, so the gate has
		// a verdict to fall back on; wantPrime is what that call must report.
		prime       bool
		wantPrime   string
		wantLatched string // what the Check DURING the read failure must report
	}{
		{
			name:        "a read failure with no verdict yet still gates",
			catches:     "a gate that reports Ready before it has ever managed to read the configuration",
			objs:        []client.Object{webhookConfig(readinessConfigName, served.CAPEM)},
			wantLatched: "reading webhook configuration",
		},
		{
			name:        "a Ready verdict survives a read failure",
			catches:     "a gate with no latch, which drops a healthy replica out of the endpoints on a transient apiserver failure",
			objs:        []client.Object{webhookConfig(readinessConfigName, served.CAPEM)},
			prime:       true,
			wantLatched: "",
		},
		{
			name:        "a NotReady verdict survives a read failure",
			catches:     "a gate that latches only the happy verdict, or answers nil to any read error",
			objs:        []client.Object{webhookConfig(readinessConfigName, nil)},
			prime:       true,
			wantPrime:   "carries no caBundle yet",
			wantLatched: "carries no caBundle yet",
		},
		{
			// The asymmetry the latch depends on: the configuration reads
			// fine here and the CERTIFICATE is what fails, which is local and
			// definitive, so nothing is stored. A gate that latched it would
			// answer the later read failure with a stale certificate problem
			// -- and a gate that stored a verdict for every outcome would
			// answer it with nil, which is a replica in the endpoints that
			// has never once proved the apiserver can call it.
			name:        "a certificate failure is not latched, so a later read failure still gates",
			catches:     "a gate that latches Leaf errors, or one that answers nil once any verdict exists",
			objs:        []client.Object{webhookConfig(readinessConfigName, served.CAPEM)},
			leaf:        func() ([]byte, error) { return nil, fmt.Errorf("no such file or directory") },
			prime:       true,
			wantPrime:   "reading the served certificate",
			wantLatched: "reading webhook configuration",
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			failing := false
			leaf := row.leaf
			if leaf == nil {
				leaf = func() ([]byte, error) { return served.CertPEM, nil }
			}
			gate := &ReadinessGate{
				Reader:     newFlakyClient(t, &failing, row.objs...),
				ConfigName: readinessConfigName,
				DNSName:    readinessServiceDNS,
				Leaf:       leaf,
			}
			if row.prime {
				assertVerdict(t, gate.Check(context.Background()), row.wantPrime,
					"the priming Check", row.catches)
			}
			failing = true
			assertVerdict(t, gate.Check(context.Background()), row.wantLatched,
				"the Check taken during the read failure", row.catches)
		})
	}
}

// newStuckClient is newFlakyClient's twin, differing in the one way that
// matters to the read budget: while *stuck the Get does not FAIL, it never
// answers -- the apiserver that stopped talking rather than the one saying no.
func newStuckClient(t *testing.T, stuck *bool, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption,
			) error {
				if *stuck {
					<-ctx.Done()
					return ctx.Err()
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
}

// The latch can only answer if Check RETURNS. A GET with no deadline of its own
// outlives the probe's timeoutSeconds, so the probe fails while Check is still
// waiting and the latched verdict never reaches kubelet: three of those, ten
// seconds apart, and a HEALTHY replica leaves the webhook Service's endpoints
// -- the outage this gate exists to prevent, caused by the gate. Hence a read
// budget strictly below the probe's.
func TestReadinessGateBoundsItsOwnRead(t *testing.T) {
	served := mustBundle(t, []string{readinessServiceDNS}, time.Now())

	// What the chart's readinessProbe allows one poll (timeoutSeconds: 5). A
	// Check that outlives it is a failed probe whatever it returns afterwards.
	const probeTimeout = 5 * time.Second
	if DefaultReadTimeout >= probeTimeout {
		t.Fatalf("DefaultReadTimeout %v is not below the chart's probe timeout %v, so a stuck read "+
			"fails the probe before the gate can answer from its latch", DefaultReadTimeout, probeTimeout)
	}

	stuck := false
	gate := &ReadinessGate{
		Reader:     newStuckClient(t, &stuck, webhookConfig(readinessConfigName, served.CAPEM)),
		ConfigName: readinessConfigName,
		DNSName:    readinessServiceDNS,
		Leaf:       func() ([]byte, error) { return served.CertPEM, nil },
		// 200 ms rather than the 3 s default so the test costs 200 ms: what is
		// under test is the RELATION -- a read budget under the probe's -- and
		// not the number.
		ReadTimeout: 200 * time.Millisecond,
	}
	assertVerdict(t, gate.Check(context.Background()), "", "the priming Check",
		"nothing on its own; without a latched Ready verdict the assertion below proves nothing")

	// The probe's own deadline, so that a gate handing ctx straight to the Get
	// fails this test in 5 s instead of hanging in it.
	probeCtx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	stuck = true
	start := time.Now()
	err := gate.Check(probeCtx)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("the Check taken during a stuck read reported not-ready (%v) instead of its latched Ready verdict", err)
	}
	if elapsed > probeTimeout-time.Second {
		t.Fatalf("Check took %v on a stuck read, which the probe's %v budget would never have waited for "+
			"(catches: a gate whose GET has no deadline of its own, so the latch never gets to answer)",
			elapsed, probeTimeout)
	}
}

// A Check answered from the latch is otherwise invisible: the probe passes and
// nothing is returned, so an RBAC change that took `get` away on the
// configuration -- every read Forbidden from now on, the verdict frozen at
// whatever it last was -- looks exactly like a healthy replica. Log the
// transitions, and ONLY the transitions: once when the latch takes over and
// once when reads come back, so a flapping apiserver cannot turn readiness into
// six lines a minute.
func TestReadinessGateLogsEachLatchTransitionOnce(t *testing.T) {
	served := mustBundle(t, []string{readinessServiceDNS}, time.Now())

	var lines []string
	failing := false
	gate := &ReadinessGate{
		Reader:     newFlakyClient(t, &failing, webhookConfig(readinessConfigName, served.CAPEM)),
		ConfigName: readinessConfigName,
		DNSName:    readinessServiceDNS,
		Leaf:       func() ([]byte, error) { return served.CertPEM, nil },
		Log: funcr.New(func(prefix, args string) {
			lines = append(lines, prefix+" "+args)
		}, funcr.Options{}),
	}

	count := func(substr string) int {
		n := 0
		for _, l := range lines {
			if strings.Contains(l, substr) {
				n++
			}
		}
		return n
	}
	// Substrings, not whole lines: the wording is prose an operator reads, and
	// pinning it verbatim would make every reword a test failure.
	const (
		tookOver = "answering from its latched verdict"
		resumed  = "reading the webhook configuration again"
	)
	check := func(stage string) {
		t.Helper()
		if err := gate.Check(context.Background()); err != nil {
			t.Fatalf("%s reported not-ready: %v", stage, err)
		}
	}

	check("the priming Check")
	if got := count(tookOver) + count(resumed); got != 0 {
		t.Fatalf("a Check that read the configuration logged %d transition line(s); reads that work are not news", got)
	}

	failing = true
	check("the first Check during the read failure")
	check("the second Check during the read failure")
	if got := count(tookOver); got != 1 {
		t.Fatalf("two Checks answered from the latch logged %d line(s), want 1 "+
			"(catches: a gate that logs nothing, and one that logs every poll)", got)
	}
	// A Forbidden is not a hiccup, and it is only distinguishable from one if
	// the read error travels with the line.
	if joined := strings.Join(lines, "\n"); !strings.Contains(joined, "request timed out") {
		t.Fatalf("the latch line does not carry the read error, so a Forbidden would look like an apiserver "+
			"hiccup:\n%s", joined)
	}

	failing = false
	check("the first Check after reads recovered")
	check("the second Check after reads recovered")
	if got := count(resumed); got != 1 {
		t.Fatalf("two Checks after recovery logged %d resume line(s), want 1 "+
			"(catches: a gate that never says the latch stopped answering)", got)
	}

	failing = true
	check("the Check during a second read failure")
	if got := count(tookOver); got != 2 {
		t.Fatalf("a second latch episode brings the total to %d line(s), want 2: the transition is per "+
			"episode, not once per process", got)
	}
}

// Check runs inside net/http's probe handler, which swallows a panic per
// connection: a nil Reader or Leaf would show up as a probe that flaps with no
// message in any log. Name the wiring bug instead.
func TestReadinessGateRefusesToPanicWhenUnconfigured(t *testing.T) {
	served := mustBundle(t, []string{readinessServiceDNS}, time.Now())

	rows := []struct {
		name string
		gate *ReadinessGate
	}{
		{
			name: "no Reader",
			gate: &ReadinessGate{
				ConfigName: readinessConfigName, DNSName: readinessServiceDNS,
				Leaf: func() ([]byte, error) { return served.CertPEM, nil },
			},
		},
		{
			// Reached only because the guard is at the TOP of Check: with no
			// objects the break-glass path would return nil long before Leaf.
			name: "no Leaf",
			gate: &ReadinessGate{
				Reader: newFakeClient(t), ConfigName: readinessConfigName, DNSName: readinessServiceDNS,
			},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			err := row.gate.Check(context.Background())
			if err == nil {
				t.Fatal("an unconfigured gate reported Ready")
			}
			if !strings.Contains(err.Error(), "readiness gate is not fully configured") {
				t.Fatalf("error %q does not name the misconfiguration", err)
			}
		})
	}
}
