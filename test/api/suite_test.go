// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	quotav1alpha1 "github.com/uubk/local-volume-csi/api/v1alpha1"
)

var (
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
	ctx       = context.Background()
)

// TestMain starts a real API server with our CRDs installed. Rejection tests
// are the point of this package, so a fake client would prove nothing —
// CEL rules are evaluated by the apiserver and nowhere else.
func TestMain(m *testing.M) {
	// TestMain can't call t.Skip, so this is the idiomatic stand-in: an
	// unset KUBEBUILDER_ASSETS means the environment simply isn't available
	// (a bare `go test./...` on a laptop, an IDE runner, a pre-commit
	// hook), which is a skip, not a failure. Once assets ARE present, any
	// failure to start is a real problem and stays a panic below.
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("skipping API validation tests: KUBEBUILDER_ASSETS is unset (run: make test-api)")
		os.Exit(0)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := quotav1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}

	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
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

	code := m.Run()

	if err := testEnv.Stop(); err != nil {
		panic(err)
	}
	os.Exit(code)
}

func TestSchemeRegistersGroupVersion(t *testing.T) {
	if got, want := quotav1alpha1.GroupVersion.Group, "localvolume.k8s.maxf.dev"; got != want {
		t.Errorf("group = %q, want %q", got, want)
	}
	if got, want := quotav1alpha1.GroupVersion.Version, "v1alpha1"; got != want {
		t.Errorf("version = %q, want %q", got, want)
	}
}
