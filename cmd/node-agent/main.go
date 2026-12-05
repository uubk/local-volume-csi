// SPDX-License-Identifier: Apache-2.0

// Command node-agent runs the per-node half of the local-volume CSI
// driver. It publishes this node's capacity and refuses to report itself
// ready when a pool cannot back volumes.
package main

import (
	"flag"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/linux/mount"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/node/csi"
	"github.com/uubk/local-volume-csi/internal/node/hostroot"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		if err := runProbe(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "node-agent probe: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "node-agent: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		nodeName              = flag.String("node-name", os.Getenv("NODE_NAME"), "this node's Kubernetes object name; defaults to $NODE_NAME, set from the downward API")
		resyncPeriod          = flag.Duration("resync-period", agent.DefaultResyncPeriod, "how often to re-read pool capacity")
		duplicateScanInterval = flag.Duration("duplicate-scan-interval", agent.DefaultDuplicateScanInterval, "how often to re-check for a duplicate node identity via an uncached cluster-wide List")
		volumeResync          = flag.Duration("volume-resync-period", agent.DefaultResyncPeriod, "how often to re-read each volume's usage")
		probeAddr             = flag.String("health-probe-bind-address", ":8081", "address for the health and readiness endpoints")
		metricsAddr           = flag.String("metrics-bind-address", ":8080", "address for the metrics endpoint")
		projectsPath          = flag.String("projects-path", volumefs.DefaultProjectsPath, "where to project allocations for xfs_quota to read")
		projidPath            = flag.String("projid-path", volumefs.DefaultProjidPath, "where to project allocation names for xfs_quota to read")
		hostRoot              = flag.String("host-root", hostroot.Default,
			"where the host's root filesystem is mounted inside this container; every LocalVolumePool and LocalVolume path is resolved under it, and \"/\" means the agent runs on the host itself")
		csiEndpoint = flag.String("csi-endpoint", "unix:///csi/csi.sock",
			"where to serve the CSI Node service; csi-node-driver-registrar reports this path to kubelet")
	)
	zapOpts := zap.Options{Development: false}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	if *nodeName == "" {
		return fmt.Errorf("--node-name is empty and $NODE_NAME is unset; " +
			"set it from the downward API (fieldRef: spec.nodeName)")
	}
	// A relative root would resolve every pool path against the working
	// directory and report PoolPathMissing for all of them; refuse it here.
	if err := hostroot.Validate(*hostRoot); err != nil {
		return fmt.Errorf("--host-root: %w", err)
	}

	// Fail here rather than at the first reconcile: a node agent that
	// cannot perform quota operations has nothing useful to do, and the
	// error names the platform problem directly.
	fs, err := agent.NewPoolFilesystem()
	if err != nil {
		return fmt.Errorf("initialising filesystem access: %w", err)
	}

	// Fail here rather than at the first reconcile, for the same reason
	// the pool seam does: an agent that cannot perform quota operations
	// has nothing useful to do, and the error names the platform problem
	// directly.
	volumeFS, err := agent.NewVolumeFilesystem()
	if err != nil {
		return fmt.Errorf("initialising volume quota access: %w", err)
	}

	mounter, err := mount.NewMounter()
	if err != nil {
		return fmt.Errorf("initialising mount access: %w", err)
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,

		// No leader election. Every agent owns exactly one object — its
		// own node's — so there is nothing to contend for, and electing a
		// leader across a DaemonSet would leave most nodes unpublished.
		LeaderElection: false,

		Metrics:                metricsserver.Options{BindAddress: *metricsAddr},
		HealthProbeBindAddress: *probeAddr,

		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				// Cache only our own Node. A DaemonSet pod caching every
				// Node in the cluster costs memory on every node for data
				// it never reads.
				&corev1.Node{}: {
					Field: fields.OneTermEqualSelector("metadata.name", *nodeName),
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	reconciler := &agent.NodeReconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Scheme:                mgr.GetScheme(),
		FS:                    fs,
		NodeName:              *nodeName,
		HostRoot:              *hostRoot,
		ResyncPeriod:          *resyncPeriod,
		DuplicateScanInterval: *duplicateScanInterval,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up reconciler: %w", err)
	}

	volumeReconciler := &agent.VolumeReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorderFor("local-volume-node-agent"),
		FS:        volumeFS,
		PoolFS:    fs,
		Projection: &agent.ProjectionSyncer{
			ProjectsPath: *projectsPath,
			ProjidPath:   *projidPath,
		},
		NodeName:     *nodeName,
		HostRoot:     *hostRoot,
		ResyncPeriod: *volumeResync,
	}
	if err := volumeReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up the volume reconciler: %w", err)
	}

	// The CSI Node service shares the manager's lifecycle and is not
	// leader-elected: every node serves its own socket, and there is
	// nothing to contend for (internal/csi.Server.NeedLeaderElection).
	if err := mgr.Add(nodeCSIServer(*csiEndpoint, mgr.GetClient(), mgr.GetAPIReader(),
		mounter, volumeFS, *nodeName, *hostRoot, reconciler)); err != nil {
		return fmt.Errorf("adding the CSI node service: %w", err)
	}

	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	// Readiness tracks whether this node can actually serve volumes, so a
	// misconfigured node shows 0/1 Running rather than crash-looping.
	if err := mgr.AddReadyzCheck("pools", reconciler.ReadyCheck); err != nil {
		return err
	}

	return mgr.Start(ctrl.SetupSignalHandler())
}

// nodeCSIServer builds the CSI server this agent registers on its own
// socket. Extracted from run so the wiring decisions here can be
// asserted without standing up a manager or an apiserver — they are
// decisions worth asserting, and both are invisible in every functional
// test: swapping NodePluginCapabilities() for
// ControllerPluginCapabilities() still type-checks (both return
// []*csispec.PluginCapability) and still builds, and nothing elsewhere
// in the suite exercises this socket over gRPC to catch it wrong.
func nodeCSIServer(
	endpoint string,
	nodeClient client.Client,
	apiReader client.Reader,
	mounter mount.Mounter,
	volumeFS agent.VolumeFilesystem,
	nodeName string,
	hostRoot string,
	reconciler *agent.NodeReconciler,
) *localcsi.Server {
	return &localcsi.Server{
		Endpoint: endpoint,
		Identity: &localcsi.IdentityService{
			Capabilities: localcsi.NodePluginCapabilities(),
			Ready:        probeReadiness(reconciler),
		},
		Node: &csi.Node{
			Client:    nodeClient,
			APIReader: apiReader,
			Mounter:   mounter,
			FS:        volumeFS,
			NodeName:  nodeName,
			HostRoot:  hostRoot,
		},
	}
}

// probeReadiness adapts the reconciler's readiness verdict to the CSI
// Identity service's Probe.
func probeReadiness(r *agent.NodeReconciler) func() error {
	return func() error { return r.ReadyCheck(nil) }
}
