// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 contains the API types for the local-volume CSI driver.
//
// +kubebuilder:object:generate=true
// +groupName=localvolume.k8s.maxf.dev
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is the group and version for these types.
	GroupVersion = schema.GroupVersion{Group: "localvolume.k8s.maxf.dev", Version: "v1alpha1"}

	// SchemeBuilder registers these types with a runtime.Scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds these types to a runtime.Scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
