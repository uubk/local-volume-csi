// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultReadTimeout leaves time to answer the chart's five-second readiness probe.
const DefaultReadTimeout = 3 * time.Second

// ReadinessGate checks that every webhook entry trusts this replica's certificate.
// On a failed configuration read it returns the last definitive verdict, or the
// read error if none exists. A transient apiserver outage must not evict a
// healthy webhook endpoint. Local certificate read and parse errors are not latched.
type ReadinessGate struct {
	// Reader is the UNCACHED API reader (mgr.GetAPIReader()): readiness is
	// polled every 10 s per replica, and on the cert-manager path nothing else
	// in this binary watches webhook configurations, so a cached read would
	// start an informer for one object.
	Reader client.Reader
	// ConfigName is the ValidatingWebhookConfiguration the chart renders.
	ConfigName string
	// DNSName is the name the apiserver dials: <service>.<namespace>.svc.
	DNSName string
	// Leaf returns the PEM of the certificate this replica serves RIGHT NOW:
	// the in-memory bundle on the self-signed path, the mounted tls.crt on the
	// cert-manager path (what controller-runtime's certwatcher serves after a
	// renewal).
	Leaf func() ([]byte, error)
	// ReadTimeout bounds the GET. Keep it below the probe timeout so the latch can answer.
	ReadTimeout time.Duration
	// Log reports when failed reads start and stop using the last verdict.
	Log logr.Logger

	// The latch. Guarded by mu because /readyz is served by net/http and two
	// probes can overlap; the manager holds one gate for the process.
	mu          sync.Mutex
	lastVerdict error
	haveVerdict bool
	// Whether the latch is currently standing in for reads, so each episode is
	// logged once at its start and once at its end rather than every poll.
	answeringFromLatch bool
}

// Check returns nil when the apiserver can call this replica, and an error
// naming what stands in the way otherwise.
func (g *ReadinessGate) Check(ctx context.Context) error {
	// A nil field is a wiring bug, and Check runs inside net/http's probe
	// handler, which swallows a panic per connection: the operator would see a
	// probe that flaps with no message anywhere. Name it instead.
	if g.Reader == nil || g.Leaf == nil {
		return fmt.Errorf("readiness gate is not fully configured: Reader and Leaf are both required")
	}

	// The budget is the gate's own, not the probe's: kubelet's timeoutSeconds
	// cuts the CONNECTION, which leaves Check blocked in the Get and the latch
	// with no chance to answer. See DefaultReadTimeout.
	readCtx, cancel := context.WithTimeout(ctx, g.readTimeout())
	defer cancel()

	var cfg admissionv1.ValidatingWebhookConfiguration
	err := g.Reader.Get(readCtx, client.ObjectKey{Name: g.ConfigName}, &cfg)
	// A NotFound is the apiserver ANSWERING, so it counts as a read that
	// worked; only a read that told us nothing reaches the latch. A timeout
	// lands here too, which is the point of the budget above.
	if err != nil && !apierrors.IsNotFound(err) {
		// The read failed, which tells us nothing about the caBundle. Answer
		// with what we last actually read rather than manufacturing a
		// not-ready out of an apiserver hiccup. See the type's doc comment.
		if have, verdict := g.latched(); have {
			g.noteLatchAnswering(err, verdict)
			return verdict
		}
		return fmt.Errorf("reading webhook configuration %q: %w", g.ConfigName, err)
	}
	g.noteReadWorked()

	if apierrors.IsNotFound(err) {
		// Absence is break-glass (the documented remedy for a controller
		// outage) or a chart with the webhook disabled. Nothing gates
		// admission then, so nothing is worth waiting for -- and a replica
		// that fell out of the endpoints here would stall the very rollout
		// the break-glass exists to allow. Definitive, so it latches.
		return g.remember(nil)
	}

	// Read the leaf per call, not per process: on the cert-manager path the
	// file on disk changes under us at renewal, and a snapshot taken at boot
	// would keep answering for a certificate nobody serves any more.
	leafPEM, err := g.Leaf()
	if err != nil {
		return fmt.Errorf("reading the served certificate: %w", err)
	}
	// The served file is a CHAIN, not one certificate. cert-manager writes the
	// leaf followed by every issuer up to but NOT including the root, and
	// controller-runtime serves that file verbatim, so the apiserver receives
	// those intermediates in the handshake and completes the chain against its
	// caBundle root. Verifying the first block ALONE against a root-only
	// caBundle fails with "signed by unknown authority" on a chain the
	// apiserver itself accepts -- which would hold the pod out of the
	// endpoints forever on exactly the install this gate exists to protect.
	// Hence: first CERTIFICATE block is the leaf, the rest are intermediates.
	var leaf *x509.Certificate
	intermediates := x509.NewCertPool()
	for rest := leafPEM; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			// A key or a parameter block sharing the file is not ours to read.
			continue
		}
		cert, parseErr := x509.ParseCertificate(block.Bytes)
		if parseErr != nil {
			return fmt.Errorf("parsing the served certificate: %w", parseErr)
		}
		if leaf == nil {
			leaf = cert
			continue
		}
		intermediates.AddCert(cert)
	}
	if leaf == nil {
		return fmt.Errorf("the served certificate is not PEM")
	}

	// A single untrusted entry blocks writes to every CRD matched by its rules.
	for _, w := range cfg.Webhooks {
		if len(w.ClientConfig.CABundle) == 0 {
			return g.remember(fmt.Errorf(
				"webhook configuration %q entry %q carries no caBundle yet; "+
					"the apiserver cannot call this webhook until the caBundle reconciler or cainjector has written it",
				g.ConfigName, w.Name))
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(w.ClientConfig.CABundle) {
			return g.remember(fmt.Errorf("webhook configuration %q entry %q caBundle is not parseable PEM",
				g.ConfigName, w.Name))
		}
		// Match the apiserver's handshake: dial the Service name, take roots
		// from this entry and intermediates from the served certificate chain.
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:         pool,
			Intermediates: intermediates,
			DNSName:       g.DNSName,
			CurrentTime:   time.Now(),
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			return g.remember(fmt.Errorf(
				"webhook configuration %q entry %q carries a caBundle that does not trust the certificate "+
					"this replica serves for %s (%v); a CA mismatch: a rotation in progress, or a stale bundle",
				g.ConfigName, w.Name, g.DNSName, err))
		}
	}
	return g.remember(nil)
}

// remember records only configuration verdicts, not local certificate read errors.
func (g *ReadinessGate) remember(verdict error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastVerdict, g.haveVerdict = verdict, true
	return verdict
}

// latched distinguishes a stored Ready (nil) verdict from no verdict yet.
func (g *ReadinessGate) latched() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.haveVerdict, g.lastVerdict
}

func (g *ReadinessGate) readTimeout() time.Duration {
	if g.ReadTimeout > 0 {
		return g.ReadTimeout
	}
	return DefaultReadTimeout
}

// Log the first failed read so a latched Ready verdict cannot hide lost RBAC access.
func (g *ReadinessGate) noteLatchAnswering(readErr error, verdict error) {
	g.mu.Lock()
	first := !g.answeringFromLatch
	g.answeringFromLatch = true
	g.mu.Unlock()
	if !first {
		return
	}
	// Keep the log sink outside the lock; readiness probes can overlap.
	latched := "ready"
	if verdict != nil {
		latched = verdict.Error()
	}
	g.Log.Info(
		"readiness is answering from its latched verdict because the webhook configuration cannot be read",
		"name", g.ConfigName, "error", readErr.Error(), "latchedVerdict", latched)
}

func (g *ReadinessGate) noteReadWorked() {
	g.mu.Lock()
	wasLatched := g.answeringFromLatch
	g.answeringFromLatch = false
	g.mu.Unlock()
	if !wasLatched {
		return
	}
	g.Log.Info("readiness is reading the webhook configuration again; its latch has stopped answering",
		"name", g.ConfigName)
}

// ServedLeafFromDir reads tls.crt on each check so readiness sees cert-manager renewals.
func ServedLeafFromDir(dir string) func() ([]byte, error) {
	path := filepath.Join(dir, certKey)
	return func() ([]byte, error) {
		return os.ReadFile(path)
	}
}
