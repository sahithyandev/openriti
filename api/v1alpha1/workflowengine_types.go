// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// WorkflowEngineAdapter identifies the workflow engine adapter service and API version.
type WorkflowEngineAdapter = ClusterWorkflowEngineAdapter

// WorkflowEngineAdapterServiceRef identifies the Kubernetes Service that serves an adapter.
type WorkflowEngineAdapterServiceRef = ClusterWorkflowEngineAdapterServiceRef

// WorkflowEngineSpec defines the desired state of a namespaced WorkflowEngine.
type WorkflowEngineSpec = ClusterWorkflowEngineSpec

// WorkflowEngineStatus defines the observed state of a namespaced WorkflowEngine.
type WorkflowEngineStatus = ClusterWorkflowEngineStatus

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=we;wes
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="AdapterHealthy")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// WorkflowEngine registers an adapter for workflows in its namespace.
type WorkflowEngine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WorkflowEngineSpec   `json:"spec,omitempty"`
	Status            WorkflowEngineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// WorkflowEngineList contains namespaced WorkflowEngine objects.
type WorkflowEngineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkflowEngine `json:"items"`
}

func init() {
	SchemeBuilder.Register(&WorkflowEngine{}, &WorkflowEngineList{})
}
