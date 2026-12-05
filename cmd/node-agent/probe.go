// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/uubk/local-volume-csi/internal/node/hostroot"
	"github.com/uubk/local-volume-csi/internal/node/probe"
)

// runProbe is `node-agent probe`: lv-preflight runs it in a short-lived pod on
// each node before installation and reads the JSON report from its log.
func runProbe(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("node-agent probe", flag.ContinueOnError)
	opts := probe.Options{}
	fs.StringVar(&opts.NodeName, "node-name", os.Getenv("NODE_NAME"), "this node's name, copied into the report")
	fs.StringVar(&opts.HostRoot, "host-root", hostroot.Default, "where the host's root filesystem is mounted inside this container")
	fs.StringVar(&opts.MountInfo, "mountinfo", "/proc/1/mountinfo",
		"the host's mountinfo; /proc/1/mountinfo is the host init's view when the pod shares the host PID namespace")
	fs.Func("pool-path", "a host path to check as a pool root; repeatable", func(s string) error {
		if !strings.HasPrefix(s, "/") {
			return fmt.Errorf("%q is not an absolute path", s)
		}
		opts.PoolPaths = append(opts.PoolPaths, s)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := hostroot.Validate(opts.HostRoot); err != nil {
		return fmt.Errorf("--host-root: %w", err)
	}
	report, err := probe.Collect(opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}
