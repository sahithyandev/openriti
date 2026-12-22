// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package workflowrun

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	openritidevv1alpha1 "github.com/openriti-platform/openriti/api/v1alpha1"
	gatewayClient "github.com/openriti-platform/openriti/internal/clients/gateway"
	kubernetesClient "github.com/openriti-platform/openriti/internal/clients/kubernetes"
	"github.com/openriti-platform/openriti/internal/cmdutil"
	"github.com/openriti-platform/openriti/internal/controller"
	workflowpipeline "github.com/openriti-platform/openriti/internal/pipeline/workflow"
	"github.com/openriti-platform/openriti/internal/template"
)

// Reconciler reconciles a WorkflowRun object
type Reconciler struct {
	client.Client
	Scheme              *runtime.Scheme
	PlaneClientProvider kubernetesClient.WorkflowPlaneClientProvider
	GatewayClient       *gatewayClient.Client

	// Pipeline is the workflow rendering pipeline, shared across all reconciliations.
	// This enables CEL environment caching across different workflow runs and reconciliations.
	Pipeline *workflowpipeline.Pipeline

	// CELCostLimit bounds the accumulated cost of a single CEL expression.
	// Zero selects the template engine's built-in default.
	CELCostLimit uint64

	// RenderTimeout bounds each rendering step of a reconcile separately, not the
	// reconcile as a whole: a reconcile that renders more than once spends the
	// timeout again at each step. Zero disables the deadline. It is handed to the
	// pipeline at construction; this reconciler also applies it directly around the
	// externalRef name evaluations, which run on the template engine, not the pipeline.
	RenderTimeout time.Duration
}

// +kubebuilder:rbac:groups=openriti.dev,resources=workflowruns,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=openriti.dev,resources=workflowruns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=openriti.dev,resources=workflowruns/finalizers,verbs=update
// +kubebuilder:rbac:groups=openriti.dev,resources=workflows,verbs=get;list;watch
// +kubebuilder:rbac:groups=openriti.dev,resources=clusterworkflows,verbs=get;list;watch
// +kubebuilder:rbac:groups=openriti.dev,resources=components,verbs=get;list;watch
// +kubebuilder:rbac:groups=openriti.dev,resources=componenttypes,verbs=get;list;watch
// +kubebuilder:rbac:groups=openriti.dev,resources=clustercomponenttypes,verbs=get;list;watch
// +kubebuilder:rbac:groups=openriti.dev,resources=workloads,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=openriti.dev,resources=secretreferences,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=workflows,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// nolint:gocyclo
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, rErr error) {
	logger := log.FromContext(ctx).WithValues("workflowrun", req.NamespacedName)

	workflowRun := &openritidevv1alpha1.WorkflowRun{}
	if err := r.Get(ctx, req.NamespacedName, workflowRun); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{Requeue: true}, err
	}

	// Keep a copy for comparison
	old := workflowRun.DeepCopy()

	// Handle deletion - finalize before anything else
	if !workflowRun.DeletionTimestamp.IsZero() {
		logger.Info("Finalizing WorkflowRun")
		return r.finalize(ctx, workflowRun)
	}

	// Ensure finalizer is added
	if finalizerAdded, err := r.ensureFinalizer(ctx, workflowRun); err != nil || finalizerAdded {
		return ctrl.Result{}, err
	}

	// Check if TTL has expired
	if shouldReturn, result, err := r.checkTTLExpiration(ctx, workflowRun); shouldReturn {
		return result, err
	}

	// Deferred status update
	defer func() {
		// Skip update if nothing changed
		if apiequality.Semantic.DeepEqual(old.Status, workflowRun.Status) {
			return
		}

		// Update the status
		if err := r.Status().Update(ctx, workflowRun); err != nil {
			logger.Error(err, "Failed to update WorkflowRun status")
			rErr = kerrors.NewAggregate([]error{rErr, err})
		}
	}()

	// Set CompletedAt timestamp immediately upon workflow completion.
	// The deferred status update in Reconcile will persist this change.
	if isWorkflowCompleted(workflowRun) {
		setCompletedAtIfNeeded(workflowRun)
		return ctrl.Result{}, nil
	}

	if !isWorkflowInitiated(workflowRun) {
		setStartedAtIfNeeded(workflowRun)
		setWorkflowPendingCondition(workflowRun)
		return ctrl.Result{Requeue: true}, nil
	}

	// Validate component workflow runs before proceeding.
	// Skip validation if the workflow is already running or has been submitted
	// (RunReference set) to avoid disrupting in-progress or pending executions.
	if !isWorkflowRunning(workflowRun) && workflowRun.Status.RunReference == nil {
		if validationResult := r.validateComponentWorkflowRun(ctx, workflowRun); validationResult.shouldReturn {
			return validationResult.result, nil
		}
	}

	// Resolve the Workflow or ClusterWorkflow based on WorkflowRunConfig.Kind
	workflowResult, err := controller.ResolveWorkflow(ctx, r.Client, workflowRun.Namespace, workflowRun.Spec.Workflow.Kind, workflowRun.Spec.Workflow.Name)
	if err != nil {
		logger.Error(err, "failed to resolve Workflow",
			"kind", workflowRun.Spec.Workflow.Kind,
			"workflow", workflowRun.Spec.Workflow.Name)
		if errors.IsNotFound(err) {
			// Permanent failure: the referenced Workflow/ClusterWorkflow does not exist
			setWorkflowNotFoundCondition(workflowRun)
			return ctrl.Result{}, nil
		}
		// Transient failure: retry with backoff
		setWorkflowResolutionFailedCondition(workflowRun, err)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Convert to a unified Workflow object for downstream compatibility
	workflowSpec := workflowResult.GetWorkflowSpec()
	engineName := "argo"
	if workflowSpec.EngineRef != nil && workflowSpec.EngineRef.Name != "" {
		engineName = workflowSpec.EngineRef.Name
	}
	workflowRun.Status.EngineName = engineName
	engine := &openritidevv1alpha1.ClusterWorkflowEngine{}
	// A namespaced engine belongs to the workflow's namespace. If none exists,
	// retain compatibility with cluster-wide engine registrations.
	namespacedEngine := &openritidevv1alpha1.WorkflowEngine{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: workflowRun.Namespace, Name: engineName}, namespacedEngine); err == nil {
		engine.Spec = openritidevv1alpha1.ClusterWorkflowEngineSpec(namespacedEngine.Spec)
	} else if errors.IsNotFound(err) {
		if err := r.Get(ctx, types.NamespacedName{Name: engineName}, engine); err != nil {
			setWorkflowEngineResolutionFailedCondition(workflowRun, fmt.Errorf("%q: %w", engineName, err))
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
	} else {
		setWorkflowEngineResolutionFailedCondition(workflowRun, fmt.Errorf("%q: %w", engineName, err))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	enginePlane := &openritidevv1alpha1.ClusterWorkflowPlane{}
	if err := r.Get(ctx, types.NamespacedName{Name: engine.Spec.WorkflowPlaneRef.Name}, enginePlane); err != nil {
		setWorkflowPlaneResolutionFailedCondition(workflowRun, fmt.Errorf("failed to resolve workflow engine plane: %w", err))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	workflow := &openritidevv1alpha1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workflowResult.GetName(),
			Namespace: workflowResult.GetNamespace(),
		},
		Spec: workflowSpec,
	}

	workflowPlaneResult, err := controller.GetWorkflowPlaneFromRef(ctx, r.Client, workflowRun.Namespace, workflow.Spec.WorkflowPlaneRef)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("No workflow plane found for workflow",
				"workflowrun", workflowRun.Name,
				"error", err.Error())
			setWorkflowPlaneNotFoundCondition(workflowRun)
			return ctrl.Result{RequeueAfter: 1 * time.Minute}, nil
		}
		logger.Error(err, "failed to get workflow plane",
			"workflowrun", workflowRun.Name,
			"namespace", workflowRun.Namespace)
		setWorkflowPlaneResolutionFailedCondition(workflowRun, err)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// External engines execute runs in their own system. They still use the
	// configured engine adapter service, but do not need a Kubernetes client for
	// applying a run resource or provisioning its service account.
	engineType := effectiveWorkflowEngineType(engine.Spec.Type)
	var wpClient client.Client
	if engineType == "Internal" {
		wpClient, err = r.getWorkflowPlaneClient(workflowPlaneResult)
		if err != nil {
			logger.Error(err, "failed to get workflow plane client",
				"workflowplane", workflowPlaneResult.GetName(),
				"workflowrun", workflowRun.Name)
			return ctrl.Result{Requeue: true}, nil
		}
	}

	// Sync existing workflow run status
	if workflowRun.Status.RunReference != nil && workflowRun.Status.RunReference.Name != "" {
		status, err := r.getAdapterRun(ctx, engine, enginePlane, workflowRun.Status.RunReference.Name)
		if err != nil {
			logger.Error(err, "failed to get workflow run from engine adapter")
			return ctrl.Result{Requeue: true}, nil
		}
		return syncAdapterRunStatus(workflowRun, status), nil
	}

	// Copy TTL from Workflow to WorkflowRun if not already set
	if workflowRun.Spec.TTLAfterCompletion == "" && workflow.Spec.TTLAfterCompletion != "" {
		workflowRun.Spec.TTLAfterCompletion = workflow.Spec.TTLAfterCompletion
		if err := r.Update(ctx, workflowRun); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}

	renderInput := &workflowpipeline.RenderInput{
		WorkflowRun: workflowRun,
		Workflow:    workflow,
		Context: workflowpipeline.WorkflowContext{
			NamespaceName:   workflowRun.Namespace,
			WorkflowRunName: workflowRun.Name,
			Labels:          workflowRun.Labels,
			WorkflowPlane: workflowpipeline.WorkflowPlaneData{
				SecretStore: workflowPlaneResult.GetSecretStoreName(),
			},
		},
	}

	// Seed one cost budget for this reconcile, before externalRef name evaluation, so
	// those renders and the pipeline render below share a single pool. The budget is an
	// inert context value carrying no deadline - each render derives its own - so it
	// rides ctx and the cluster reads interleaved with rendering are unaffected.
	ctx = template.WithReconcileBudget(ctx, r.CELCostLimit)

	// Resolve externalRefs if declared in the Workflow spec.
	if len(workflow.Spec.ExternalRefs) > 0 {
		// Build a preliminary CEL context with metadata and parameters for evaluating ref names.
		preliminaryContext, err := r.Pipeline.BuildCELContext(renderInput)
		if err != nil {
			logger.Error(err, "failed to build preliminary CEL context for externalRefs",
				"workflow", workflow.Name,
				"workflowRun", workflowRun.Name)
			return ctrl.Result{Requeue: true}, nil
		}

		externalRefs, err := r.resolveExternalRefs(ctx, workflow.Spec.ExternalRefs, preliminaryContext, workflowRun.Namespace)
		if err != nil {
			logger.Error(err, "failed to resolve externalRefs",
				"workflow", workflow.Name,
				"workflowRun", workflowRun.Name)
			return renderFailureResult(workflowRun, err), nil
		}

		renderInput.Context.ExternalRefs = externalRefs
	}

	output, err := r.Pipeline.Render(ctx, renderInput)
	if err != nil {
		logger.Error(err, "failed to render workflow")
		return renderFailureResult(workflowRun, err), nil
	}

	if engineType == "Internal" {
		serviceAccountName, err := extractServiceAccountName(output.Resource)
		if err != nil {
			logger.Error(err, "failed to extract service account name from rendered resource",
				"workflowrun", workflowRun.Name)
			return ctrl.Result{Requeue: true}, nil
		}
		runNamespace, err := extractRunResourceNamespace(output.Resource)
		if err != nil {
			logger.Error(err, "failed to get namespace from rendered resource",
				"workflowrun", workflowRun.Name)
			return ctrl.Result{Requeue: true}, nil
		}
		if err := r.ensurePrerequisites(ctx, workflowRun.Namespace, runNamespace, serviceAccountName, wpClient); err != nil {
			logger.Error(err, "failed to ensure workflow run prerequisites", "workflowrun", workflowRun.Name)
			return ctrl.Result{Requeue: true}, nil
		}
	}
	// Validate the engine-native template before creating any engine resources.
	validationBody, err := json.Marshal(map[string]any{"workflowRunUid": string(workflowRun.UID), "runSpec": output.Resource})
	if err != nil {
		return ctrl.Result{}, err
	}
	if _, err := r.adapterRequest(ctx, engine, enginePlane, "/workflow-runs/validate", validationBody); err != nil {
		logger.Error(err, "workflow engine rejected rendered template", "engine", engineName)
		setWorkflowSubmissionFailedCondition(workflowRun, err)
		return ctrl.Result{}, nil
	}

	if engineType == "Internal" {
		resources, err := r.applyRenderedResources(ctx, workflowRun, output.Resources, wpClient)
		if err != nil {
			logger.Error(err, "failed to apply rendered resources", "workflowrun", workflowRun.Name)
			return ctrl.Result{Requeue: true}, nil
		}
		workflowRun.Status.Resources = resources
	}
	if err := r.createAdapterRun(ctx, engine, enginePlane, workflowRun, output.Resource); err != nil {
		logger.Error(err, "failed to create workflow run through engine adapter", "engine", engine.Name)
		var adapterErr *adapterHTTPError
		if stderrors.As(err, &adapterErr) && adapterErr.statusCode == http.StatusNotFound {
			setWorkflowSubmissionFailedCondition(workflowRun, err)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{Requeue: true}, nil
	}
	return ctrl.Result{Requeue: true}, nil
}

type adapterRunStatus struct {
	RunRef      string       `json:"runRef"`
	State       string       `json:"state"`
	Message     string       `json:"message"`
	StartedAt   *metav1.Time `json:"startedAt"`
	CompletedAt *metav1.Time `json:"completedAt"`
	Tasks       []struct {
		Name        string       `json:"name"`
		State       string       `json:"state"`
		Message     string       `json:"message"`
		StartedAt   *metav1.Time `json:"startedAt"`
		CompletedAt *metav1.Time `json:"completedAt"`
	} `json:"tasks"`
}

type adapterHTTPError struct {
	statusCode int
	body       string
}

// effectiveWorkflowEngineType applies the API default for objects created
// without defaulting enabled (for example, in unit tests or during migration).
func effectiveWorkflowEngineType(engineType string) string {
	if engineType == "" {
		return "Internal"
	}
	return engineType
}

func (e *adapterHTTPError) Error() string {
	return fmt.Sprintf("engine adapter returned HTTP %d: %s", e.statusCode, e.body)
}

func (r *Reconciler) adapterRequest(ctx context.Context, engine *openritidevv1alpha1.ClusterWorkflowEngine, plane *openritidevv1alpha1.ClusterWorkflowPlane, methodPath string, body []byte) ([]byte, error) {
	if r.GatewayClient == nil {
		return nil, fmt.Errorf("cluster gateway client is not configured")
	}
	svc := engine.Spec.Adapter.ServiceRef
	base := fmt.Sprintf("api/v1/namespaces/%s/services/http:%s:%d/proxy", url.PathEscape(svc.Namespace), url.PathEscape(svc.Name), svc.Port)
	path := base + "/api/" + url.PathEscape(engine.Spec.Adapter.APIVersion) + methodPath
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var resp *http.Response
	var err error
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	if strings.HasPrefix(methodPath, "/workflow-runs/") && body == nil {
		method = http.MethodDelete
	}
	resp, err = r.GatewayClient.RequestK8s(ctx, method, "workflowplane", plane.Spec.PlaneID, "_cluster", plane.Name, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &adapterHTTPError{statusCode: resp.StatusCode, body: string(data)}
	}
	return data, nil
}

func (r *Reconciler) createAdapterRun(ctx context.Context, engine *openritidevv1alpha1.ClusterWorkflowEngine, plane *openritidevv1alpha1.ClusterWorkflowPlane, run *openritidevv1alpha1.WorkflowRun, runSpec map[string]any) error {
	body, err := json.Marshal(map[string]any{"workflowRunUid": string(run.UID), "runSpec": runSpec})
	if err != nil {
		return err
	}
	data, err := r.adapterRequest(ctx, engine, plane, "/workflow-runs", body)
	if err != nil {
		return err
	}
	var result struct {
		RunRef string `json:"runRef"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if result.RunRef == "" {
		return fmt.Errorf("engine adapter response has no runRef")
	}
	run.Status.RunReference = &openritidevv1alpha1.ResourceReference{APIVersion: engine.Spec.Adapter.APIVersion, Kind: "WorkflowRun", Name: result.RunRef}
	return nil
}

func (r *Reconciler) getAdapterRun(ctx context.Context, engine *openritidevv1alpha1.ClusterWorkflowEngine, plane *openritidevv1alpha1.ClusterWorkflowPlane, runRef string) (*adapterRunStatus, error) {
	data, err := r.adapterRequest(ctx, engine, plane, "/workflow-runs/"+url.PathEscape(runRef), nil)
	if err != nil {
		return nil, err
	}
	var status adapterRunStatus
	err = json.Unmarshal(data, &status)
	return &status, err
}

func syncAdapterRunStatus(run *openritidevv1alpha1.WorkflowRun, status *adapterRunStatus) ctrl.Result {
	run.Status.Tasks = make([]openritidevv1alpha1.WorkflowTask, 0, len(status.Tasks))
	for _, task := range status.Tasks {
		phase := task.State
		run.Status.Tasks = append(run.Status.Tasks, openritidevv1alpha1.WorkflowTask{
			Name: task.Name, Phase: phase, Message: task.Message,
			StartedAt: task.StartedAt, CompletedAt: task.CompletedAt,
		})
	}
	if status.StartedAt != nil {
		run.Status.StartedAt = status.StartedAt
	}
	if status.CompletedAt != nil {
		run.Status.CompletedAt = status.CompletedAt
	}
	switch status.State {
	case "Running":
		setWorkflowRunningCondition(run)
		return ctrl.Result{RequeueAfter: 20 * time.Second}
	case "Succeeded":
		setWorkflowSucceededCondition(run)
		return ctrl.Result{Requeue: true}
	case "Failed":
		setWorkflowFailedCondition(run)
		return ctrl.Result{}
	case "Cancelled":
		setWorkflowCancelledCondition(run)
		return ctrl.Result{}
	default:
		return ctrl.Result{Requeue: true}
	}
}

// renderFailureResult records a render failure - from either entry point, externalRef
// name evaluation or the pipeline itself - on the object, so an operator can see why
// nothing was submitted, and requeues the way this reconciler always has.
func renderFailureResult(workflowRun *openritidevv1alpha1.WorkflowRun, err error) ctrl.Result {
	setWorkflowRenderingFailedCondition(workflowRun, err)
	return ctrl.Result{Requeue: true}
}

func (r *Reconciler) ensureRunResource(
	ctx context.Context,
	workflowRun *openritidevv1alpha1.WorkflowRun,
	output *workflowpipeline.RenderOutput,
	runResNamespace string,
	wpClient client.Client,
) ctrl.Result {
	logger := log.FromContext(ctx)

	serviceAccountName, err := extractServiceAccountName(output.Resource)
	if err != nil {
		logger.Error(err, "failed to extract service account name from rendered resource",
			"workflowrun", workflowRun.Name,
			"namespace", workflowRun.Namespace)
		return ctrl.Result{Requeue: true}
	}

	// Ensure prerequisite resources (namespace, RBAC) are created in the workflow plane
	if err := r.ensurePrerequisites(ctx, workflowRun.Namespace, runResNamespace, serviceAccountName, wpClient); err != nil {
		logger.Error(err, "failed to ensure prerequisite resources",
			"workflowrun", workflowRun.Name)
		return ctrl.Result{Requeue: true}
	}

	// Apply additional resources (e.g., secrets, configmaps) before the main workflow
	appliedResources, err := r.applyRenderedResources(ctx, workflowRun, output.Resources, wpClient)
	if err != nil {
		logger.Error(err, "failed to apply rendered resources",
			"workflowrun", workflowRun.Name)
		return ctrl.Result{Requeue: true}
	}
	workflowRun.Status.Resources = appliedResources

	if err := r.applyRenderedRunResource(ctx, workflowRun, output.Resource, wpClient); err != nil {
		logger.Error(err, "failed to apply rendered run resource",
			"workflowrun", workflowRun.Name,
			"targetNamespace", runResNamespace)
		return ctrl.Result{Requeue: true}
	}

	return ctrl.Result{Requeue: true}
}

func (r *Reconciler) syncWorkflowRunStatus(
	workflowRun *openritidevv1alpha1.WorkflowRun,
	runResource *unstructured.Unstructured,
) ctrl.Result {
	rawRunResource, err := runtime.DefaultUnstructuredConverter.ToUnstructured(runResource)
	if err != nil {
		return ctrl.Result{Requeue: true}
	}
	status, _, _ := unstructured.NestedMap(rawRunResource, "status")
	phase, _, _ := unstructured.NestedString(status, "phase")
	nodes, _, _ := unstructured.NestedMap(status, "nodes")
	workflowRun.Status.Tasks = extractWorkflowTasksFromNodes(nodes)

	switch phase {
	case "Running":
		setWorkflowRunningCondition(workflowRun)
		return ctrl.Result{RequeueAfter: 20 * time.Second}
	case "Succeeded":
		setWorkflowSucceededCondition(workflowRun)
		return ctrl.Result{Requeue: true}
	case "Failed", "Error":
		setWorkflowFailedCondition(workflowRun)
		return ctrl.Result{}
	default:
		return ctrl.Result{Requeue: true}
	}
}

func (r *Reconciler) applyRenderedRunResource(
	ctx context.Context,
	workflowRun *openritidevv1alpha1.WorkflowRun,
	resource map[string]any,
	wpClient client.Client,
) error {
	logger := log.FromContext(ctx)

	resource = convertParameterValuesToStrings(resource)
	unstructuredResource := &unstructured.Unstructured{Object: resource}

	name := unstructuredResource.GetName()
	namespace := unstructuredResource.GetNamespace()
	kind := unstructuredResource.GetKind()

	// Set ownership tracking via controller reference or labels
	if namespace == workflowRun.Namespace || namespace == "" {
		if err := ctrl.SetControllerReference(workflowRun, unstructuredResource, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference for %s %q in namespace %q: %w", kind, name, namespace, err)
		}
	} else {
		labels := unstructuredResource.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		labels["openriti.dev/workflowrun"] = workflowRun.Name
		labels["openriti.dev/workflowrun-namespace"] = workflowRun.Namespace
		labels["openriti.dev/managed-by"] = "workflowrun-controller"
		unstructuredResource.SetLabels(labels)
	}

	// Check if resource already exists
	existingResource := &unstructured.Unstructured{}
	existingResource.SetGroupVersionKind(unstructuredResource.GroupVersionKind())

	err := wpClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, existingResource)
	if err != nil {
		if !errors.IsNotFound(err) {
			return fmt.Errorf("failed to get %s %q in namespace %q: %w", kind, name, namespace, err)
		}
		// Resource doesn't exist, create it
		if err := wpClient.Create(ctx, unstructuredResource); err != nil {
			return fmt.Errorf("failed to create %s %q in namespace %q: %w", kind, name, namespace, err)
		}
		logger.Info("created run resource", "kind", kind, "name", name, "namespace", namespace)
	} else {
		// Resource exists, update it
		unstructuredResource.SetResourceVersion(existingResource.GetResourceVersion())
		if err := wpClient.Update(ctx, unstructuredResource); err != nil {
			return fmt.Errorf("failed to update %s %q in namespace %q: %w", kind, name, namespace, err)
		}
		logger.Info("updated run resource", "kind", kind, "name", name, "namespace", namespace)
	}

	// Update status with run resource reference
	workflowRun.Status.RunReference = &openritidevv1alpha1.ResourceReference{
		APIVersion: unstructuredResource.GetAPIVersion(),
		Kind:       unstructuredResource.GetKind(),
		Name:       name,
		Namespace:  namespace,
	}

	return nil
}

// applyRenderedResources applies additional rendered resources (e.g., secrets, configmaps) to the workflow plane.
func (r *Reconciler) applyRenderedResources(
	ctx context.Context,
	workflowRun *openritidevv1alpha1.WorkflowRun,
	resources []workflowpipeline.RenderedResource,
	wpClient client.Client,
) (*[]openritidevv1alpha1.ResourceReference, error) {
	logger := log.FromContext(ctx)

	if len(resources) == 0 {
		return nil, nil
	}

	appliedResources := make([]openritidevv1alpha1.ResourceReference, 0, len(resources))

	for _, res := range resources {
		unstructuredResource := &unstructured.Unstructured{Object: res.Resource}

		// Add labels to track ownership
		labels := unstructuredResource.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		labels["openriti.dev/workflowrun"] = workflowRun.Name
		labels["openriti.dev/workflowrun-namespace"] = workflowRun.Namespace
		labels["openriti.dev/managed-by"] = "workflowrun-controller"
		unstructuredResource.SetLabels(labels)

		existingResource := &unstructured.Unstructured{}
		existingResource.SetGroupVersionKind(unstructuredResource.GroupVersionKind())

		namespace := unstructuredResource.GetNamespace()
		name := unstructuredResource.GetName()
		kind := unstructuredResource.GetKind()

		err := wpClient.Get(ctx, types.NamespacedName{
			Name:      name,
			Namespace: namespace,
		}, existingResource)

		if err != nil {
			if errors.IsNotFound(err) {
				if err := wpClient.Create(ctx, unstructuredResource); err != nil {
					return nil, fmt.Errorf("failed to create %s %q in namespace %q: %w", kind, name, namespace, err)
				}
				logger.Info("created resource", "id", res.ID, "kind", kind, "name", name, "namespace", namespace)
			} else {
				return nil, fmt.Errorf("failed to get %s %q in namespace %q: %w", kind, name, namespace, err)
			}
		} else {
			unstructuredResource.SetResourceVersion(existingResource.GetResourceVersion())
			if err := wpClient.Update(ctx, unstructuredResource); err != nil {
				return nil, fmt.Errorf("failed to update %s %q in namespace %q: %w", kind, name, namespace, err)
			}
			logger.Info("updated resource", "id", res.ID, "kind", kind, "name", name, "namespace", namespace)
		}

		// Track the applied resource for status update
		gvk := unstructuredResource.GroupVersionKind()
		appliedResources = append(appliedResources, openritidevv1alpha1.ResourceReference{
			APIVersion: gvk.GroupVersion().String(),
			Kind:       gvk.Kind,
			Name:       name,
			Namespace:  namespace,
		})
	}

	return &appliedResources, nil
}

func (r *Reconciler) getWorkflowPlaneClient(workflowPlaneResult *controller.WorkflowPlaneResult) (client.Client, error) {
	wpClient, err := workflowPlaneResult.GetK8sClient(r.PlaneClientProvider)
	if err != nil {
		return nil, fmt.Errorf("failed to get workflow plane client: %w", err)
	}
	return wpClient, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Pipeline == nil {
		r.Pipeline = workflowpipeline.NewPipeline(
			workflowpipeline.WithCostLimit(r.CELCostLimit),
			workflowpipeline.WithRenderTimeout(r.RenderTimeout),
		)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&openritidevv1alpha1.WorkflowRun{}).
		Named("workflowrun").
		Complete(r)
}

func convertParameterValuesToStrings(resource map[string]any) map[string]any {
	result := make(map[string]any)

	for key, value := range resource {
		if key == "spec" {
			if spec, ok := value.(map[string]any); ok {
				result[key] = convertSpecParametersToStrings(spec)
			} else {
				result[key] = value
			}
		} else {
			result[key] = value
		}
	}

	return result
}

func convertSpecParametersToStrings(spec map[string]any) map[string]any {
	result := make(map[string]any)

	for key, value := range spec {
		if key == "arguments" {
			if args, ok := value.(map[string]any); ok {
				result[key] = convertArgumentsParametersToStrings(args)
			} else {
				result[key] = value
			}
		} else {
			result[key] = value
		}
	}

	return result
}

func convertArgumentsParametersToStrings(args map[string]any) map[string]any {
	result := make(map[string]any)

	for key, value := range args {
		if key == "parameters" {
			if params, ok := value.([]any); ok {
				result[key] = convertParameterListToStrings(params)
			} else {
				result[key] = value
			}
		} else {
			result[key] = value
		}
	}

	return result
}

func convertParameterListToStrings(params []any) []any {
	result := make([]any, len(params))

	for i, param := range params {
		if paramMap, ok := param.(map[string]any); ok {
			convertedParam := make(map[string]any)
			for k, v := range paramMap {
				if k == "value" {
					convertedParam[k] = convertToString(v)
				} else {
					convertedParam[k] = v
				}
			}
			result[i] = convertedParam
		} else {
			result[i] = param
		}
	}

	return result
}

func convertToString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case int, int32, int64:
		return fmt.Sprintf("%d", v)
	case float32, float64:
		return fmt.Sprintf("%v", v)
	case bool:
		return fmt.Sprintf("%t", v)
	case []any, map[string]any:
		if jsonBytes, err := json.Marshal(v); err == nil {
			return string(jsonBytes)
		}
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// extractServiceAccountName extracts the service account name from the rendered run resource
func extractServiceAccountName(resource map[string]any) (string, error) {
	spec, ok := resource["spec"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("spec not found in rendered resource")
	}

	serviceAccountName, ok := spec["serviceAccountName"].(string)
	if !ok || serviceAccountName == "" {
		return "", fmt.Errorf("serviceAccountName not found in rendered resource spec")
	}

	return serviceAccountName, nil
}

// extractRunResourceNamespace extracts the namespace from rendered resource metadata
func extractRunResourceNamespace(resource map[string]any) (string, error) {
	metadata, ok := resource["metadata"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("metadata not found in rendered resource")
	}

	namespace, ok := metadata["namespace"].(string)
	if !ok || namespace == "" {
		return "", fmt.Errorf("namespace not found in rendered resource metadata")
	}

	return namespace, nil
}

// taskWithOrder holds a task with its execution order for sorting.
type taskWithOrder struct {
	task  openritidevv1alpha1.WorkflowTask
	order int
}

// extractWorkflowTasksFromNodes extracts workflow tasks from the raw node status
// map. It filters nodes by type "Pod" and orders them by the step index in their
// name (e.g., "workflow-name[0].step-name").
func extractWorkflowTasksFromNodes(rawNodes any) []openritidevv1alpha1.WorkflowTask {
	if rawNodes == nil {
		return nil
	}
	nodes, err := runtime.DefaultUnstructuredConverter.ToUnstructured(map[string]any{"nodes": rawNodes})
	if err != nil {
		return nil
	}
	nodes, _, _ = unstructured.NestedMap(nodes, "nodes")

	// Collect Pod nodes with their order index
	tasksWithOrder := make([]taskWithOrder, 0, len(nodes))

	for _, rawNode := range nodes {
		node, ok := rawNode.(map[string]any)
		if !ok {
			continue
		}
		nodeType, _, _ := unstructured.NestedString(node, "type")
		// Only consider Pod nodes - these are the actual step executions
		if nodeType != "Pod" {
			continue
		}
		nodeName, _, _ := unstructured.NestedString(node, "name")
		displayName, _, _ := unstructured.NestedString(node, "displayName")
		phase, _, _ := unstructured.NestedString(node, "phase")
		message, _, _ := unstructured.NestedString(node, "message")

		// Extract order from node name (e.g., "workflow-name[0].step-name" -> 0)
		order := extractArgoStepOrderFromNodeName(nodeName)

		// Extract task name: prefer DisplayName, fallback to parsing node name
		taskName := displayName
		if taskName == "" {
			taskName = extractTaskNameFromArgoNodeName(nodeName)
		}

		task := openritidevv1alpha1.WorkflowTask{
			Name:    taskName,
			Phase:   phase,
			Message: message,
		}

		// Set timestamps if available
		if startedAt, ok := nestedTime(node, "startedAt"); ok {
			task.StartedAt = &startedAt
		}
		if finishedAt, ok := nestedTime(node, "finishedAt"); ok {
			task.CompletedAt = &finishedAt
		}

		tasksWithOrder = append(tasksWithOrder, taskWithOrder{task: task, order: order})
	}

	// Sort by order using insertion sort
	for i := 1; i < len(tasksWithOrder); i++ {
		key := tasksWithOrder[i]
		j := i - 1
		for j >= 0 && tasksWithOrder[j].order > key.order {
			tasksWithOrder[j+1] = tasksWithOrder[j]
			j--
		}
		tasksWithOrder[j+1] = key
	}

	// Extract sorted tasks
	tasks := make([]openritidevv1alpha1.WorkflowTask, len(tasksWithOrder))
	for i, t := range tasksWithOrder {
		tasks[i] = t.task
	}

	return tasks
}

func nestedTime(object map[string]any, field string) (metav1.Time, bool) {
	value, _, err := unstructured.NestedString(object, field)
	if err != nil || value == "" {
		return metav1.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return metav1.Time{}, false
	}
	return metav1.NewTime(parsed), true
}

// extractArgoStepOrderFromNodeName extracts the step order from a node name.
// Node names follow the pattern: "workflow-name[N].step-name" where N is the order.
// Returns -1 if the order cannot be extracted.
func extractArgoStepOrderFromNodeName(nodeName string) int {
	// Find the bracket containing the order number
	startIdx := -1
	endIdx := -1
	for i := len(nodeName) - 1; i >= 0; i-- {
		if nodeName[i] == ']' && endIdx == -1 {
			endIdx = i
		}
		if nodeName[i] == '[' && endIdx != -1 {
			startIdx = i
			break
		}
	}

	if startIdx == -1 || endIdx == -1 || startIdx >= endIdx {
		return -1
	}

	// Parse the number between brackets
	orderStr := nodeName[startIdx+1 : endIdx]
	var order int
	if _, err := fmt.Sscanf(orderStr, "%d", &order); err != nil {
		return -1
	}

	return order
}

// extractTaskNameFromArgoNodeName extracts the task name from an Argo node name.
// Node names follow the pattern: "workflow-name[N].step-name" where step-name is the task name.
// Returns empty string if the pattern doesn't match.
func extractTaskNameFromArgoNodeName(nodeName string) string {
	lastDotIdx := strings.LastIndex(nodeName, ".")
	if lastDotIdx == -1 || lastDotIdx >= len(nodeName)-1 {
		return ""
	}
	return nodeName[lastDotIdx+1:]
}

// checkTTLExpiration checks if the TTL has expired and deletes the WorkflowRun if needed.
// Returns (shouldReturn, result, error) where shouldReturn indicates if the caller should return immediately.
func (r *Reconciler) checkTTLExpiration(
	ctx context.Context,
	wfRun *openritidevv1alpha1.WorkflowRun,
) (bool, ctrl.Result, error) {
	if wfRun.Status.CompletedAt == nil || wfRun.Spec.TTLAfterCompletion == "" {
		return false, ctrl.Result{}, nil
	}

	logger := log.FromContext(ctx)
	ttlDuration, err := cmdutil.ParseDuration(wfRun.Spec.TTLAfterCompletion)
	if err != nil {
		logger.Error(err, "Invalid TTL duration", "ttl", wfRun.Spec.TTLAfterCompletion)
		return false, ctrl.Result{}, nil
	}

	expirationTime := wfRun.Status.CompletedAt.Add(ttlDuration)
	if time.Now().After(expirationTime) {
		logger.Info("TTL expired, deleting WorkflowRun",
			"completedAt", wfRun.Status.CompletedAt.Time,
			"ttl", wfRun.Spec.TTLAfterCompletion,
			"expiredAt", expirationTime)
		if err := r.Delete(ctx, wfRun); err != nil {
			if !errors.IsNotFound(err) {
				return true, ctrl.Result{}, err
			}
		}
		return true, ctrl.Result{}, nil
	}

	// Requeue to check again when TTL expires
	requeueAfter := time.Until(expirationTime)
	if requeueAfter > 0 {
		logger.V(1).Info("Requeuing for TTL check", "requeueAfter", requeueAfter)
		return true, ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	return false, ctrl.Result{}, nil
}

// setStartedAtIfNeeded sets StartedAt when the controller starts processing the workflow run, if it hasn't been set already.
func setStartedAtIfNeeded(cwRun *openritidevv1alpha1.WorkflowRun) {
	if cwRun.Status.StartedAt != nil {
		return
	}
	now := metav1.Now()
	cwRun.Status.StartedAt = &now
}

// setCompletedAtIfNeeded sets the CompletedAt timestamp when the workflow completes.
func setCompletedAtIfNeeded(wfRun *openritidevv1alpha1.WorkflowRun) {
	if wfRun.Status.CompletedAt != nil {
		return
	}

	now := metav1.Now()
	wfRun.Status.CompletedAt = &now
	log.Log.Info("Workflow completed", "completedAt", now, "workflowrun", wfRun.Name)
}
