// SPDX-License-Identifier: Apache-2.0

// Package webhook exercises admission requests from a real API server.
package webhook

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/yaml"

	quotav1alpha1 "github.com/uubk/local-volume-csi/api/v1alpha1"
	// The package this subsystem builds is ALSO called webhook, so it is
	// imported aliased, exactly as cmd/controller/main.go does.
	localwebhook "github.com/uubk/local-volume-csi/internal/controller/webhook"
)

var (
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
	ctx       context.Context
	cancel    context.CancelFunc

	// localVolumeCalls counts calls actually reaching LocalVolumeValidator
	// through the manager's registered webhook -- see countingValidator's
	// doc comment for why a plain pass/fail assertion cannot do this job.
	// The counts are not all "must be zero".
	localVolumeCalls *countingValidator
)

// generatedBaseEnvVar lets a caller point this suite at a COPY of the
// generated base instead of the repo's own copy, without touching a
// checked-in file. It exists for Step 5's proof that the suite actually
// installs the shipped rules: mutate a copy, point the suite at it, watch
// the DELETE-guard table fail, then unset this again.
const generatedBaseEnvVar = "WEBHOOKTEST_GENERATED_BASE"

func generatedBasePath() string {
	if p := os.Getenv(generatedBaseEnvVar); p != "" {
		return p
	}
	return filepath.Join("..", "..", "deploy", "kustomize", "base", "resources.yaml")
}

// expectedVWCName is the object this suite is built around -- the same
// name --webhook-config-name must match in production (cmd/controller/main.go)
// and the name deploy/kustomize/base/resources.yaml's webhook.yaml template
// hard-codes. Matched on name, not just kind: matching
// kind alone would let a second, unrelated ValidatingWebhookConfiguration
// added to the base later be silently picked up instead of this one, or
// silently ignored in favour of whichever came first in the file.
const expectedVWCName = "local-volume-csi"

// vwcFromGeneratedBase parses ValidatingWebhookConfiguration/local-volume-csi
// out of the generated kustomize base and PANICS -- fails loudly, not a
// skip -- if the document is absent or decodes to zero webhooks. A suite
// that silently installed nothing would pass every "allowed" assertion in
// this package while proving nothing at all: this project calls that its
// classic false green, and this is the one guard standing between this
// suite and becoming an instance of it.
func vwcFromGeneratedBase(path string) *admissionregistrationv1.ValidatingWebhookConfiguration {
	f, err := os.Open(path)
	if err != nil {
		panic(fmt.Sprintf("reading generated base %q: %v -- has `make generate` been run?", path, err))
	}
	// Opened read-only; a failed Close here cannot lose anything.
	defer func() { _ = f.Close() }()

	reader := k8syaml.NewYAMLReader(bufio.NewReader(f))
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(fmt.Sprintf("splitting generated base %q into documents: %v", path, err))
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}

		var meta struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			panic(fmt.Sprintf("reading a document's kind/name out of %q: %v", path, err))
		}
		if meta.Kind != "ValidatingWebhookConfiguration" || meta.Metadata.Name != expectedVWCName {
			continue
		}

		var vwc admissionregistrationv1.ValidatingWebhookConfiguration
		if err := yaml.Unmarshal(doc, &vwc); err != nil {
			panic(fmt.Sprintf("decoding the ValidatingWebhookConfiguration in %q: %v", path, err))
		}
		if len(vwc.Webhooks) == 0 {
			panic(fmt.Sprintf("%q contains a ValidatingWebhookConfiguration named %q with ZERO "+
				"webhooks -- envtest would install nothing and every 'allowed' assertion in this "+
				"suite would pass without proving anything", path, expectedVWCName))
		}
		return &vwc
	}

	panic(fmt.Sprintf("%q contains no ValidatingWebhookConfiguration named %q -- "+
		"envtest would install nothing and every 'allowed' assertion in this suite "+
		"would pass without proving anything", path, expectedVWCName))
}

// waitForWebhookServer blocks until the given host:port accepts a TLS
// handshake, so tests never race the manager's own webhook server start-up.
func waitForWebhookServer(host string, port int) {
	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // test-only, dialing our own envtest-issued cert
		if err == nil {
			_ = conn.Close()
			return
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	panic(fmt.Sprintf("webhook server at %s never accepted a TLS connection: %v", addr, lastErr))
}

// TestMain starts a real apiserver with our CRDs AND the shipped
// ValidatingWebhookConfiguration installed, then starts a manager serving
// both validators on the port envtest rewrote the configuration to point
// at. Every test in this package submits requests through k8sClient
// straight to that apiserver, so admission is real, not simulated.
func TestMain(m *testing.M) {
	// TestMain can't call t.Skip, so this is the idiomatic stand-in: an
	// unset KUBEBUILDER_ASSETS means the environment simply isn't available
	// (a bare `go test./...` on a laptop, an IDE runner, a pre-commit
	// hook), which is a skip, not a failure. Once assets ARE present, any
	// failure to start is a real problem and stays a panic below.
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("skipping admission webhook tests: KUBEBUILDER_ASSETS is unset (run: make test-api)")
		os.Exit(0)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := quotav1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}

	vwc := vwcFromGeneratedBase(generatedBasePath())

	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			ValidatingWebhooks: []*admissionregistrationv1.ValidatingWebhookConfiguration{vwc},
		},
	}

	var err error
	cfg, err = testEnv.Start()
	if err != nil {
		panic("envtest failed to start (is KUBEBUILDER_ASSETS set? run: make test-api): " + err.Error())
	}

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}

	ctx, cancel = context.WithCancel(context.Background())

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    testEnv.WebhookInstallOptions.LocalServingHost,
			Port:    testEnv.WebhookInstallOptions.LocalServingPort,
			CertDir: testEnv.WebhookInstallOptions.LocalServingCertDir,
		}),
		LeaderElection: false,
		// "0" disables the metrics listener. This binary shares a process
		// (and, under `go test./...`, potentially a machine) with every
		// other package's envtest suite; a fixed port would collide.
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		panic(err)
	}

	// Both validators are registered exactly as cmd/controller/main.go
	// registers them -- ctrl.NewWebhookManagedBy against the real type,
	// so the SERVED path is derived from the GVK the same way production
	// derives it, and Reader is the manager's uncached APIReader (spec
	// uncached). Wrapping each in a call counter does not change that:
	// the wrapper delegates every call unconditionally: it exists purely
	// so admission_test.go can observe whether a given request ever
	// REACHED the validator at all, which "the request succeeded" cannot
	// distinguish for CREATE or UPDATE on LocalVolume: ValidateCreate is
	// unconditionally permissive and ValidateUpdate refuses exactly one
	// transition and allows every other update (see
	// internal/controller/webhook/localvolume.go), so a wrongly-scoped rule that
	// routed a CREATE, or a status-subresource UPDATE, through admission
	// would still "succeed" and a pass/fail assertion alone would never
	// catch it.
	localVolumeCalls = &countingValidator{inner: &localwebhook.LocalVolumeValidator{Reader: mgr.GetAPIReader()}}
	if err := ctrl.NewWebhookManagedBy(mgr, &quotav1alpha1.LocalVolume{}).
		WithCustomValidator(localVolumeCalls).
		Complete(); err != nil {
		panic(err)
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &quotav1alpha1.LocalVolumePool{}).
		WithCustomValidator(&localwebhook.PoolValidator{Reader: mgr.GetAPIReader()}).
		Complete(); err != nil {
		panic(err)
	}

	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic("manager exited: " + err.Error())
		}
	}()

	waitForWebhookServer(testEnv.WebhookInstallOptions.LocalServingHost, testEnv.WebhookInstallOptions.LocalServingPort)

	code := m.Run()

	cancel()
	if err := testEnv.Stop(); err != nil {
		panic(err)
	}
	os.Exit(code)
}
