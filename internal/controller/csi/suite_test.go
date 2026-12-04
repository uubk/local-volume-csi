// SPDX-License-Identifier: Apache-2.0

package csi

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

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// This harness lives here rather than beside sanity_test.go because
// sanity_test.go is package csi_test -- a black-box consumer of the
// exported surface -- while envtest_test.go needs the unexported helpers (createRequest,
// testPool, testNode, testNodeStatus,...) that only compile in package
// csi.
var (
	testEnv     *envtest.Environment
	envCfg      *rest.Config
	envClient   client.Client
	envScheme   *runtime.Scheme
	envtestCtx  = context.Background()
	envtestLive bool
)

// TestMain starts a real apiserver when one is available. Every other
// test in this package (and in csi_test) runs either way; the
// envtest cases below skip without it.
func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("envtest cases will skip: KUBEBUILDER_ASSETS is unset (run: make test-api)")
		os.Exit(m.Run())
	}

	envScheme = runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(envScheme); err != nil {
		panic(err)
	}
	if err := v1alpha1.AddToScheme(envScheme); err != nil {
		panic(err)
	}

	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	envCfg, err = testEnv.Start()
	if err != nil {
		panic("envtest failed to start: " + err.Error())
	}

	envClient, err = client.New(envCfg, client.Options{Scheme: envScheme})
	if err != nil {
		panic(err)
	}
	envtestLive = true

	code := m.Run()

	if err := testEnv.Stop(); err != nil {
		panic(err)
	}
	os.Exit(code)
}

func requireEnvtest(t *testing.T) {
	t.Helper()
	if !envtestLive {
		t.Skip("KUBEBUILDER_ASSETS is unset; run: make test-api")
	}
}
