// SPDX-License-Identifier: Apache-2.0

// Package csi holds the transport and identity halves of the CSI driver:
// the pieces the controller service and the node service
// need identically. It deliberately contains no volume
// logic of its own.
package csi

// DriverName is the CSI driver name. It must be a DNS subdomain, which is
// why the legacy provisioner name `rancher.io/local-path` could not be
// kept — CSI driver names cannot contain '/'.
const DriverName = "localvolume.k8s.maxf.dev"

// Version is reported by GetPluginInfo. It is a var rather than a const
// so a release build can stamp it with
// -ldflags "-X github.com/uubk/local-volume-csi/internal/csi.Version=v1.2.3".
var Version = "v0.0.0-dev"
