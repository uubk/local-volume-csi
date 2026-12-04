// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CertLifetime is deliberately long.
const CertLifetime = 10 * 365 * 24 * time.Hour

// Secret data keys. These match what cert-manager writes, so the two cert
// paths agree on layout and a CertDir mount is drop-in.
const (
	certKey = "tls.crt"
	keyKey  = "tls.key"
	caKey   = "ca.crt"
)

// CertBundle is a serving certificate and the CA that signed it. The CA
// is what goes into the webhook configuration's caBundle.
type CertBundle struct {
	CAPEM   []byte
	CertPEM []byte
	KeyPEM  []byte
}

// TLSCertificate parses the bundle into the form crypto/tls serves.
func (b *CertBundle) TLSCertificate() (*tls.Certificate, error) {
	cert, err := tls.X509KeyPair(b.CertPEM, b.KeyPEM)
	if err != nil {
		return nil, fmt.Errorf("parsing the serving keypair: %w", err)
	}
	return &cert, nil
}

// Valid reports whether the bundle can serve every one of dnsNames at
// the given instant, chaining to its own published CA.
func (b *CertBundle) Valid(dnsNames []string, at time.Time) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b.CAPEM) {
		return fmt.Errorf("the stored CA is not a parseable certificate")
	}
	block, _ := pem.Decode(b.CertPEM)
	if block == nil {
		return fmt.Errorf("the stored certificate is not PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("parsing the stored certificate: %w", err)
	}
	if _, err := tls.X509KeyPair(b.CertPEM, b.KeyPEM); err != nil {
		return fmt.Errorf("the stored key does not match the stored certificate: %w", err)
	}
	for _, name := range dnsNames {
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:       pool,
			CurrentTime: at,
			DNSName:     name,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			return fmt.Errorf("certificate is not usable for %q at %s: %w", name, at.Format(time.RFC3339), err)
		}
	}
	return nil
}

// GenerateCertBundle mints a fresh self-signed CA and a serving
// certificate for dnsNames, both valid from one hour before `at` (so a
// small clock skew between us and the apiserver cannot make a
// just-issued certificate look future-dated) until at+CertLifetime.
func GenerateCertBundle(dnsNames []string, at time.Time) (*CertBundle, error) {
	if len(dnsNames) == 0 {
		return nil, fmt.Errorf("a serving certificate needs at least one DNS name")
	}
	notBefore := at.Add(-time.Hour)
	notAfter := at.Add(CertLifetime)

	caKeyPair, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating the CA key: %w", err)
	}
	caSerial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          caSerial,
		Subject:               pkix.Name{CommonName: "local-volume-csi webhook CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKeyPair.PublicKey, caKeyPair)
	if err != nil {
		return nil, fmt.Errorf("self-signing the CA: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, fmt.Errorf("parsing the CA we just made: %w", err)
	}

	leafKeyPair, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating the serving key: %w", err)
	}
	leafSerial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: leafSerial,
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKeyPair.PublicKey, caKeyPair)
	if err != nil {
		return nil, fmt.Errorf("signing the serving certificate: %w", err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKeyPair)
	if err != nil {
		return nil, fmt.Errorf("marshalling the serving key: %w", err)
	}

	return &CertBundle{
		CAPEM:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER}),
	}, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generating a serial number: %w", err)
	}
	return serial, nil
}

// EnsureCertSecret returns the bundle every replica of this Deployment
// must serve, creating it if this replica is the first to look.
func EnsureCertSecret(
	ctx context.Context,
	c client.Client,
	key client.ObjectKey,
	dnsNames []string,
	at time.Time,
) (*CertBundle, error) {
	// Bounded rather than unbounded: each pass either settles or loses a
	// race, and a race can only be lost to a peer that has just written a
	// usable bundle. Three passes is slack, not a retry policy.
	const attempts = 3
	var lastErr error

	for range attempts {
		var secret corev1.Secret
		err := c.Get(ctx, key, &secret)

		switch {
		case err == nil:
			stored := &CertBundle{
				CAPEM: secret.Data[caKey], CertPEM: secret.Data[certKey], KeyPEM: secret.Data[keyKey],
			}
			if valid := stored.Valid(dnsNames, at); valid == nil {
				return stored, nil
			} else {
				lastErr = valid
			}

			// Unusable: replace it, but only if nobody else already has.
			// Passing the object we read carries its resourceVersion, so
			// a peer that got there first makes this a conflict rather
			// than a clobber.
			fresh, genErr := GenerateCertBundle(dnsNames, at)
			if genErr != nil {
				return nil, genErr
			}
			secret.Data = map[string][]byte{
				certKey: fresh.CertPEM, keyKey: fresh.KeyPEM, caKey: fresh.CAPEM,
			}
			if updErr := c.Update(ctx, &secret); updErr != nil {
				if apierrors.IsConflict(updErr) {
					continue // a peer replaced it; re-read and adopt theirs
				}
				return nil, fmt.Errorf("replacing the unusable certificate secret: %w", updErr)
			}
			return fresh, nil

		case apierrors.IsNotFound(err):
			fresh, genErr := GenerateCertBundle(dnsNames, at)
			if genErr != nil {
				return nil, genErr
			}
			created := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					certKey: fresh.CertPEM, keyKey: fresh.KeyPEM, caKey: fresh.CAPEM,
				},
			}
			if createErr := c.Create(ctx, created); createErr != nil {
				if apierrors.IsAlreadyExists(createErr) {
					continue // a peer won; re-read and adopt theirs
				}
				return nil, fmt.Errorf("creating the certificate secret: %w", createErr)
			}
			return fresh, nil

		default:
			return nil, fmt.Errorf("reading the certificate secret: %w", err)
		}
	}

	if lastErr != nil {
		return nil, fmt.Errorf("could not settle on a certificate after %d attempts: %w", attempts, lastErr)
	}
	return nil, fmt.Errorf("could not settle on a certificate after %d attempts", attempts)
}
