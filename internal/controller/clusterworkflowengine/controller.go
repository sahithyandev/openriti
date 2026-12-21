// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package clusterworkflowengine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openchoreov1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	gatewayClient "github.com/openriti-platform/openriti/internal/clients/gateway"
)

const (
	// AdapterHealthyCondition indicates whether the adapter health and capabilities
	// endpoints are reachable and compatible with the configured API version.
	AdapterHealthyCondition = "AdapterHealthy"
	// AdapterPollInterval is how often the controller refreshes adapter status.
	AdapterPollInterval = 30 * time.Second
	// AdapterRequestTimeout bounds each request made through the cluster gateway.
	AdapterRequestTimeout = 10 * time.Second
)

// Reconciler observes the health and capabilities of a workflow engine adapter
// registered by a ClusterWorkflowEngine resource.
type Reconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	GatewayClient *gatewayClient.Client
}

// +kubebuilder:rbac:groups=openchoreo.dev,resources=clusterworkflowengines,verbs=get;list;watch
// +kubebuilder:rbac:groups=openchoreo.dev,resources=clusterworkflowengines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=openchoreo.dev,resources=clusterworkflowplanes,verbs=get

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Read the CWE. It may have been deleted after the reconcile request was queued.
	engine := &openchoreov1alpha1.ClusterWorkflowEngine{}
	if err := r.Get(ctx, req.NamespacedName, engine); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !engine.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Keep the original status for a minimal status-subresource patch. Clear the
	// previous capabilities so failed probes do not leave stale adapter data.
	old := engine.DeepCopy()
	engine.Status.ObservedGeneration = engine.Generation
	engine.Status.Capabilities = nil

	status, reason, message := metav1.ConditionUnknown, "AdapterUnavailable", "Adapter status has not been observed"
	if r.GatewayClient == nil {
		message = "Cluster gateway client is not configured"
	} else {
		// The service is hosted in the referenced workflow plane. Its plane ID and
		// ClusterWorkflowPlane name are used to route and authorize gateway requests.
		plane := &openchoreov1alpha1.ClusterWorkflowPlane{}
		if err := r.Get(ctx, types.NamespacedName{Name: engine.Spec.WorkflowPlaneRef.Name}, plane); err != nil {
			reason = "WorkflowPlaneUnavailable"
			message = fmt.Sprintf("Failed to get workflow plane %q: %v", engine.Spec.WorkflowPlaneRef.Name, err)
		} else {
			status, reason, message = r.observeAdapter(ctx, plane, engine)
		}
	}

	// Record the latest probe result, including failures, so users can see why
	// the adapter is unavailable without relying on controller logs.
	meta.SetStatusCondition(&engine.Status.Conditions, metav1.Condition{
		Type: AdapterHealthyCondition, Status: status, ObservedGeneration: engine.Generation,
		Reason: reason, Message: message,
	})
	if err := r.Status().Patch(ctx, engine, client.MergeFrom(old)); err != nil {
		logger.Error(err, "Failed to update ClusterWorkflowEngine status")
		return ctrl.Result{}, err
	}
	// Requeue periodically because adapter health can change without a CWE update.
	return ctrl.Result{RequeueAfter: AdapterPollInterval}, nil
}

// observeAdapter probes the adapter service through the Kubernetes API service
// proxy exposed by the workflow plane's cluster agent. It first checks health,
// then reads and validates the advertised API version and capabilities.
func (r *Reconciler) observeAdapter(ctx context.Context, plane *openchoreov1alpha1.ClusterWorkflowPlane, engine *openchoreov1alpha1.ClusterWorkflowEngine) (metav1.ConditionStatus, string, string) {
	service := engine.Spec.Adapter.ServiceRef
	// The Kubernetes service proxy routes HTTP requests to the named service and
	// port inside the workflow plane, without requiring network access from control plane.
	base := fmt.Sprintf("api/v1/namespaces/%s/services/http:%s:%d/proxy", url.PathEscape(service.Namespace), url.PathEscape(service.Name), service.Port)
	probeCtx, cancel := context.WithTimeout(ctx, AdapterRequestTimeout)
	defer cancel()

	// Treat non-2xx health responses as an unavailable adapter.
	resp, err := r.GatewayClient.ProxyK8sRequest(probeCtx, "workflowplane", plane.Spec.PlaneID, "_cluster", plane.Name, base+"/healthz", "")
	if err != nil {
		return metav1.ConditionFalse, "HealthCheckFailed", fmt.Sprintf("Adapter health request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return metav1.ConditionFalse, "HealthCheckFailed", fmt.Sprintf("Adapter health endpoint returned HTTP %d", resp.StatusCode)
	}

	// Fetch capabilities separately so health can be diagnosed distinctly from
	// adapter contract or API-version problems.
	capCtx, capCancel := context.WithTimeout(ctx, AdapterRequestTimeout)
	defer capCancel()
	resp, err = r.GatewayClient.ProxyK8sRequest(capCtx, "workflowplane", plane.Spec.PlaneID, "_cluster", plane.Name,
		base+"/api/"+url.PathEscape(engine.Spec.Adapter.APIVersion)+"/capabilities", "")
	if err != nil {
		return metav1.ConditionFalse, "CapabilitiesRequestFailed", fmt.Sprintf("Adapter capabilities request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return metav1.ConditionFalse, "CapabilitiesRequestFailed", fmt.Sprintf("Adapter capabilities endpoint returned HTTP %d", resp.StatusCode)
	}
	var capabilities struct {
		APIVersion   string   `json:"apiVersion"`
		Capabilities []string `json:"capabilities"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&capabilities); err != nil {
		return metav1.ConditionFalse, "InvalidCapabilities", fmt.Sprintf("Failed to decode adapter capabilities: %v", err)
	}
	if capabilities.APIVersion != engine.Spec.Adapter.APIVersion {
		return metav1.ConditionFalse, "IncompatibleAPIVersion", fmt.Sprintf("Adapter reports API version %q; expected %q", capabilities.APIVersion, engine.Spec.Adapter.APIVersion)
	}
	// Persist only capabilities from a well-formed response with the expected API version.
	engine.Status.Capabilities = capabilities.Capabilities
	return metav1.ConditionTrue, "AdapterHealthy", "Adapter health and capabilities were observed successfully"
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	// A CWE spec change triggers an immediate probe; periodic requeues handle
	// adapter state changes that do not produce Kubernetes events.
	return ctrl.NewControllerManagedBy(mgr).
		For(&openchoreov1alpha1.ClusterWorkflowEngine{}).
		Named("clusterworkflowengine").
		Complete(r)
}
