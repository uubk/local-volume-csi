// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/legacygc/legacygctest"
)

// Controller and policy tests share fixtures; only controller tests need a fake client.
var (
	legacyPV             = legacygctest.LegacyPV
	poolWithGC           = legacygctest.PoolWithGC
	oneNode              = legacygctest.OneNode
	readyStatus          = legacygctest.ReadyStatus
	adoptedVolume        = legacygctest.AdoptedVolume
	releasedDeletePolicy = legacygctest.ReleasedDeletePolicy
	releasedRetainPolicy = legacygctest.ReleasedRetainPolicy
	boundDeletePolicy    = legacygctest.BoundDeletePolicy
	provisionedBy        = legacygctest.ProvisionedBy
	atPath               = legacygctest.AtPath
	named                = legacygctest.Named
)

const testNode = legacygctest.TestNode

// clusterObjects is the Node and LocalVolumeNode fixtures as client.Object, derived
// from them rather than declared separately so the slice view and the client view
// cannot drift apart.
func clusterObjects() []client.Object {
	objs := make([]client.Object, 0, 2)
	nodes := oneNode()
	for i := range nodes {
		n := nodes[i]
		objs = append(objs, &n)
	}
	for _, lvn := range readyStatus() {
		objs = append(objs, lvn)
	}
	return objs
}

// fakeClientWith builds a fake controller-runtime client seeded with
// clusterObjects() plus whatever the caller supplies -- for the tests that
// need a CLIENT rather than Evaluate's slices.
func fakeClientWith(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}

	type key struct {
		gvk  schema.GroupVersionKind
		ns   string
		name string
	}
	seen := make(map[key]int)
	var all []client.Object
	for _, o := range append(clusterObjects(), objs...) {
		gvk, err := apiutil.GVKForObject(o, scheme)
		if err != nil {
			panic(err)
		}
		k := key{gvk: gvk, ns: o.GetNamespace(), name: o.GetName()}
		if i, ok := seen[k]; ok {
			all[i] = o
			continue
		}
		seen[k] = len(all)
		all = append(all, o)
	}

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LocalVolume{}, &v1alpha1.LocalVolumeNode{}).
		WithObjects(all...).
		Build()
}
