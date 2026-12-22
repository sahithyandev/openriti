// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ClusterWorkflowEngineAdapter identifies the workflow engine adapter service and API version.
type ClusterWorkflowEngineAdapter struct {
	// ServiceRef identifies the Kubernetes Service that exposes the adapter in the workflow plane.
	// +kubebuilder:validation:Required
	ServiceRef ClusterWorkflowEngineAdapterServiceRef `json:"serviceRef"`

	// APIVersion is the version of the OpenRiti workflow engine adapter API.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	APIVersion string `json:"apiVersion"`
}

// ClusterWorkflowEngineAdapterServiceRef identifies the Kubernetes Service that serves an adapter.
type ClusterWorkflowEngineAdapterServiceRef struct {
	// Name is the name of the adapter Service.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Namespace is the namespace containing the adapter Service.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`

	// Port is the Service port used by the adapter.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// ClusterWorkflowEngineSpec defines the desired state of ClusterWorkflowEngine.
type ClusterWorkflowEngineSpec struct {
	// WorkflowPlaneRef identifies the ClusterWorkflowPlane where the adapter Service is installed.
	// +kubebuilder:validation:Required
	WorkflowPlaneRef ClusterWorkflowPlaneRef `json:"workflowPlaneRef"`

	// Type identifies whether the engine runs inside Kubernetes or is external.
	// +kubebuilder:validation:Enum=Internal;External
	// +kubebuilder:default=Internal
	// +kubebuilder:validation:Required
	Type string `json:"type"`

	// Adapter identifies the workflow engine adapter and its API version.
	// +kubebuilder:validation:Required
	Adapter ClusterWorkflowEngineAdapter `json:"adapter"`
}

// ClusterWorkflowEngineStatus defines the observed state of ClusterWorkflowEngine.
type ClusterWorkflowEngineStatus struct {
	// ObservedGeneration is the generation for which the adapter status was observed.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions represent the latest observations of the adapter's health.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Capabilities lists the optional features reported by the adapter.
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=cwe;cwes
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="AdapterHealthy")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ClusterWorkflowEngine is the Schema for the clusterworkflowengines API
type ClusterWorkflowEngine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterWorkflowEngineSpec   `json:"spec,omitempty"`
	Status ClusterWorkflowEngineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterWorkflowEngineList contains a list of ClusterWorkflowEngine.
type ClusterWorkflowEngineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterWorkflowEngine `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ClusterWorkflowEngine{}, &ClusterWorkflowEngineList{})
}
