// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// certManagerPath is the THIRD generated render: default values plus
// webhook.certManager.enabled=true, the only render through which the Issuer,
// Certificate, inject-ca-from annotation and --webhook-cert-dir flag are reachable.
var certManagerPath = filepath.Join("testdata", "cert-manager.yaml")

// loadCertManager parses the cert-manager render through the same
// decoder loadBase and loadAllEnabled use -- see loadObjects' comment
// for why utilyaml.NewYAMLToJSONDecoder is not used directly.
func loadCertManager(t *testing.T) map[string]map[string]any {
	t.Helper()
	return loadObjects(t, certManagerPath)
}

// adoptionTransitionEntry is the permanent webhook entry refusing CREATE as well as
// UPDATE of an Adopted+Enforce LocalVolume.
const adoptionTransitionEntry = "localvolumes-adoption.localvolume.k8s.maxf.dev"

// webhookEntries returns the three webhooks[] entries of the
// ValidatingWebhookConfiguration, indexed by name, failing the test if
// there are not exactly three.
func webhookEntries(t *testing.T, vwc map[string]any) map[string]map[string]any {
	t.Helper()

	raw, found, err := unstructured.NestedSlice(vwc, "webhooks")
	if err != nil || !found {
		t.Fatalf("webhooks: found=%v err=%v", found, err)
	}
	if len(raw) != 3 {
		t.Fatalf("ValidatingWebhookConfiguration has %d webhook entries, want exactly 3: %v", len(raw), raw)
	}

	out := map[string]map[string]any{}
	for _, entry := range raw {
		webhook, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("webhook entry is %T, not a map", entry)
		}
		name, _, _ := unstructured.NestedString(webhook, "name")
		if name == "" {
			t.Fatalf("webhook entry has no name: %v", webhook)
		}
		out[name] = webhook
	}
	return out
}

// TestValidatingWebhookConfigurationHasExactlyThreeEntries pins the shape
// the envtest suite parses: one entry per validated Kind, named for it -- plus the
// permanent adoption transition entry.
func TestValidatingWebhookConfigurationHasExactlyThreeEntries(t *testing.T) {
	vwc := object(t, loadBase(t), "ValidatingWebhookConfiguration/local-volume-csi")
	entries := webhookEntries(t, vwc)

	for _, name := range []string{
		"localvolumes.localvolume.k8s.maxf.dev",
		"localvolumepools.localvolume.k8s.maxf.dev",
		adoptionTransitionEntry,
	} {
		if _, ok := entries[name]; !ok {
			var have []string
			for k := range entries {
				have = append(have, k)
			}
			t.Errorf("no webhook entry named %q; have %v", name, have)
		}
	}
}

// wantFailurePolicy is the per-entry expectation, written out entry by
// entry because failurePolicy is the ONE safety field the entries no
// longer share.
var wantFailurePolicy = map[string]string{
	"localvolumes.localvolume.k8s.maxf.dev":     "Fail",
	"localvolumepools.localvolume.k8s.maxf.dev": "Fail",
	adoptionTransitionEntry:                     "Ignore",
}

// Pins the five fields that are NOT values. A webhook that cannot declare its own
// review version or side effects is rejected at admission-config load time, which is a
// worse failure than a wrong chart value: it takes the OTHER validators down too.
func TestEveryWebhookEntryCarriesTheSafetyFields(t *testing.T) {
	vwc := object(t, loadBase(t), "ValidatingWebhookConfiguration/local-volume-csi")
	entries := webhookEntries(t, vwc)

	for name, entry := range entries {
		want, known := wantFailurePolicy[name]
		if !known {
			t.Errorf("webhook entry %q has no reviewed failurePolicy expectation; add one to "+
				"wantFailurePolicy rather than letting a new entry pick its own", name)
			continue
		}
		failurePolicy, _, _ := unstructured.NestedString(entry, "failurePolicy")
		if failurePolicy != want {
			t.Errorf("%s: failurePolicy = %q, want %q", name, failurePolicy, want)
		}

		sideEffects, _, _ := unstructured.NestedString(entry, "sideEffects")
		if sideEffects != "None" {
			t.Errorf("%s: sideEffects = %q, want None", name, sideEffects)
		}

		versions, _, _ := unstructured.NestedStringSlice(entry, "admissionReviewVersions")
		if !slices.Equal(versions, []string{"v1"}) {
			t.Errorf("%s: admissionReviewVersions = %v, want [v1]", name, versions)
		}

		matchPolicy, _, _ := unstructured.NestedString(entry, "matchPolicy")
		if matchPolicy != "Equivalent" {
			t.Errorf("%s: matchPolicy = %q, want Equivalent; Exact stops matching a request that "+
				"arrives under a different API version of our own group, which is a guard that "+
				"silently stops firing on the upgrade that adds one", name, matchPolicy)
		}

		timeout, _, _ := unstructured.NestedInt64(entry, "timeoutSeconds")
		if timeout != 10 {
			t.Errorf("%s: timeoutSeconds = %d, want 10; the pool DELETE guard's unbounded List is "+
				"measured against this bound (internal/controller/webhook/localvolumepool.go)", name, timeout)
		}
	}
}

// The caBundle field must be ABSENT, not present-and-empty, because only absence keeps
// helm's three-way merge from touching what the controller's reconciler writes.
// NestedFieldNoCopy is what distinguishes the two, where NestedString alone could not
// tell `rendered as ""` from "never rendered".
func TestNoWebhookEntryCarriesACABundle(t *testing.T) {
	vwc := object(t, loadBase(t), "ValidatingWebhookConfiguration/local-volume-csi")
	entries := webhookEntries(t, vwc)

	for name, entry := range entries {
		_, found, err := unstructured.NestedFieldNoCopy(entry, "clientConfig", "caBundle")
		if err != nil {
			t.Fatalf("%s: clientConfig.caBundle: %v", name, err)
		}
		if found {
			t.Errorf("%s: clientConfig carries a caBundle key; it must be ABSENT so "+
				"`helm upgrade` cannot blank what the caBundle reconciler wrote", name)
		}
	}
}

// webhookRule extracts the single rule of a webhook entry and asserts the four fields
// that say WHAT it applies to, rather than only which operations trigger it. The
// sneakiest failure is `scope: Namespaced` on a Cluster-scoped Kind: the apiserver
// accepts it and then never matches an object, leaving a silently dead guard that every
// operations-only assertion would still pass.
func webhookRule(t *testing.T, entry map[string]any, wantResource string) map[string]any {
	t.Helper()

	rules, found, err := unstructured.NestedSlice(entry, "rules")
	if err != nil || !found || len(rules) != 1 {
		t.Fatalf("rules: found=%v err=%v len=%d, want exactly one rule", found, err, len(rules))
	}
	rule, ok := rules[0].(map[string]any)
	if !ok {
		t.Fatalf("rule is %T, not a map", rules[0])
	}

	apiGroups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
	if !slices.Equal(apiGroups, []string{"localvolume.k8s.maxf.dev"}) {
		t.Errorf("%s rule apiGroups = %v, want exactly [localvolume.k8s.maxf.dev]", wantResource, apiGroups)
	}
	apiVersions, _, _ := unstructured.NestedStringSlice(rule, "apiVersions")
	if !slices.Equal(apiVersions, []string{"v1alpha1"}) {
		t.Errorf("%s rule apiVersions = %v, want exactly [v1alpha1]", wantResource, apiVersions)
	}
	resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
	if !slices.Equal(resources, []string{wantResource}) {
		t.Errorf("%s rule resources = %v, want exactly [%s]", wantResource, resources, wantResource)
	}
	scope, _, _ := unstructured.NestedString(rule, "scope")
	if scope != "Cluster" {
		t.Errorf("%s rule scope = %q, want Cluster; both CRDs are cluster-scoped, and a Namespaced "+
			"rule here is accepted at admission-config load time and then never matches a single "+
			"cluster-scoped object -- a guard that looks configured and never fires", wantResource, scope)
	}

	return rule
}

// The single most consequential assertion in this file: adding CREATE or UPDATE to this
// rule would route the node agent's every LocalVolume metadata write through admission
// at failurePolicy: Fail, putting provisioning behind the webhook's availability.
func TestLocalVolumesWebhookIsDeleteOnly(t *testing.T) {
	vwc := object(t, loadBase(t), "ValidatingWebhookConfiguration/local-volume-csi")
	entry, ok := webhookEntries(t, vwc)["localvolumes.localvolume.k8s.maxf.dev"]
	if !ok {
		t.Fatalf("no localvolumes webhook entry")
	}

	rule := webhookRule(t, entry, "localvolumes")
	operations, _, _ := unstructured.NestedStringSlice(rule, "operations")
	if !slices.Equal(operations, []string{"DELETE"}) {
		t.Errorf("localvolumes rule operations = %v, want exactly [DELETE]; CREATE or UPDATE here "+
			"routes the node agent's every status write through admission", operations)
	}
}

// TestAdoptionTransitionEntryCoversCreateAndUpdateAtIgnore is the render assertion
// for the permanent adoption transition entry, which replaced the earlier temporary
// seam guard rather than following it out.
func TestAdoptionTransitionEntryCoversCreateAndUpdateAtIgnore(t *testing.T) {
	vwc := object(t, loadBase(t), "ValidatingWebhookConfiguration/local-volume-csi")
	entries := webhookEntries(t, vwc)

	guard, ok := entries[adoptionTransitionEntry]
	if !ok {
		t.Fatalf("no %q webhook entry; without it a single kubectl patch (or create) moves an "+
			"adopted volume to Enforce and returns ENOSPC on live migrated data", adoptionTransitionEntry)
	}
	deleteEntry, ok := entries["localvolumes.localvolume.k8s.maxf.dev"]
	if !ok {
		t.Fatalf("no localvolumes webhook entry to compare against")
	}

	rule := webhookRule(t, guard, "localvolumes")
	operations, _, _ := unstructured.NestedStringSlice(rule, "operations")
	if !slices.Equal(operations, []string{"CREATE", "UPDATE"}) {
		t.Errorf("%s rule operations = %v, want exactly [CREATE, UPDATE]; a `contains` check "+
			"here cannot distinguish this from [CREATE, UPDATE, DELETE], and DELETE arriving on "+
			"this entry would put volume deletion behind failurePolicy: Ignore",
			adoptionTransitionEntry, operations)
	}

	guardPolicy, _, _ := unstructured.NestedString(guard, "failurePolicy")
	if guardPolicy != "Ignore" {
		t.Errorf("%s: failurePolicy = %q, want Ignore; at Fail this entry puts CSI provisioning "+
			"itself, not only the node agent's finalizer and label writes, behind the webhook's "+
			"availability, which is the outage this deliberately refuses to accept", adoptionTransitionEntry, guardPolicy)
	}
	deletePolicy, _, _ := unstructured.NestedString(deleteEntry, "failurePolicy")
	if deletePolicy != "Fail" {
		t.Errorf("localvolumes.localvolume.k8s.maxf.dev: failurePolicy = %q, want Fail; the two "+
			"entries differ in this field on purpose and harmonising them undoes the "+
			"decision that the DELETE guard must break loudly", deletePolicy)
	}

	guardPath, _, _ := unstructured.NestedString(guard, "clientConfig", "service", "path")
	deletePath, _, _ := unstructured.NestedString(deleteEntry, "clientConfig", "service", "path")
	if guardPath == "" || deletePath == "" {
		t.Fatalf("a clientConfig.service.path is empty: guard=%q delete=%q", guardPath, deletePath)
	}
	if guardPath != deletePath {
		t.Errorf("%s: clientConfig.service.path = %q, but the DELETE entry is served at %q; "+
			"controller-runtime registers ONE handler per GVK, so a CREATE or UPDATE sent "+
			"anywhere else reaches no handler at all -- and under failurePolicy: Ignore that "+
			"failure is IGNORED, so the entry would allow every transition while logging nothing",
			adoptionTransitionEntry, guardPath, deletePath)
	}
}

// TestWebhookDisabledRenderCarriesNoAdoptionTransitionEntry is the
// permanent adoption transition entry's other render assertion.
func TestWebhookDisabledRenderCarriesNoAdoptionTransitionEntry(t *testing.T) {
	if _, present := loadWebhookDisabled(t)["ValidatingWebhookConfiguration/local-volume-csi"]; present {
		t.Errorf("the webhook.enabled=false render still contains the "+
			"ValidatingWebhookConfiguration, so the %s entry ships with it", adoptionTransitionEntry)
	}

	raw, err := os.ReadFile(webhookDisabledPath)
	if err != nil {
		t.Fatalf("reading %s: %v", webhookDisabledPath, err)
	}
	if strings.Contains(string(raw), adoptionTransitionEntry) {
		t.Errorf("%s names %s; the entry is rendered on a path that does not honour "+
			"webhook.enabled=false", webhookDisabledPath, adoptionTransitionEntry)
	}
	// The reference side of a grep can rot silently: if the entry were
	// renamed, the check above would pass against the ENABLED render too
	// and prove nothing. Pin that the string being looked for is real.
	enabledRaw, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatalf("reading %s: %v", basePath, err)
	}
	if !strings.Contains(string(enabledRaw), adoptionTransitionEntry) {
		t.Fatalf("%s does not name %s either; this test is grepping for a string that no "+
			"render produces and is therefore asserting nothing", basePath, adoptionTransitionEntry)
	}
}

// TestLocalVolumePoolsWebhookCoversAllThreeOperations pins the other
// half of the same rule set: the pool guard has to see CREATE (to reject
// a pool nested under another pool's path at creation time) and UPDATE
// (a path change after the fact is the same hazard), not only DELETE.
func TestLocalVolumePoolsWebhookCoversAllThreeOperations(t *testing.T) {
	vwc := object(t, loadBase(t), "ValidatingWebhookConfiguration/local-volume-csi")
	entry, ok := webhookEntries(t, vwc)["localvolumepools.localvolume.k8s.maxf.dev"]
	if !ok {
		t.Fatalf("no localvolumepools webhook entry")
	}

	rule := webhookRule(t, entry, "localvolumepools")
	operations, _, _ := unstructured.NestedStringSlice(rule, "operations")
	if !slices.Equal(operations, []string{"CREATE", "UPDATE", "DELETE"}) {
		t.Errorf("localvolumepools rule operations = %v, want exactly [CREATE, UPDATE, DELETE]", operations)
	}
}

// Cross-checks the Service against the Deployment rather than asserting either object's
// literal labels a second time: both could drift to agree with a hardcoded expectation
// and not with each other, which is the actual failure this Service can suffer — a
// selector that selects zero pods, with every other assertion still green.
//
// The real semantics are "subset", not "equal": the selector must be satisfied BY the
// pod template's labels, which may carry more keys.
func TestWebhookServiceSelectorMatchesTheControllerPods(t *testing.T) {
	objects := loadBase(t)

	service := object(t, objects, "Service/local-volume-csi-webhook")
	selector, found, err := unstructured.NestedStringMap(service, "spec", "selector")
	if err != nil || !found {
		t.Fatalf("Service spec.selector: found=%v err=%v", found, err)
	}

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	podLabels, found, err := unstructured.NestedStringMap(deployment, "spec", "template", "metadata", "labels")
	if err != nil || !found {
		t.Fatalf("Deployment pod labels: found=%v err=%v", found, err)
	}

	for k, v := range selector {
		if podLabels[k] != v {
			t.Errorf("Service selector %v is not satisfied by the controller Deployment's pod "+
				"labels %v (key %q: want %q, pod has %q); this Service would have zero endpoints",
				selector, podLabels, k, v, podLabels[k])
		}
	}

	// Also cross-check against the Deployment's OWN selector, which Kubernetes already
	// requires to be a subset of the pod labels — so equality with it is transitively
	// satisfied by those labels too.
	deploymentSelector, found, err := unstructured.NestedStringMap(deployment, "spec", "selector", "matchLabels")
	if err != nil || !found {
		t.Fatalf("Deployment spec.selector.matchLabels: found=%v err=%v", found, err)
	}
	if !maps.Equal(selector, deploymentSelector) {
		t.Errorf("Service selector %v and Deployment selector %v disagree on which labels matter",
			selector, deploymentSelector)
	}
}

// Pins the (port, targetPort) pair the apiserver actually dials: clientConfig names no
// port, so it defaults to 443, and targetPort must resolve BY NAME to whatever
// containerPort the controller listens on. Asserting the name and the number separately
// would pass even if the container had no port of that name at all, so this
// cross-checks against the SAME container port object.
func TestWebhookServicePublishes443ToTheNamedContainerPort(t *testing.T) {
	objects := loadBase(t)

	service := object(t, objects, "Service/local-volume-csi-webhook")
	ports, found, err := unstructured.NestedSlice(service, "spec", "ports")
	if err != nil || !found || len(ports) == 0 {
		t.Fatalf("Service spec.ports: found=%v err=%v len=%d", found, err, len(ports))
	}
	port, ok := ports[0].(map[string]any)
	if !ok {
		t.Fatalf("Service port entry is %T, not a map", ports[0])
	}
	portNum, _, _ := unstructured.NestedInt64(port, "port")
	if portNum != 443 {
		t.Errorf("Service port = %d, want 443 (what an apiserver dials when clientConfig.service names none)", portNum)
	}
	targetPort, _, _ := unstructured.NestedString(port, "targetPort")
	if targetPort != "webhook" {
		t.Errorf("Service targetPort = %q, want the NAME \"webhook\", not a number", targetPort)
	}

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	containerPorts, found, err := unstructured.NestedSlice(deployment, "spec", "template", "spec", "containers")
	if err != nil || !found {
		t.Fatalf("Deployment containers: found=%v err=%v", found, err)
	}
	var webhookContainerPort int64
	var foundPort bool
	var args []string
	for _, entry := range containerPorts {
		container, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(container, "name"); name != "controller" {
			continue
		}
		args, _, _ = unstructured.NestedStringSlice(container, "args")
		portList, _, _ := unstructured.NestedSlice(container, "ports")
		for _, p := range portList {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if n, _, _ := unstructured.NestedString(pm, "name"); n == targetPort {
				webhookContainerPort, _, _ = unstructured.NestedInt64(pm, "containerPort")
				foundPort = true
			}
		}
	}
	if !foundPort {
		t.Fatalf("controller container has no port named %q; the Service's targetPort resolves to nothing", targetPort)
	}

	// Cross-check the declared port NUMBER against the --webhook-port flag in the SAME
	// container's args, rather than asserting the literal twice: a values.yaml edit would
	// otherwise only have to match one of two hardcoded literals to slip through.
	var flagValue string
	for _, arg := range args {
		if v, ok := strings.CutPrefix(arg, "--webhook-port="); ok {
			flagValue = v
		}
	}
	if flagValue == "" {
		t.Fatalf("controller args %v carry no --webhook-port flag", args)
	}
	if flagValue != strconv.FormatInt(webhookContainerPort, 10) {
		t.Errorf("container port %q = %d but --webhook-port=%s in the same container's args; "+
			"the apiserver would dial a port the controller is not listening on",
			targetPort, webhookContainerPort, flagValue)
	}
}

// Closes a gap the envtest harness structurally cannot cover: envtest nils out.Service
// after building its dial URL from.path alone, so nothing there ever reads
// clientConfig.service, and a wrong value would surface only as a live apiserver
// failing to dial.
func TestWebhookClientConfigNamesTheServiceThatActuallyExists(t *testing.T) {
	objects := loadBase(t)

	service := object(t, objects, "Service/local-volume-csi-webhook")
	svcName, _, _ := unstructured.NestedString(service, "metadata", "name")
	svcNamespace, _, _ := unstructured.NestedString(service, "metadata", "namespace")
	if svcName == "" || svcNamespace == "" {
		t.Fatalf("Service/local-volume-csi-webhook has name=%q namespace=%q", svcName, svcNamespace)
	}

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	args := containerArgs(t, deployment, "controller", "spec", "template", "spec", "containers")
	var flagServiceName, flagNamespace string
	for _, arg := range args {
		if v, ok := strings.CutPrefix(arg, "--webhook-service-name="); ok {
			flagServiceName = v
		}
		if v, ok := strings.CutPrefix(arg, "--webhook-namespace="); ok {
			flagNamespace = v
		}
	}
	if flagServiceName == "" || flagNamespace == "" {
		t.Fatalf("controller args %v carry no --webhook-service-name/--webhook-namespace pair", args)
	}

	// The controller's own belief about its Service must agree with the
	// Service that actually exists. If these two rendered independently
	// (e.g.
	if flagServiceName != svcName {
		t.Errorf("--webhook-service-name=%s but Service/%s is what was actually rendered; the "+
			"controller would reconcile caBundle under a name the apiserver never dials",
			flagServiceName, svcName)
	}
	if flagNamespace != svcNamespace {
		t.Errorf("--webhook-namespace=%s but the Service was rendered into namespace %q",
			flagNamespace, svcNamespace)
	}

	vwc := object(t, objects, "ValidatingWebhookConfiguration/local-volume-csi")
	for name, entry := range webhookEntries(t, vwc) {
		clientConfigName, _, _ := unstructured.NestedString(entry, "clientConfig", "service", "name")
		clientConfigNamespace, _, _ := unstructured.NestedString(entry, "clientConfig", "service", "namespace")

		if clientConfigName != svcName {
			t.Errorf("%s: clientConfig.service.name = %q, but Service/%s is what was actually "+
				"rendered; the apiserver would dial a Service that does not exist",
				name, clientConfigName, svcName)
		}
		if clientConfigNamespace != svcNamespace {
			t.Errorf("%s: clientConfig.service.namespace = %q, but the Service was rendered into "+
				"namespace %q", name, clientConfigNamespace, svcNamespace)
		}
		if clientConfigName != flagServiceName {
			t.Errorf("%s: clientConfig.service.name = %q, but --webhook-service-name=%s in the "+
				"same render; the apiserver and the controller would agree with the Service only "+
				"by coincidence", name, clientConfigName, flagServiceName)
		}
		if clientConfigNamespace != flagNamespace {
			t.Errorf("%s: clientConfig.service.namespace = %q, but --webhook-namespace=%s in the "+
				"same render", name, clientConfigNamespace, flagNamespace)
		}
	}
}

// Pins the two RBAC findings that pull in opposite directions:
// validatingwebhookconfigurations need cluster-wide list/watch, because resourceNames
// cannot narrow a list-like verb, plus scoped get/update — while secrets get only
// create plus scoped get/update, deliberately no list/watch.
func TestClusterRoleAndRoleCarryTheWebhookRBAC(t *testing.T) {
	objects := loadBase(t)

	clusterRole := object(t, objects, "ClusterRole/local-volume-csi-controller")
	rules, found, err := unstructured.NestedSlice(clusterRole, "rules")
	if err != nil || !found {
		t.Fatalf("ClusterRole rules: found=%v err=%v", found, err)
	}

	var sawListWatch, sawScopedGetUpdate bool
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		groups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(groups, "admissionregistration.k8s.io") || !slices.Contains(resources, "validatingwebhookconfigurations") {
			continue
		}
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
		resourceNames, hasNames, _ := unstructured.NestedStringSlice(rule, "resourceNames")

		if !hasNames && slices.Contains(verbs, "list") && slices.Contains(verbs, "watch") {
			sawListWatch = true
			if slices.Contains(verbs, "get") || slices.Contains(verbs, "update") || slices.Contains(verbs, "patch") {
				t.Errorf("the cluster-wide validatingwebhookconfigurations rule also grants %v; "+
					"list/watch cannot be scoped by resourceNames so this rule must carry ONLY "+
					"list/watch, or the extra verbs are granted cluster-wide too", verbs)
			}
		}
		if hasNames && slices.Contains(resourceNames, "local-volume-csi") {
			// OR-accumulate rather than assign: a SECOND rule matching
			// this branch (however unlikely) must not reset an already
			// satisfied verdict back to false and produce a false
			// failure below.
			sawScopedGetUpdate = sawScopedGetUpdate ||
				(slices.Contains(verbs, "get") && slices.Contains(verbs, "update"))
			if slices.Contains(verbs, "patch") {
				t.Errorf("the resourceNames-scoped validatingwebhookconfigurations rule grants %v; "+
					"the caBundle reconciler does a read-modify-write Update and never calls "+
					"Patch, so this verb is granted to nothing", verbs)
			}
			if slices.Contains(verbs, "list") || slices.Contains(verbs, "watch") {
				t.Errorf("the resourceNames-scoped validatingwebhookconfigurations rule grants %v; "+
					"the authorizer does not evaluate resourceNames for list-like verbs, so a "+
					"list/watch verb here is silently cluster-wide, not scoped", verbs)
			}
		}
	}
	if !sawListWatch {
		t.Errorf("ClusterRole has no cluster-wide list/watch rule on validatingwebhookconfigurations; " +
			"the caBundle reconciler's For(...) genuinely creates that informer")
	}
	if !sawScopedGetUpdate {
		t.Errorf("ClusterRole has no resourceNames-scoped get/update rule naming %q", "local-volume-csi")
	}

	role := object(t, objects, "Role/local-volume-csi-controller")
	roleRules, found, err := unstructured.NestedSlice(role, "rules")
	if err != nil || !found {
		t.Fatalf("Role rules: found=%v err=%v", found, err)
	}

	var sawCreate, sawScopedSecret bool
	for _, entry := range roleRules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		groups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(groups, "") || !slices.Contains(resources, "secrets") {
			continue
		}
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
		resourceNames, hasNames, _ := unstructured.NestedStringSlice(rule, "resourceNames")

		if slices.Contains(verbs, "list") || slices.Contains(verbs, "watch") {
			t.Errorf("the Role grants %v on secrets; list/watch must be absent -- nothing in this "+
				"binary reads a Secret through the manager's cached client, so no informer ever "+
				"needs them, and granting them anyway is needless cluster-facing surface", verbs)
		}

		if !hasNames && slices.Contains(verbs, "create") {
			sawCreate = true
		}
		if hasNames && slices.Contains(resourceNames, "local-volume-csi-webhook-cert") {
			// Same OR-accumulation as sawScopedGetUpdate above.
			sawScopedSecret = sawScopedSecret ||
				(slices.Contains(verbs, "get") && slices.Contains(verbs, "update"))
			if slices.Contains(verbs, "patch") {
				t.Errorf("the Role grants %v on the certificate secret; EnsureCertSecret creates "+
					"or Updates it and never calls Patch", verbs)
			}
		}
	}
	if !sawCreate {
		t.Errorf("Role has no unrestricted create rule on secrets; the certificate Secret does not exist yet on first boot")
	}
	if !sawScopedSecret {
		t.Errorf("Role has no resourceNames-scoped get/update rule naming %q", "local-volume-csi-webhook-cert")
	}
}

// Pins the one verb beyond the overcommit read and the pre-existing `update`: render
// assertions cover only the fields someone named, so an unasserted verb is an
// unprotected one. `patch` specifically, because GrowToActual uses a merge patch so
// raising one field cannot clobber a concurrent tenant edit.
func TestControllerRBACGrantsPatchOnPersistentVolumeClaimsForGrowToActual(t *testing.T) {
	objects := loadBase(t)

	clusterRole := object(t, objects, "ClusterRole/local-volume-csi-controller")
	rules, found, err := unstructured.NestedSlice(clusterRole, "rules")
	if err != nil || !found {
		t.Fatalf("ClusterRole rules: found=%v err=%v", found, err)
	}

	var pvcVerbs []string
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("rule entry is %T, not a map", entry)
		}
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		if !slices.Contains(resources, "persistentvolumeclaims") {
			continue
		}
		pvcVerbs, _, _ = unstructured.NestedStringSlice(rule, "verbs")
		break
	}
	if !slices.Contains(pvcVerbs, "patch") {
		t.Errorf(`ClusterRole grants %v on persistentvolumeclaims; missing "patch", which `+
			`GrowToActual needs to raise a tenant PVC's request to cover observed usage `+
			`via a merge patch rather than the update already granted`, pvcVerbs)
	}
}

// TestCertManagerRenderAddsIssuerCertificateAndAnnotation pins the opt-in path's
// opt-in path: enabling webhook.certManager gains an Issuer, a
// Certificate, the cainjector annotation, and hands the controller a
// mounted directory instead of a Secret name to mint into.
func TestCertManagerRenderAddsIssuerCertificateAndAnnotation(t *testing.T) {
	objects := loadCertManager(t)

	object(t, objects, "Issuer/local-volume-csi-webhook")
	cert := object(t, objects, "Certificate/local-volume-csi-webhook")

	vwc := object(t, objects, "ValidatingWebhookConfiguration/local-volume-csi")
	annotations, _, _ := unstructured.NestedStringMap(vwc, "metadata", "annotations")
	want := fmt.Sprintf("%s/%s", "kube-system", "local-volume-csi-webhook")
	if annotations["cert-manager.io/inject-ca-from"] != want {
		t.Errorf("cert-manager.io/inject-ca-from = %q, want %q", annotations["cert-manager.io/inject-ca-from"], want)
	}

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	args := containerArgs(t, deployment, "controller", "spec", "template", "spec", "containers")
	if !slices.Contains(args, "--webhook-cert-dir=/etc/webhook/certs") {
		t.Errorf("controller args %v lack --webhook-cert-dir on the cert-manager render", args)
	}

	volumes, _, _ := unstructured.NestedSlice(deployment, "spec", "template", "spec", "volumes")
	var sawVolume bool
	for _, v := range volumes {
		volume, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(volume, "name"); name == "webhook-certs" {
			sawVolume = true
			secretName, _, _ := unstructured.NestedString(volume, "secret", "secretName")
			if secretName != "local-volume-csi-webhook-cert" {
				t.Errorf("webhook-certs volume secretName = %q, want local-volume-csi-webhook-cert", secretName)
			}
		}
	}
	if !sawVolume {
		t.Errorf("Deployment carries no webhook-certs volume on the cert-manager render")
	}

	// Cross-check the Certificate's dnsNames against the Service's own name and namespace
	// in THIS SAME render: a fullnameOverride or namespace change moves both together, and
	// only comparing the two objects catches them moving apart.
	service := object(t, objects, "Service/local-volume-csi-webhook")
	svcName, _, _ := unstructured.NestedString(service, "metadata", "name")
	svcNamespace, _, _ := unstructured.NestedString(service, "metadata", "namespace")
	wantNames := []string{
		fmt.Sprintf("%s.%s.svc", svcName, svcNamespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", svcName, svcNamespace),
	}

	dnsNames, _, _ := unstructured.NestedStringSlice(cert, "spec", "dnsNames")
	if !slices.Equal(dnsNames, wantNames) {
		t.Errorf("Certificate dnsNames = %v, want %v (derived from Service/%s in namespace %s)",
			dnsNames, wantNames, svcName, svcNamespace)
	}
}

// The negative half: cert-manager is opt-in, and the default render must not leak any
// part of that path — an operator who never enables it must get a chart with no
// dependency on a CRD that may not be installed.
func TestDefaultRenderHasNoCertManagerObjects(t *testing.T) {
	objects := loadBase(t)

	for key := range objects {
		if strings.HasPrefix(key, "Issuer/") || strings.HasPrefix(key, "Certificate/") {
			t.Errorf("the default render contains %s; cert-manager is opt-in", key)
		}
	}

	vwc := object(t, objects, "ValidatingWebhookConfiguration/local-volume-csi")
	annotations, _, _ := unstructured.NestedStringMap(vwc, "metadata", "annotations")
	if _, ok := annotations["cert-manager.io/inject-ca-from"]; ok {
		t.Errorf("the default render's ValidatingWebhookConfiguration carries cert-manager.io/inject-ca-from")
	}

	deployment := object(t, objects, "Deployment/local-volume-csi-controller")
	args := containerArgs(t, deployment, "controller", "spec", "template", "spec", "containers")
	for _, arg := range args {
		if strings.HasPrefix(arg, "--webhook-cert-dir=") {
			t.Errorf("the default render's controller args carry %q; --webhook-cert-dir must be "+
				"absent unless webhook.certManager.enabled, or the controller stops minting its "+
				"own certificate with nothing else generating one", arg)
		}
	}
}

// webhookDisabledPath is the FOURTH generated render, and exists because of a defect
// that reached a live rollout: --webhook-enabled was itself gated on webhook.enabled, so
// setting it false rendered no flag, the binary fell back to true, and it then demanded
// the three flags the same render had correctly omitted.
var webhookDisabledPath = filepath.Join("testdata", "webhook-disabled.yaml")

// loadWebhookDisabled parses the webhook-off render through the same
// decoder every other loader in this package uses.
func loadWebhookDisabled(t *testing.T) map[string]map[string]any {
	t.Helper()
	return loadObjects(t, webhookDisabledPath)
}

// TestWebhookDisabledRenderCarriesTheFlagAndNoneOfTheOthers is the
// assertion f38c839 would have failed.
func TestWebhookDisabledRenderCarriesTheFlagAndNoneOfTheOthers(t *testing.T) {
	enabledArgs := containerArgs(t, object(t, loadBase(t), "Deployment/local-volume-csi-controller"),
		"controller", "spec", "template", "spec", "containers")

	var mustBeAbsent []string
	for _, arg := range enabledArgs {
		name, _, _ := strings.Cut(arg, "=")
		if strings.HasPrefix(name, "--webhook-") && name != "--webhook-enabled" {
			mustBeAbsent = append(mustBeAbsent, name)
		}
	}
	if len(mustBeAbsent) == 0 {
		t.Fatalf("the DEFAULT render's controller carries no --webhook-* flag besides "+
			"--webhook-enabled (args: %v); this test's reference set is empty and it is "+
			"therefore asserting nothing", enabledArgs)
	}
	// The floor, independent of what the default render carries: the controller refuses to
	// start without these three whenever the webhook is on, so rendering any of them while
	// it is off is the half of the bug that is not the flag itself.
	for _, required := range []string{"--webhook-service-name", "--webhook-namespace", "--webhook-config-name"} {
		if !slices.Contains(mustBeAbsent, required) {
			t.Fatalf("the default render does not carry %s; the derived absence set %v no longer "+
				"covers the flags cmd/controller/main.go makes mandatory", required, mustBeAbsent)
		}
	}

	disabledArgs := containerArgs(t, object(t, loadWebhookDisabled(t), "Deployment/local-volume-csi-controller"),
		"controller", "spec", "template", "spec", "containers")

	if !slices.Contains(disabledArgs, "--webhook-enabled=false") {
		t.Errorf("controller args %v carry no --webhook-enabled=false; the binary defaults this "+
			"flag to TRUE, so omitting it here makes the controller demand the mandatory "+
			"webhook flags this same render correctly leaves out -- a crash loop that takes "+
			"CSI provisioning down with it (f38c839)", disabledArgs)
	}

	for _, arg := range disabledArgs {
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains(mustBeAbsent, name) {
			t.Errorf("controller args %v carry %q with the webhook disabled; %v are only "+
				"meaningful when the webhook serves", disabledArgs, arg, mustBeAbsent)
		}
	}
}

// TestWebhookDisabledRenderDropsExactlyTheWebhookObjects compares the
// two renders' object sets rather than asserting either one's contents
// twice.
func TestWebhookDisabledRenderDropsExactlyTheWebhookObjects(t *testing.T) {
	base := loadBase(t)
	disabled := loadWebhookDisabled(t)

	// Named by KIND, not by rendered name: what makes an object part of
	// the webhook surface is its kind here, and deriving the names from
	// the base render keeps a fullnameOverride from breaking this.
	webhookKinds := []string{"Service", "ValidatingWebhookConfiguration", "Issuer", "Certificate"}

	var wantGone []string
	for key := range base {
		kind, _, _ := strings.Cut(key, "/")
		if slices.Contains(webhookKinds, kind) {
			wantGone = append(wantGone, key)
		}
	}
	// The Issuer and Certificate are absent from the DEFAULT render too, so they cannot
	// come from the loop above. They are still asserted, because the template gates on
	// both values and an edit dropping the first half would render them for a webhook that
	// does not exist.
	if !slices.Contains(wantGone, "Service/local-volume-csi-webhook") ||
		!slices.Contains(wantGone, "ValidatingWebhookConfiguration/local-volume-csi") {
		t.Fatalf("the default render is missing the webhook objects this test compares against; "+
			"it has %v", slices.Sorted(maps.Keys(base)))
	}

	for _, key := range wantGone {
		if _, present := disabled[key]; present {
			t.Errorf("the webhook.enabled=false render still contains %s; the apiserver would "+
				"dial a webhook nothing serves, and failurePolicy: Fail turns that into every "+
				"write to our CRDs denied", key)
		}
	}
	for key := range disabled {
		kind, _, _ := strings.Cut(key, "/")
		if slices.Contains(webhookKinds, kind) {
			t.Errorf("the webhook.enabled=false render contains %s, which is part of the webhook "+
				"surface", key)
		}
	}

	// The other direction: everything that is NOT webhook surface must
	// still be here. webhook.enabled is a webhook switch, not an install
	// switch, and an over-broad gate is invisible in the checks above.
	for key := range base {
		kind, _, _ := strings.Cut(key, "/")
		if slices.Contains(webhookKinds, kind) {
			continue
		}
		if _, present := disabled[key]; !present {
			t.Errorf("the webhook.enabled=false render is missing %s, which has nothing to do "+
				"with the webhook; the value gates more of the chart than it should", key)
		}
	}
}

// TestWebhookDisabledRenderExposesNoWebhookContainerPort closes the last
// gap the two tests above leave: a container port is neither an object
// nor a flag.
func TestWebhookDisabledRenderExposesNoWebhookContainerPort(t *testing.T) {
	service := object(t, loadBase(t), "Service/local-volume-csi-webhook")
	ports, found, err := unstructured.NestedSlice(service, "spec", "ports")
	if err != nil || !found || len(ports) == 0 {
		t.Fatalf("Service spec.ports: found=%v err=%v len=%d", found, err, len(ports))
	}
	servicePort, ok := ports[0].(map[string]any)
	if !ok {
		t.Fatalf("Service port entry is %T, not a map", ports[0])
	}
	portName, _, _ := unstructured.NestedString(servicePort, "targetPort")
	if portName == "" {
		t.Fatalf("the default render's Service has no named targetPort to look for")
	}

	deployment := object(t, loadWebhookDisabled(t), "Deployment/local-volume-csi-controller")
	containers, found, err := unstructured.NestedSlice(deployment, "spec", "template", "spec", "containers")
	if err != nil || !found {
		t.Fatalf("Deployment containers: found=%v err=%v", found, err)
	}
	for _, entry := range containers {
		container, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		containerName, _, _ := unstructured.NestedString(container, "name")
		portList, _, _ := unstructured.NestedSlice(container, "ports")
		for _, p := range portList {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if n, _, _ := unstructured.NestedString(pm, "name"); n == portName {
				number, _, _ := unstructured.NestedInt64(pm, "containerPort")
				t.Errorf("container %q declares port %q (%d) with the webhook disabled; nothing "+
					"listens on it, and it is the one piece of the webhook surface that is "+
					"neither an object nor a flag", containerName, portName, number)
			}
		}
	}
}
