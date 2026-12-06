/*
Copyright 2026 simplyzee.
*/

// Package v1 contains API Schema definitions for the leash v1 API group: the
// stable API (see design/0001-v1-api.md for what v1 promises).
// +kubebuilder:object:generate=true
// +groupName=leash.simplyzee.dev
package v1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion is group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "leash.simplyzee.dev", Version: "v1"}

	// SchemeBuilder is used to add go types to the GroupVersionKind scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
