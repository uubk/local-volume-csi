// SPDX-License-Identifier: Apache-2.0

// Command controller runs the control-plane half of the local-volume CSI driver: the
// CSI Identity and Controller services, which translate the volume RPCs into
// LocalVolume CRs for the owning node's agent, and the admission webhook.
package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	// crmetrics is controller-runtime's package holding the shared
	// prometheus.Registerer/Gatherer (metrics.Registry) -- aliased so
	// its package name "metrics" does not collide with our own
	// internal/controller/metrics import two lines below.
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/controller/adoption"
	"github.com/uubk/local-volume-csi/internal/controller/csi"
	"github.com/uubk/local-volume-csi/internal/controller/exhaustion"
	"github.com/uubk/local-volume-csi/internal/controller/grow"
	"github.com/uubk/local-volume-csi/internal/controller/legacygc"
	burndown "github.com/uubk/local-volume-csi/internal/controller/metrics"
	"github.com/uubk/local-volume-csi/internal/controller/reaper"
	"github.com/uubk/local-volume-csi/internal/controller/retained"
	"github.com/uubk/local-volume-csi/internal/controller/swap"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"

	// The package this subsystem builds is ALSO called webhook, so it is
	// imported aliased -- localwebhook -- alongside controller-runtime's
	// pkg/webhook, whose Options type configures the server itself.
	localwebhook "github.com/uubk/local-volume-csi/internal/controller/webhook"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "controller: %v\n", err)
		os.Exit(1)
	}
}

// webhookWiring is what the deployment tells us about ourselves: the
// names the chart rendered, which the cache restrictions and the
// certificate's SANs are both derived from. The zero value means "no
// webhook", which is what keeps the existing tests' call sites honest.
type webhookWiring struct {
	Enabled    bool
	Options    webhook.Options
	Namespace  string
	ConfigName string
	SecretName string
}

// buildScheme registers every Kind this binary reads or writes through a client.
// Both the manager's client and run()'s direct pre-boot client are built from it, so
// a type registered for one is registered for both.
func buildScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntimeMust(clientgoscheme.AddToScheme(scheme))
	utilruntimeMust(v1alpha1.AddToScheme(scheme))
	return scheme
}

// managerOptions is extracted from run so the cache decisions can be asserted without
// standing up an apiserver. Excluding PVCs is what keeps a cluster-wide PVC informer
// out of the controller's memory, and it — like the two webhook cache restrictions
// below — is invisible in every functional test.
func managerOptions(metricsAddr, probeAddr string, leaderElection bool, wh webhookWiring) ctrl.Options {
	opts := ctrl.Options{
		Scheme: buildScheme(),

		// Governs reconcilers: two replicas both racing LocalVolume create/annotate
		// would be the same class of problem as two caBundle writers. The CSI socket is
		// served by every replica regardless, because each pod's sidecars elect
		// independently against the socket in their own pod.
		LeaderElection:   leaderElection,
		LeaderElectionID: "localvolume-controller.localvolume.k8s.maxf.dev",

		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,

		Client: client.Options{
			Cache: &client.CacheOptions{
				// One annotation read per CreateVolume is not worth an informer holding
				// every PVC in the cluster. Excluded here rather than left to a
				// convention, so a future cached Get cannot silently reintroduce it.
				DisableFor: []client.Object{&corev1.PersistentVolumeClaim{}},
			},
		},
	}

	if wh.Enabled {
		opts.WebhookServer = webhook.NewServer(wh.Options)
		opts.Cache.ByObject = map[client.Object]cache.ByObject{
			// The caBundle reconciler watches ONE cluster-scoped object.
			// Without this the manager holds an informer over every
			// ValidatingWebhookConfiguration in the cluster -- including
			// other operators' -- to watch one of them.
			&admissionv1.ValidatingWebhookConfiguration{}: {
				Field: fields.OneTermEqualSelector("metadata.name", wh.ConfigName),
			},
			// Same reasoning for the certificate Secret, and here it also
			// matters that a cluster-wide Secret informer is a genuine
			// security surface, not merely a memory cost.
			&corev1.Secret{}: {
				Namespaces: map[string]cache.Config{
					wh.Namespace: {FieldSelector: fields.OneTermEqualSelector("metadata.name", wh.SecretName)},
				},
			},
		}
	}

	return opts
}

// utilruntimeMust panics on error, which is acceptable only because both AddToScheme
// calls register compiled-in types that cannot fail at runtime: it is a static
// assertion about packages this binary was built against.
func utilruntimeMust(err error) {
	if err != nil {
		panic(err)
	}
}

func run() error {
	var (
		endpoint         = flag.String("csi-endpoint", "unix:///csi/csi.sock", "CSI gRPC endpoint served for the sidecars in this pod")
		metricsAddr      = flag.String("metrics-bind-address", ":8080", "address for the metrics endpoint")
		probeAddr        = flag.String("health-probe-bind-address", ":8081", "address for the health and readiness endpoints")
		leaderElection   = flag.Bool("leader-election", false, "elect a leader among controller replicas; governs reconcilers only, never the CSI socket")
		provisionTimeout = flag.Duration("provision-timeout", csi.DefaultProvisionTimeout, "how long CreateVolume waits for the node agent when the caller set no deadline")
		pollInterval     = flag.Duration("poll-interval", csi.DefaultPollInterval, "how often a convergence wait re-reads the LocalVolume from the cache")
		nodeStatusMaxAge = flag.Duration("node-status-max-age", csi.DefaultNodeStatusMaxAge, "how old LocalVolumeNode.status.observedAt may be before the node counts as not reporting")
		defaultSize      = flag.Int64("default-volume-size", csi.DefaultVolumeSize, "size used when CreateVolume receives no capacity_range; unreachable through Kubernetes")

		webhookEnabled    = flag.Bool("webhook-enabled", true, "serve the admission webhook; defaults on because a guard that defaults off is a guard nobody has. Disabling it drops the required-flag checks below, the certificate bootstrap, both validator registrations and the caBundle reconciler -- the CSI service still starts normally")
		webhookPort       = flag.Int("webhook-port", webhook.DefaultPort, "port the admission webhook server listens on")
		webhookService    = flag.String("webhook-service-name", "", "name of the Service fronting the admission webhook; its DNS names become the served certificate's SANs")
		webhookNamespace  = flag.String("webhook-namespace", "", "namespace of the webhook Service and its certificate Secret")
		webhookConfigName = flag.String("webhook-config-name", "", "name of the ValidatingWebhookConfiguration; this controller keeps its caBundle synced on the self-signed path (with --webhook-cert-dir set that sync is cainjector's job), and readiness reads the named configuration on BOTH paths, so the name is always required")
		webhookCertSecret = flag.String("webhook-cert-secret", "", "name of the Secret holding the self-signed webhook certificate; ignored when --webhook-cert-dir is set")
		webhookCertDir    = flag.String("webhook-cert-dir", "", "directory containing a cert-manager-issued certificate; when set, this controller neither mints nor renews its own certificate, and leaves caBundle to cainjector")
	)
	zapOpts := zap.Options{Development: false}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	// ctrl.SetupSignalHandler panics if called twice, and this process
	// needs the same cancellation in two places: mgr.Start, and the
	// readiness gate the Identity service consults. Take it once.
	signalCtx := ctrl.SetupSignalHandler()

	// Fail here rather than at the first RPC: an endpoint we cannot parse
	// is a flag typo, and discovering it when the first PVC is created is
	// strictly worse than discovering it at startup.
	if _, _, err := localcsi.ParseEndpoint(*endpoint); err != nil {
		return fmt.Errorf("--csi-endpoint: %w", err)
	}

	// The chart always renders these three: the Service and its namespace fix the
	// certificate's SANs, and the webhook configuration name is what the cache
	// restriction and the caBundle reconciler key on. A missing value is a chart/flag
	// mismatch, and failing fast beats minting a certificate against an empty name.
	if *webhookEnabled {
		if *webhookService == "" || *webhookNamespace == "" || *webhookConfigName == "" {
			return fmt.Errorf("--webhook-service-name, --webhook-namespace and --webhook-config-name are all required")
		}
		if *webhookCertDir == "" && *webhookCertSecret == "" {
			return fmt.Errorf("--webhook-cert-secret is required unless --webhook-cert-dir is set")
		}
	}

	cfg := ctrl.GetConfigOrDie()

	// These are declared at FUNCTION scope because the readiness check below closes over
	// servedBundle and dnsNames, and webhookWiring is built regardless of whether the
	// webhook is enabled. All four stay at their zero value when it is off.
	var (
		dnsNames     []string
		webhookOpts  webhook.Options
		caBundle     []byte
		servedBundle *localwebhook.CertBundle
	)

	if *webhookEnabled {
		// The webhook's DNS names are the Service's, and they must match
		// what the chart renders or the apiserver's hostname check fails
		// with an opaque x509 error on an unrelated kubectl command.
		dnsNames = []string{
			fmt.Sprintf("%s.%s.svc", *webhookService, *webhookNamespace),
			fmt.Sprintf("%s.%s.svc.cluster.local", *webhookService, *webhookNamespace),
		}

		webhookOpts = webhook.Options{Port: *webhookPort}

		if *webhookCertDir != "" {
			// cert-manager owns the certificate and cainjector owns caBundle. Leaving
			// GetCertificate unset is what hands the file to controller-runtime's
			// certwatcher, which hot-reloads renewals.
			webhookOpts.CertDir = *webhookCertDir
		} else {
			// A direct client: the manager's cache is not running yet, and this read has
			// to happen before the webhook server can serve. mgr.GetClient() before
			// mgr.Start() returns ErrCacheNotStarted, which is neither nil nor NotFound
			// and would kill the process at boot.
			direct, err := client.New(cfg, client.Options{Scheme: buildScheme()})
			if err != nil {
				return fmt.Errorf("building a direct client for the certificate bootstrap: %w", err)
			}
			servedBundle, err = localwebhook.EnsureCertSecret(signalCtx, direct,
				client.ObjectKey{Namespace: *webhookNamespace, Name: *webhookCertSecret},
				dnsNames, time.Now())
			if err != nil {
				return fmt.Errorf("bootstrapping the webhook certificate: %w", err)
			}
			served, err := servedBundle.TLSCertificate()
			if err != nil {
				return err
			}
			// Publish the CA for the same bundle this replica serves.
			caBundle = servedBundle.CAPEM
			webhookOpts.TLSOpts = append(webhookOpts.TLSOpts, func(c *tls.Config) {
				c.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return served, nil }
			})
		}
	}

	mgr, err := ctrl.NewManager(cfg, managerOptions(*metricsAddr, *probeAddr, *leaderElection, webhookWiring{
		Enabled:    *webhookEnabled,
		Options:    webhookOpts,
		Namespace:  *webhookNamespace,
		ConfigName: *webhookConfigName,
		SecretName: *webhookCertSecret,
	}))
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	service := &csi.Controller{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		DefaultVolumeSize: *defaultSize,
		ProvisionTimeout:  *provisionTimeout,
		PollInterval:      *pollInterval,
		NodeStatusMaxAge:  *nodeStatusMaxAge,
	}

	// The plugin answers Probe with FailedPrecondition until its caches have synced,
	// rather than serving CreateVolume against an empty pool list and reporting
	// PoolNotFound for every volume.
	cacheSynced := func() error {
		if !mgr.GetCache().WaitForCacheSync(signalCtx) {
			return errors.New("informer caches have not synced")
		}
		return nil
	}

	if err := mgr.Add(&localcsi.Server{
		Endpoint: *endpoint,
		Identity: &localcsi.IdentityService{
			Capabilities: localcsi.ControllerPluginCapabilities(),
			Ready:        cacheSynced,
		},
		Controller: service,
	}); err != nil {
		return fmt.Errorf("registering the CSI server: %w", err)
	}

	if *webhookEnabled {
		// NewWebhookManagedBy in this controller-runtime version is generic and takes the
		// object directly; WithValidator is generic over admission.Validator[T], while our
		// validators implement the older CustomValidator, so the deprecated
		// WithCustomValidator is the one that accepts them.
		if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha1.LocalVolume{}).
			WithCustomValidator(&localwebhook.LocalVolumeValidator{Reader: mgr.GetAPIReader()}).
			Complete(); err != nil {
			return fmt.Errorf("registering the LocalVolume webhook: %w", err)
		}
		if err := ctrl.NewWebhookManagedBy(mgr, &v1alpha1.LocalVolumePool{}).
			WithCustomValidator(&localwebhook.PoolValidator{Reader: mgr.GetAPIReader()}).
			Complete(); err != nil {
			return fmt.Errorf("registering the LocalVolumePool webhook: %w", err)
		}
	}

	// Only on the self-signed path: cert-manager's cainjector owns the field otherwise,
	// and two writers would fight over it. caBundle is also nil whenever the webhook is
	// disabled, so this reconciler is never registered then.
	if caBundle != nil {
		if err := (&localwebhook.CABundleReconciler{
			Client: mgr.GetClient(), ConfigName: *webhookConfigName, CA: caBundle,
		}).SetupWithManager(mgr); err != nil {
			return fmt.Errorf("registering the caBundle reconciler: %w", err)
		}
	}

	// The PV watch starts at boot, so readiness waits for the cluster-wide list to sync.
	if err := (&adoption.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("localvolume-adoption"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the adoption reconciler: %w", err)
	}

	// Grow filters events rather than the shared cache: CSI reads unlabeled volumes too.
	if err := (&grow.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("localvolume-grow"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the GrowToActual reconciler: %w", err)
	}

	// Legacy GC and adoption share the PV informer; both are triggered by annotations.
	if err := (&legacygc.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("localvolume-legacygc"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the legacy GC reconciler: %w", err)
	}

	crmetrics.Registry.MustRegister(&legacygc.Collector{Reader: mgr.GetClient()})

	if err := (&swap.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("localvolume-swap"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the swap reconciler: %w", err)
	}
	crmetrics.Registry.MustRegister(&swap.Collector{Reader: mgr.GetClient(), APIReader: mgr.GetAPIReader()})

	if err := (&retained.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("localvolume-retained"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the retained-volume reconciler: %w", err)
	}

	// An orphan has no node agent to report its phase, so the reaper writes it.
	if err := (&reaper.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("localvolume-reaper"),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the orphan reaper: %w", err)
	}

	// LocalVolumeNode status updates drive exhaustion checks without a separate timer.
	if err := (&exhaustion.Reconciler{
		Client:           mgr.GetClient(),
		APIReader:        mgr.GetAPIReader(),
		Recorder:         mgr.GetEventRecorderFor("localvolume-exhaustion"),
		NodeStatusMaxAge: *nodeStatusMaxAge,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("registering the exhaustion reconciler: %w", err)
	}

	crmetrics.Registry.MustRegister(&burndown.Collector{Reader: mgr.GetClient()})

	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	readyzLog := mgr.GetLogger().WithName("readyz")
	var gate *localwebhook.ReadinessGate
	if *webhookEnabled {
		gate = &localwebhook.ReadinessGate{
			Log:        readyzLog,
			Reader:     mgr.GetAPIReader(),
			ConfigName: *webhookConfigName,
			// dnsNames[0] is <service>.<namespace>.svc -- the name the apiserver
			// actually dials. See where dnsNames is built above.
			DNSName: dnsNames[0],
		}
		if servedBundle != nil {
			gate.Leaf = func() ([]byte, error) { return servedBundle.CertPEM, nil }
		} else {
			gate.Leaf = localwebhook.ServedLeafFromDir(*webhookCertDir)
		}
	}

	// healthz withholds the cause in its response and logs it at V(1).
	// Log failed checks at Info so operators can diagnose a stalled rollout.
	if err := mgr.AddReadyzCheck("informers-cert-and-cabundle", func(req *http.Request) error {
		if !mgr.GetCache().WaitForCacheSync(req.Context()) {
			readyzLog.Info("not ready: the informer caches have not synced")
			return errors.New("informer caches have not synced")
		}
		// servedBundle is an in-memory snapshot, so this inspects what
		// is actually being served -- editing or deleting the Secret
		// changes neither. See the note above for what the check can and
		// cannot buy.
		if servedBundle != nil {
			if err := servedBundle.Valid(dnsNames, time.Now()); err != nil {
				readyzLog.Info("not ready: the certificate this replica serves is not usable",
					"reason", err.Error())
				return fmt.Errorf("webhook certificate is not usable: %w", err)
			}
		}
		if gate != nil {
			if err := gate.Check(req.Context()); err != nil {
				readyzLog.Info("not ready: the apiserver cannot call this replica's webhook yet",
					"reason", err.Error())
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	return mgr.Start(signalCtx)
}
