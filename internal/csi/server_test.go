// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// The socket must be served by EVERY replica: each pod's
// external-provisioner sidecar dials the socket in its own pod, and runs
// its own independent leader election. A leader-elected
// server would leave the follower's sidecar with a silent socket the
// moment it won that election.
var _ manager.LeaderElectionRunnable = (*Server)(nil)

func TestServerDoesNotNeedLeaderElection(t *testing.T) {
	if (&Server{}).NeedLeaderElection() {
		t.Fatal("the CSI socket must be served by every replica")
	}
}

func TestServerServesIdentityAndStopsOnCancel(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "csi.sock")
	srv := &Server{
		Endpoint: "unix://" + sock,
		Identity: &IdentityService{Capabilities: ControllerPluginCapabilities()},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	conn := dialWhenReady(t, sock)
	t.Cleanup(func() { _ = conn.Close() })

	info, err := csispec.NewIdentityClient(conn).GetPluginInfo(
		context.Background(), &csispec.GetPluginInfoRequest{})
	if err != nil {
		t.Fatalf("GetPluginInfo over the served socket: %v", err)
	}
	if info.GetName() != DriverName {
		t.Fatalf("name = %q, want %q", info.GetName(), DriverName)
	}

	// The wrong implementation this pins is one that calls grpc.Serve and
	// never watches ctx: Start would block past cancellation and the
	// manager would hang on shutdown. Without the timeout the test would
	// hang rather than fail, so the difference must be made observable.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned %v after cancellation, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return within 10s of context cancellation")
	}
}

// shortTempDir is t.TempDir() with the test's name left out of the path.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lvcsi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func dialWhenReady(t *testing.T, sock string) *grpc.ClientConn {
	t.Helper()

	conn, err := grpc.NewClient("unix://"+sock,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dialling %s: %v", sock, err)
	}

	// grpc.NewClient connects lazily, so a bare NewClient would succeed
	// even against a socket nothing is serving and the failure would
	// surface as a confusing RPC error. Drive the connection instead.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn.Connect()
	for conn.GetState().String() != "READY" {
		if !conn.WaitForStateChange(ctx, conn.GetState()) {
			_ = conn.Close()
			t.Fatalf("connection to %s never became READY (last state %s)", sock, conn.GetState())
		}
	}
	return conn
}
