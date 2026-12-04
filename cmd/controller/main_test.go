// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// A cached PVC read would start a cluster-wide PersistentVolumeClaim
// informer -- every PVC in the cluster held in memory -- to serve one
// annotation lookup per CreateVolume.
func TestManagerOptionsExcludePVCsFromTheCache(t *testing.T) {
	opts := managerOptions(":8080", ":8081", false, webhookWiring{})

	if opts.Client.Cache == nil {
		t.Fatal("no client cache options; PVCs would be cached")
	}
	var disabled []string
	for _, obj := range opts.Client.Cache.DisableFor {
		disabled = append(disabled, objectKind(t, obj))
	}
	if len(disabled) != 1 || disabled[0] != "PersistentVolumeClaim" {
		t.Fatalf("cache DisableFor = %v, want exactly [PersistentVolumeClaim]", disabled)
	}
}

// The CRDs and Nodes MUST stay cached: CreateVolume reads a pool and a
// Node on every call, and the convergence waits poll a LocalVolume every
// pollInterval. Uncached, that would be an apiserver round-trip every
// 100ms per in-flight volume.
func TestManagerOptionsCacheTheObjectsTheHotPathsRead(t *testing.T) {
	opts := managerOptions(":8080", ":8081", false, webhookWiring{})

	for _, obj := range []client.Object{
		&v1alpha1.LocalVolume{},
		&v1alpha1.LocalVolumePool{},
		&v1alpha1.LocalVolumeNode{},
		&corev1.Node{},
	} {
		for _, off := range opts.Client.Cache.DisableFor {
			if objectKind(t, off) == objectKind(t, obj) {
				t.Fatalf("%s is excluded from the cache but is read on the hot path",
					objectKind(t, obj))
			}
		}
	}
}

// The socket must be served by every replica, so
// leader election is a flag rather than a constant -- but it must default
// off until this subsystem actually has a reconciler to elect for.
func TestManagerOptionsPassLeaderElectionThrough(t *testing.T) {
	if managerOptions(":8080", ":8081", false, webhookWiring{}).LeaderElection {
		t.Fatal("leader election was enabled when the flag said false")
	}
	on := managerOptions(":8080", ":8081", true, webhookWiring{})
	if !on.LeaderElection {
		t.Fatal("leader election was disabled when the flag said true")
	}
	if on.LeaderElectionID == "" {
		t.Fatal("leader election is enabled with no election ID; both replicas would elect separately")
	}
}

// When the webhook is disabled (the zero value, which is what every test
// above passes), the manager must not carry a webhook server or the two
// cache restrictions below -- those restrictions name a ConfigName and
// SecretName that do not exist in the zero value, and applying them
// anyway would field-restrict the cache to objects that were never
// configured.
func TestManagerOptionsDisableWebhookByDefault(t *testing.T) {
	opts := managerOptions(":8080", ":8081", false, webhookWiring{})

	if opts.WebhookServer != nil {
		t.Fatal("a webhook server was configured even though webhookWiring was the zero value")
	}
	if len(opts.Cache.ByObject) != 0 {
		t.Fatalf("cache.ByObject = %v, want none; nothing should restrict a cache for an unconfigured webhook", opts.Cache.ByObject)
	}
}

// A cluster-wide informer over every ValidatingWebhookConfiguration to
// watch one of them is invisible in every functional test -- the
// reconciler behaves identically either way -- so it is asserted here.
func TestManagerOptionsRestrictTheWebhookConfigurationCache(t *testing.T) {
	opts := managerOptions(":8080", ":8081", true, webhookWiring{
		Enabled: true, Options: webhook.Options{Port: 9443},
		Namespace: "kube-system", ConfigName: "local-volume-csi",
		SecretName: "local-volume-csi-webhook-cert",
	})

	var (
		byObject cache.ByObject
		found    bool
	)
	for obj, cfg := range opts.Cache.ByObject {
		if _, ok := obj.(*admissionv1.ValidatingWebhookConfiguration); ok {
			byObject, found = cfg, true
		}
	}
	if !found {
		t.Fatal("no cache restriction for ValidatingWebhookConfiguration; the manager would watch every one in the cluster")
	}
	if byObject.Field == nil || !strings.Contains(byObject.Field.String(), "local-volume-csi") {
		t.Errorf("the restriction does not select our configuration by name: %v", byObject.Field)
	}

	// Asserts ByObject holds EXACTLY these two
	// keys, not merely that ValidatingWebhookConfiguration is one of
	// them. Without this, a future ByObject entry added inside the
	// `if wh.Enabled` block -- for instance
	// &v1alpha1.LocalVolume{}: {Label:...}, which would silently break
	// internal/controller/csi's cached LocalVolume reads cluster-wide --
	// would pass this whole suite: the two
	// existing tests each look for their own object and stop, and
	// TestManagerOptionsDisableWebhookByDefault only ever asserts
	// len(ByObject) == 0 in the webhook-OFF configuration, which this
	// entry (webhook ON) never runs under.
	if len(opts.Cache.ByObject) != 2 {
		t.Fatalf("cache.ByObject has %d entries, want exactly 2 (ValidatingWebhookConfiguration "+
			"and Secret): %v -- an unexpected third entry here is exactly how a future cache "+
			"narrowing on LocalVolume would sneak past this suite undetected", len(opts.Cache.ByObject), opts.Cache.ByObject)
	}

	// The positive half of TestManagerOptionsDisableWebhookByDefault,
	// which had no counterpart until recently:
	// that test proves the server is absent when the wiring is the zero
	// value, and nothing proved it is PRESENT when the wiring says
	// Enabled. Without opts.WebhookServer the manager registers the two
	// validators against nothing, the pod serves no TLS, and every
	// admission call fails at connect -- with failurePolicy: Fail, that
	// is every write to our CRDs denied, while both cache restrictions
	// asserted above are still perfectly in place.
	if opts.WebhookServer == nil {
		t.Error("webhookWiring.Enabled was true but no webhook server was configured; the " +
			"validators would be registered against nothing and the pod would serve no TLS")
	}
}

// Same reasoning as above, for the certificate Secret -- and it is the
// one decision that also guards against a real footgun: webhookWiring's
// SecretName and ConfigName are adjacent same-typed fields, and a caller
// that swapped them would still compile, render, and install. Asserting
// the Secret restriction names the SECRET rather than the config (and, in
// the other test above, vice versa) is what would catch that swap.
func TestManagerOptionsRestrictTheWebhookCertSecretCache(t *testing.T) {
	opts := managerOptions(":8080", ":8081", true, webhookWiring{
		Enabled: true, Options: webhook.Options{Port: 9443},
		Namespace: "kube-system", ConfigName: "local-volume-csi",
		SecretName: "local-volume-csi-webhook-cert",
	})

	var (
		byObject cache.ByObject
		found    bool
	)
	for obj, cfg := range opts.Cache.ByObject {
		if _, ok := obj.(*corev1.Secret); ok {
			byObject, found = cfg, true
		}
	}
	if !found {
		t.Fatal("no cache restriction for Secret; the manager would watch every secret in the cluster")
	}
	nsConfig, ok := byObject.Namespaces["kube-system"]
	if !ok {
		t.Fatalf("no namespace restriction for %q: %v", "kube-system", byObject.Namespaces)
	}
	want := "local-volume-csi-webhook-cert"
	if nsConfig.FieldSelector == nil || nsConfig.FieldSelector.String() != "metadata.name="+want {
		t.Errorf("the restriction does not select our cert secret by name alone: %v", nsConfig.FieldSelector)
	}
}

func objectKind(t *testing.T, obj client.Object) string {
	t.Helper()
	switch obj.(type) {
	case *corev1.PersistentVolumeClaim:
		return "PersistentVolumeClaim"
	case *corev1.Node:
		return "Node"
	case *v1alpha1.LocalVolume:
		return "LocalVolume"
	case *v1alpha1.LocalVolumePool:
		return "LocalVolumePool"
	case *v1alpha1.LocalVolumeNode:
		return "LocalVolumeNode"
	default:
		t.Fatalf("unrecognised object %T; extend objectKind", obj)
		return ""
	}
}
