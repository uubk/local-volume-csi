// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"fmt"
	"net"
	"os"
	"strings"
)

// ParseEndpoint splits a CSI endpoint into a net.Listen network and
// address.
func ParseEndpoint(endpoint string) (string, string, error) {
	scheme, addr, found := strings.Cut(endpoint, "://")
	if !found {
		return "", "", fmt.Errorf(
			"endpoint %q has no scheme; use unix:///path/to/csi.sock or tcp://host:port", endpoint)
	}
	if addr == "" {
		return "", "", fmt.Errorf("endpoint %q names a scheme but no address", endpoint)
	}

	switch network := strings.ToLower(scheme); network {
	case "unix", "tcp":
		return network, addr, nil
	default:
		return "", "", fmt.Errorf("endpoint %q uses unsupported scheme %q; only unix and tcp are supported",
			endpoint, scheme)
	}
}

// Listen opens the endpoint's listener.
func Listen(endpoint string) (net.Listener, error) {
	network, addr, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}

	if network == "unix" {
		switch info, err := os.Stat(addr); {
		case err == nil && info.Mode()&os.ModeSocket == 0:
			return nil, fmt.Errorf(
				"endpoint path %s already exists and is not a socket (mode %s); "+
					"refusing to remove it", addr, info.Mode())
		case err == nil:
			if err := os.Remove(addr); err != nil {
				return nil, fmt.Errorf("removing stale socket %s: %w", addr, err)
			}
		case !os.IsNotExist(err):
			return nil, fmt.Errorf("inspecting endpoint path %s: %w", addr, err)
		}
	}

	lis, err := net.Listen(network, addr)
	if err != nil {
		return nil, fmt.Errorf("listening on %s://%s: %w", network, addr, err)
	}
	return lis, nil
}
