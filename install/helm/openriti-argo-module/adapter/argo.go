// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	argoworkflow "github.com/openriti-platform/openriti/install/helm/openchoreo-argo-module/adapter/argotypes/workflow/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const (
	workflowRunUIDAnnotation  = "openchoreo.dev/workflowrun-uid"
	workflowContentAnnotation = "openchoreo.dev/content-sha256"
	argoWorkflowLabel         = "workflows.argoproj.io/workflow"
)

var workflowGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "workflows"}

type ArgoBackend struct {
	dynamic   dynamic.Interface
	kube      kubernetes.Interface
	namespace string
}

func NewArgoBackend(dynamicClient dynamic.Interface, kubeClient kubernetes.Interface, namespace string) *ArgoBackend {
	return &ArgoBackend{dynamic: dynamicClient, kube: kubeClient, namespace: namespace}
}

func (b *ArgoBackend) Validate(ctx context.Context, input RunInput) error {
	workflow, err := b.workflow(input)
	if err != nil {
		return err
	}
	workflow.SetName("oc-validation")
	workflow.SetNamespace(b.namespace)
	native := &unstructured.Unstructured{Object: input.RunTemplate}
	native.SetName(workflow.Name)
	native.SetNamespace(workflow.Namespace)
	_, err = b.dynamic.Resource(workflowGVR).Namespace(b.namespace).Create(ctx, native, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

func (b *ArgoBackend) workflow(input RunInput) (*argoworkflow.Workflow, error) {
	if input.RunTemplate == nil {
		return nil, fmt.Errorf("%w: runTemplate is required", ErrInvalid)
	}
	if input.RunTemplate["apiVersion"] != "argoproj.io/v1alpha1" || input.RunTemplate["kind"] != "Workflow" {
		return nil, fmt.Errorf("%w: runTemplate must be an argoproj.io/v1alpha1 Workflow", ErrInvalid)
	}
	if _, found, _ := unstructured.NestedMap(input.RunTemplate, "spec"); !found {
		return nil, fmt.Errorf("%w: runTemplate.spec is required", ErrInvalid)
	}
	if err := normalizeArgoParameterValues(input.RunTemplate); err != nil {
		return nil, fmt.Errorf("%w: normalize Argo Workflow parameter values: %v", ErrInvalid, err)
	}
	raw, err := json.Marshal(input.RunTemplate)
	if err != nil {
		return nil, fmt.Errorf("%w: encode runTemplate: %v", ErrInvalid, err)
	}
	workflow := &argoworkflow.Workflow{}
	if err := json.Unmarshal(raw, workflow); err != nil {
		return nil, fmt.Errorf("%w: decode Argo Workflow: %v", ErrInvalid, err)
	}
	for key, value := range input.Parameters {
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("%w: parameter names must not be empty", ErrInvalid)
		}
		setWorkflowParameter(workflow, key, value)
		setNativeWorkflowParameter(input.RunTemplate, key, value)
	}
	return workflow, nil
}

// normalizeArgoParameterValues encodes non-string parameter values as JSON strings.
// Workflow templates may naturally produce arrays or objects, while Argo Workflow
// parameters use AnyString values.
func normalizeArgoParameterValues(value any) error {
	switch node := value.(type) {
	case map[string]any:
		if parameters, ok := node["parameters"].([]any); ok {
			for _, rawParameter := range parameters {
				parameter, ok := rawParameter.(map[string]any)
				if !ok {
					continue
				}
				parameterValue, found := parameter["value"]
				if !found || parameterValue == nil {
					continue
				}
				if _, isString := parameterValue.(string); isString {
					continue
				}
				encoded, err := json.Marshal(parameterValue)
				if err != nil {
					return fmt.Errorf("encode parameter %q value: %w", parameter["name"], err)
				}
				parameter["value"] = string(encoded)
			}
		}
		for _, child := range node {
			if err := normalizeArgoParameterValues(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range node {
			if err := normalizeArgoParameterValues(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func setWorkflowParameter(workflow *argoworkflow.Workflow, name, value string) {
	for i := range workflow.Spec.Arguments.Parameters {
		if workflow.Spec.Arguments.Parameters[i].Name == name {
			parameterValue := argoworkflow.AnyString(value)
			workflow.Spec.Arguments.Parameters[i].Value = &parameterValue
			return
		}
	}
	parameterValue := argoworkflow.AnyString(value)
	workflow.Spec.Arguments.Parameters = append(workflow.Spec.Arguments.Parameters, argoworkflow.Parameter{Name: name, Value: &parameterValue})
}

func setNativeWorkflowParameter(workflow map[string]any, name, value string) {
	params, _, _ := unstructured.NestedSlice(workflow, "spec", "arguments", "parameters")
	for i, raw := range params {
		param, ok := raw.(map[string]any)
		if !ok || param["name"] != name {
			continue
		}
		param["value"] = value
		params[i] = param
		_ = unstructured.SetNestedSlice(workflow, params, "spec", "arguments", "parameters")
		return
	}
	params = append(params, map[string]any{"name": name, "value": value})
	_ = unstructured.SetNestedSlice(workflow, params, "spec", "arguments", "parameters")
}

func (b *ArgoBackend) Create(ctx context.Context, input RunInput) (CreateRunResponse, bool, error) {
	workflow, err := b.workflow(input)
	if err != nil {
		return CreateRunResponse{}, false, err
	}
	uid := input.WorkflowRunUID
	name := runName(uid)
	workflow.SetName(name)
	workflow.SetNamespace(b.namespace)
	labelsMap := workflow.GetLabels()
	if labelsMap == nil {
		labelsMap = map[string]string{}
	}
	labelsMap["openchoreo.dev/workflowrun"] = name
	workflow.SetLabels(labelsMap)
	annotations := workflow.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[workflowRunUIDAnnotation] = uid
	payload, _ := json.Marshal(struct {
		Template   map[string]any    `json:"template"`
		Parameters map[string]string `json:"parameters"`
	}{input.RunTemplate, input.Parameters})
	digest := sha256.Sum256(payload)
	annotations[workflowContentAnnotation] = hex.EncodeToString(digest[:])
	workflow.SetAnnotations(annotations)
	resourceObject := &unstructured.Unstructured{Object: input.RunTemplate}
	resourceObject.SetName(workflow.Name)
	resourceObject.SetNamespace(workflow.Namespace)
	resourceObject.SetLabels(workflow.Labels)
	resourceObject.SetAnnotations(workflow.Annotations)
	resource := b.dynamic.Resource(workflowGVR).Namespace(b.namespace)
	created, err := resource.Create(ctx, resourceObject, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return CreateRunResponse{}, false, err
		}
		created, err = resource.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return CreateRunResponse{}, false, err
		}
		if created.GetAnnotations()[workflowRunUIDAnnotation] != uid || created.GetAnnotations()[workflowContentAnnotation] != annotations[workflowContentAnnotation] {
			return CreateRunResponse{}, false, fmt.Errorf("%w: workflowRunUid is already associated with different run content", ErrConflict)
		}
		return createResponse(created, name), true, nil
	}
	return createResponse(created, name), false, nil
}

func createResponse(w *unstructured.Unstructured, ref string) CreateRunResponse {
	created := w.GetCreationTimestamp().Time
	if created.IsZero() {
		created = time.Now().UTC()
	}
	return CreateRunResponse{RunRef: ref, State: normalizePhase(nestedString(w.Object, "status", "phase")), CreatedAt: created}
}
func runName(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return "oc-" + hex.EncodeToString(sum[:16])
}

func (b *ArgoBackend) get(ctx context.Context, ref string) (*unstructured.Unstructured, error) {
	if ref != runNameFromRef(ref) {
		return nil, ErrNotFound
	}
	w, err := b.dynamic.Resource(workflowGVR).Namespace(b.namespace).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if w.GetAnnotations()[workflowRunUIDAnnotation] == "" {
		return nil, ErrNotFound
	}
	return w, nil
}
func runNameFromRef(ref string) string {
	if len(ref) != 35 || !strings.HasPrefix(ref, "oc-") {
		return ""
	}
	if _, err := hex.DecodeString(ref[3:]); err != nil {
		return ""
	}
	return ref
}

func (b *ArgoBackend) Get(ctx context.Context, ref string) (RunStatus, error) {
	w, err := b.get(ctx, ref)
	if err != nil {
		return RunStatus{}, err
	}
	raw, err := json.Marshal(w.Object)
	if err != nil {
		return RunStatus{}, err
	}
	workflow := &argoworkflow.Workflow{}
	if err := json.Unmarshal(raw, workflow); err != nil {
		return RunStatus{}, err
	}
	result := RunStatus{RunRef: ref, State: normalizePhase(string(workflow.Status.Phase)), Message: workflow.Status.Message, Tasks: []TaskStatus{}}
	if !workflow.Status.StartedAt.IsZero() {
		started := workflow.Status.StartedAt.Time
		result.StartedAt = &started
	}
	if !workflow.Status.FinishedAt.IsZero() {
		completed := workflow.Status.FinishedAt.Time
		result.CompletedAt = &completed
	}
	type node struct {
		name  string
		task  TaskStatus
		order int
	}
	ordered := []node{}
	for _, n := range workflow.Status.Nodes {
		if n.Type != argoworkflow.NodeTypePod {
			continue
		}
		display := n.DisplayName
		if display == "" {
			display = n.Name
		}
		taskName := display
		if i := strings.LastIndex(taskName, "."); i >= 0 {
			taskName = taskName[i+1:]
		}
		if taskName == "" {
			continue
		}
		var started, finished *time.Time
		if !n.StartedAt.IsZero() {
			value := n.StartedAt.Time
			started = &value
		}
		if !n.FinishedAt.IsZero() {
			value := n.FinishedAt.Time
			finished = &value
		}
		ordered = append(ordered, node{name: display, order: argoNodeOrder(n.Name), task: TaskStatus{Name: taskName, State: normalizePhase(string(n.Phase)), Message: n.Message, StartedAt: started, CompletedAt: finished}})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].order != ordered[j].order {
			return ordered[i].order < ordered[j].order
		}
		return ordered[i].name < ordered[j].name
	})
	for _, n := range ordered {
		result.Tasks = append(result.Tasks, n.task)
	}
	return result, nil
}

func argoNodeOrder(name string) int {
	start := strings.IndexByte(name, '[')
	end := strings.IndexByte(name, ']')
	if start < 0 || end <= start+1 {
		return int(^uint(0) >> 1)
	}
	order, err := strconv.Atoi(name[start+1 : end])
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return order
}
func normalizePhase(phase string) string {
	switch strings.ToLower(phase) {
	case "pending", "":
		return "Pending"
	case "running":
		return "Running"
	case "succeeded":
		return "Succeeded"
	case "failed", "error":
		return "Failed"
	case "terminated", "cancelled", "canceled":
		return "Cancelled"
	default:
		return "Unknown"
	}
}
func nestedString(m map[string]any, fields ...string) string {
	v, _, _ := unstructured.NestedString(m, fields...)
	return v
}
func nestedTime(m map[string]any, fields ...string) *time.Time {
	value := nestedString(m, fields...)
	if value == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	return &t
}

func (b *ArgoBackend) pods(ctx context.Context, ref, task string) ([]corev1.Pod, error) {
	w, err := b.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	list, err := b.kube.CoreV1().Pods(b.namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{argoWorkflowLabel: w.GetName()}.AsSelector().String()})
	if err != nil {
		return nil, err
	}
	if task == "" {
		return list.Items, nil
	}
	selected := []corev1.Pod{}
	for _, p := range list.Items {
		node := p.Annotations["workflows.argoproj.io/node-name"]
		if strings.HasSuffix(node, "."+task) || node == task || p.Name == task {
			selected = append(selected, p)
		}
	}
	if len(selected) == 0 {
		return nil, ErrNotFound
	}
	return selected, nil
}

func (b *ArgoBackend) Logs(ctx context.Context, ref string, q QueryRequest) (QueryResponse, error) {
	pods, err := b.pods(ctx, ref, q.TaskName)
	if err != nil {
		return QueryResponse{}, err
	}
	entries := []map[string]any{}
	limit := q.Limit
	if limit == 0 {
		limit = 500
	}
	if limit < 1 || limit > 5000 {
		return QueryResponse{}, ErrInvalid
	}
	for _, pod := range pods {
		for _, container := range pod.Spec.Containers {
			options := &corev1.PodLogOptions{Container: container.Name, Timestamps: true}
			if q.SinceTime != nil {
				seconds := int64(time.Since(*q.SinceTime).Seconds())
				if seconds < 0 {
					seconds = 0
				}
				options.SinceSeconds = &seconds
			}
			stream, err := b.kube.CoreV1().Pods(b.namespace).GetLogs(pod.Name, options).Stream(ctx)
			if err != nil {
				return QueryResponse{}, err
			}
			data, readErr := io.ReadAll(stream)
			_ = stream.Close()
			if readErr != nil {
				return QueryResponse{}, readErr
			}
			for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
				if line == "" {
					continue
				}
				ts, msg, ok := strings.Cut(line, " ")
				entry := map[string]any{"taskName": taskForPod(pod), "stream": "combined", "message": line}
				if ok {
					if parsed, e := time.Parse(time.RFC3339Nano, ts); e == nil {
						entry["timestamp"] = parsed
						entry["message"] = msg
					}
				}
				entries = append(entries, entry)
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return fmt.Sprint(entries[i]["timestamp"]) < fmt.Sprint(entries[j]["timestamp"]) })
	start, end, next, err := pageBounds(q, len(entries))
	if err != nil {
		return QueryResponse{}, err
	}
	return QueryResponse{Entries: entries[start:end], ContinuationToken: next}, nil
}
func taskForPod(p corev1.Pod) string {
	n := p.Annotations["workflows.argoproj.io/node-name"]
	if i := strings.LastIndex(n, "."); i >= 0 {
		return n[i+1:]
	}
	return p.Name
}

func (b *ArgoBackend) Events(ctx context.Context, ref string, q QueryRequest) (QueryResponse, error) {
	pods, err := b.pods(ctx, ref, q.TaskName)
	if err != nil {
		return QueryResponse{}, err
	}
	entries := []map[string]any{}
	for _, pod := range pods {
		list, err := b.kube.CoreV1().Events(b.namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.uid=" + string(pod.UID)})
		if err != nil {
			return QueryResponse{}, err
		}
		for _, event := range list.Items {
			stamp := event.EventTime.Time
			if stamp.IsZero() {
				stamp = event.LastTimestamp.Time
			}
			if q.SinceTime != nil && stamp.Before(*q.SinceTime) {
				continue
			}
			entries = append(entries, map[string]any{"timestamp": stamp, "taskName": taskForPod(pod), "type": string(event.Type), "reason": event.Reason, "message": event.Message})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return fmt.Sprint(entries[i]["timestamp"]) < fmt.Sprint(entries[j]["timestamp"]) })
	start, end, next, err := pageBounds(q, len(entries))
	if err != nil {
		return QueryResponse{}, err
	}
	return QueryResponse{Entries: entries[start:end], ContinuationToken: next}, nil
}

func (b *ArgoBackend) Cancel(ctx context.Context, ref string) (bool, error) {
	w, err := b.get(ctx, ref)
	if err != nil {
		return false, err
	}
	phase := normalizePhase(nestedString(w.Object, "status", "phase"))
	if phase == "Succeeded" || phase == "Failed" || phase == "Cancelled" {
		return true, nil
	}
	_, err = b.dynamic.Resource(workflowGVR).Namespace(b.namespace).Patch(ctx, ref, types.MergePatchType, []byte(`{"spec":{"shutdown":"Stop"}}`), metav1.PatchOptions{})
	return false, err
}
func (b *ArgoBackend) Delete(ctx context.Context, ref string) error {
	_, err := b.get(ctx, ref)
	if err != nil {
		if apierrors.IsNotFound(err) || errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	err = b.dynamic.Resource(workflowGVR).Namespace(b.namespace).Delete(ctx, ref, metav1.DeleteOptions{})
	return err
}
