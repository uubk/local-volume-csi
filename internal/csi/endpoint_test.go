// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		name        string
		endpoint    string
		wantNetwork string
		wantAddr    string
		wantErr     bool
	}{
		{name: "unix absolute", endpoint: "unix:///csi/csi.sock", wantNetwork: "unix", wantAddr: "/csi/csi.sock"},
		{name: "unix two slashes", endpoint: "unix://csi.sock", wantNetwork: "unix", wantAddr: "csi.sock"},
		{name: "tcp", endpoint: "tcp://127.0.0.1:9000", wantNetwork: "tcp", wantAddr: "127.0.0.1:9000"},
		{name: "uppercase scheme", endpoint: "UNIX:///csi/csi.sock", wantNetwork: "unix", wantAddr: "/csi/csi.sock"},

		// A bare path has no scheme. Accepting it would mean guessing,
		// and the guess is wrong for anyone who meant tcp.
		{name: "bare path", endpoint: "/csi/csi.sock", wantErr: true},
		{name: "empty", endpoint: "", wantErr: true},
		// The wrong implementation this row exists for: a
		// strings.TrimPrefix(endpoint, "unix://") with no scheme check
		// returns ("unix", "http://example") here instead of an error.
		{name: "unsupported scheme", endpoint: "http://example", wantErr: true},
		{name: "scheme with no address", endpoint: "unix://", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			network, addr, err := ParseEndpoint(tc.endpoint)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseEndpoint(%q) = (%q, %q, nil), want an error", tc.endpoint, network, addr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseEndpoint(%q): %v", tc.endpoint, err)
			}
			if network != tc.wantNetwork || addr != tc.wantAddr {
				t.Fatalf("ParseEndpoint(%q) = (%q, %q), want (%q, %q)",
					tc.endpoint, network, addr, tc.wantNetwork, tc.wantAddr)
			}
		})
	}
}

func TestListenRemovesAStaleSocketButNotAFile(t *testing.T) {
	dir := shortTempDir(t)

	// A stale socket is what a SIGKILLed pod leaves behind, and refusing
	// to remove it would make every restart fail with EADDRINUSE.
	sockPath := filepath.Join(dir, "stale.sock")
	stale, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	// SetUnlinkOnClose(false) is what makes this test possible at all.
	// Go's UnixListener unlinks the socket on Close by default, so a
	// plain Close() would leave nothing behind and the assertion below
	// would be testing an empty directory.
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("precondition: the stale socket inode should still exist: %v", err)
	}

	lis, err := Listen("unix://" + sockPath)
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	// A regular file at the endpoint path is not our debris. Removing it
	// would be a root process deleting an operator's file because of a
	// typo in a flag.
	filePath := filepath.Join(dir, "not-a-socket")
	if err := os.WriteFile(filePath, []byte("important"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen("unix://" + filePath); err == nil {
		t.Fatal("Listen over a regular file succeeded; it must refuse rather than unlink it")
	}
	body, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("the regular file was removed: %v", err)
	}
	if string(body) != "important" {
		t.Fatalf("the regular file was overwritten: %q", body)
	}
}
