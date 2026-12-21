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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const tektonUIDAnnotation = "openchoreo.dev/workflowrun-uid"
const tektonHashAnnotation = "openchoreo.dev/content-sha256"

var pipelineRunGVR = schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "pipelineruns"}

type TektonBackend struct {
	dynamic   dynamic.Interface
	kube      kubernetes.Interface
	namespace string
}

func NewTektonBackend(d dynamic.Interface, k kubernetes.Interface, namespace string) *TektonBackend {
	return &TektonBackend{dynamic: d, kube: k, namespace: namespace}
}

func (b *TektonBackend) prepare(input RunInput) (*unstructured.Unstructured, string, error) {
	if input.RunTemplate == nil || input.RunTemplate["apiVersion"] != "tekton.dev/v1" || input.RunTemplate["kind"] != "PipelineRun" {
		return nil, "", fmt.Errorf("%w: runTemplate must be a tekton.dev/v1 PipelineRun", ErrInvalid)
	}
	obj := (&unstructured.Unstructured{Object: input.RunTemplate}).DeepCopy()
	if _, found, _ := unstructured.NestedMap(obj.Object, "spec"); !found {
		return nil, "", fmt.Errorf("%w: runTemplate.spec is required", ErrInvalid)
	}
	namespace := obj.GetNamespace()
	if namespace == "" {
		namespace = b.namespace
	}
	if namespace == "" {
		return nil, "", fmt.Errorf("%w: PipelineRun namespace is required", ErrInvalid)
	}
	obj.SetNamespace(namespace)
	pipelineParams, _, _ := unstructured.NestedSlice(obj.Object, "spec", "pipelineSpec", "params")
	paramTypes := make(map[string]string, len(pipelineParams))
	for _, raw := range pipelineParams {
		param, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := param["name"].(string)
		paramType, _ := param["type"].(string)
		paramTypes[name] = paramType
	}
	params, _, _ := unstructured.NestedSlice(obj.Object, "spec", "params")
	for i, raw := range params {
		param, ok := raw.(map[string]any)
		if !ok || paramTypes[fmt.Sprint(param["name"])] != "string" {
			continue
		}
		value, found := param["value"]
		if !found || value == nil {
			continue
		}
		if _, ok := value.(string); ok {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, "", fmt.Errorf("%w: encode PipelineRun parameter %q: %v", ErrInvalid, param["name"], err)
		}
		param["value"] = string(encoded)
		params[i] = param
	}
	for key, value := range input.Parameters {
		if strings.TrimSpace(key) == "" {
			return nil, "", fmt.Errorf("%w: parameter names must not be empty", ErrInvalid)
		}
		found := false
		for i, raw := range params {
			p, ok := raw.(map[string]any)
			if ok && p["name"] == key {
				p["value"] = value
				params[i] = p
				found = true
				break
			}
		}
		if !found {
			params = append(params, map[string]any{"name": key, "value": value})
		}
	}
	if len(params) > 0 {
		_ = unstructured.SetNestedSlice(obj.Object, params, "spec", "params")
	}
	return obj, namespace, nil
}

func (b *TektonBackend) Validate(ctx context.Context, input RunInput) error {
	obj, ns, err := b.prepare(input)
	if err != nil {
		return err
	}
	obj.SetName("oc-validation")
	_, err = b.dynamic.Resource(pipelineRunGVR).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

func (b *TektonBackend) Create(ctx context.Context, input RunInput) (CreateRunResponse, bool, error) {
	obj, ns, err := b.prepare(input)
	if err != nil {
		return CreateRunResponse{}, false, err
	}
	if strings.TrimSpace(input.WorkflowRunUID) == "" {
		return CreateRunResponse{}, false, fmt.Errorf("%w: workflowRunUid is required", ErrInvalid)
	}
	name := tektonRunName(input.WorkflowRunUID)
	obj.SetName(name)
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels["openchoreo.dev/workflowrun"] = name
	obj.SetLabels(labels)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[tektonUIDAnnotation] = input.WorkflowRunUID
	payload, _ := json.Marshal(struct {
		Template   map[string]any    `json:"template"`
		Parameters map[string]string `json:"parameters"`
	}{input.RunTemplate, input.Parameters})
	digest := sha256.Sum256(payload)
	annotations[tektonHashAnnotation] = hex.EncodeToString(digest[:])
	obj.SetAnnotations(annotations)
	r := b.dynamic.Resource(pipelineRunGVR).Namespace(ns)
	created, err := r.Create(ctx, obj, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = r.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return CreateRunResponse{}, false, err
		}
		if created.GetAnnotations()[tektonUIDAnnotation] != input.WorkflowRunUID || created.GetAnnotations()[tektonHashAnnotation] != annotations[tektonHashAnnotation] {
			return CreateRunResponse{}, false, ErrConflict
		}
		return tektonResponse(created, name), true, nil
	}
	if err != nil {
		return CreateRunResponse{}, false, err
	}
	return tektonResponse(created, name), false, nil
}
func tektonRunName(uid string) string {
	h := sha256.Sum256([]byte(uid))
	return "oc-" + hex.EncodeToString(h[:16])
}
func tektonResponse(o *unstructured.Unstructured, ref string) CreateRunResponse {
	t := o.GetCreationTimestamp().Time
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return CreateRunResponse{RunRef: ref, State: tektonState(o), CreatedAt: t}
}

func (b *TektonBackend) get(ctx context.Context, ref string) (*unstructured.Unstructured, error) {
	if len(ref) != 35 || !strings.HasPrefix(ref, "oc-") {
		return nil, ErrNotFound
	}
	if _, err := hex.DecodeString(ref[3:]); err != nil {
		return nil, ErrNotFound
	}
	items, err := b.dynamic.Resource(pipelineRunGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: "openchoreo.dev/workflowrun=" + ref})
	if err != nil {
		return nil, err
	}
	for i := range items.Items {
		if items.Items[i].GetAnnotations()[tektonUIDAnnotation] != "" {
			return &items.Items[i], nil
		}
	}
	return nil, ErrNotFound
}
func tektonState(o *unstructured.Unstructured) string {
	cs, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range cs {
		c, ok := raw.(map[string]any)
		if !ok || c["type"] != "Succeeded" {
			continue
		}
		switch fmt.Sprint(c["status"]) {
		case "True":
			return "Succeeded"
		case "False":
			if strings.Contains(strings.ToLower(fmt.Sprint(c["reason"])), "cancel") {
				return "Cancelled"
			}
			return "Failed"
		default:
			return "Running"
		}
	}
	if _, ok, _ := unstructured.NestedString(o.Object, "status", "startTime"); ok {
		return "Running"
	}
	return "Pending"
}
func readTime(o map[string]any, fields ...string) *time.Time {
	s, ok, _ := unstructured.NestedString(o, fields...)
	if !ok {
		return nil
	}
	t, e := time.Parse(time.RFC3339Nano, s)
	if e != nil {
		return nil
	}
	return &t
}
func (b *TektonBackend) Get(ctx context.Context, ref string) (RunStatus, error) {
	o, e := b.get(ctx, ref)
	if e != nil {
		return RunStatus{}, e
	}
	status := RunStatus{RunRef: ref, State: tektonState(o), StartedAt: readTime(o.Object, "status", "startTime"), CompletedAt: readTime(o.Object, "status", "completionTime"), Tasks: []TaskStatus{}}
	cs, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range cs {
		c, ok := raw.(map[string]any)
		if ok && c["type"] == "Succeeded" {
			status.Message, _ = c["message"].(string)
		}
	}
	children, _, _ := unstructured.NestedSlice(o.Object, "status", "childReferences")
	for _, raw := range children {
		ch, ok := raw.(map[string]any)
		if !ok || ch["kind"] != "TaskRun" {
			continue
		}
		name, _ := ch["name"].(string)
		task, _ := ch["pipelineTaskName"].(string)
		if task == "" {
			task = name
		}
		gvr := schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "taskruns"}
		tr, err := b.dynamic.Resource(gvr).Namespace(o.GetNamespace()).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		state := "Pending"
		msg := ""
		tcs, _, _ := unstructured.NestedSlice(tr.Object, "status", "conditions")
		for _, r := range tcs {
			c, ok := r.(map[string]any)
			if !ok || c["type"] != "Succeeded" {
				continue
			}
			v := fmt.Sprint(c["status"])
			reason := strings.ToLower(fmt.Sprint(c["reason"]))
			if v == "True" {
				state = "Succeeded"
			} else if v == "False" {
				state = "Failed"
				if strings.Contains(reason, "cancel") {
					state = "Cancelled"
				}
			} else {
				state = "Running"
			}
			msg, _ = c["message"].(string)
		}
		status.Tasks = append(status.Tasks, TaskStatus{Name: task, State: state, Message: msg, StartedAt: readTime(tr.Object, "status", "startTime"), CompletedAt: readTime(tr.Object, "status", "completionTime")})
	}
	return status, nil
}

func (b *TektonBackend) query(ctx context.Context, ref string, q QueryRequest, logs bool) (QueryResponse, error) {
	o, e := b.get(ctx, ref)
	if e != nil {
		return QueryResponse{}, e
	}
	pods, e := b.kube.CoreV1().Pods(o.GetNamespace()).List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineRun=" + o.GetName()})
	if e != nil {
		return QueryResponse{}, e
	}
	entries := []map[string]any{}
	for _, p := range pods.Items {
		if q.TaskName != "" && p.Labels["tekton.dev/pipelineTask"] != q.TaskName {
			continue
		}
		if logs {
			for _, c := range p.Spec.Containers {
				opts := &corev1.PodLogOptions{Container: c.Name}
				if q.SinceTime != nil {
					t := metav1.NewTime(*q.SinceTime)
					opts.SinceTime = &t
				}
				data, err := b.kube.CoreV1().Pods(p.Namespace).GetLogs(p.Name, opts).DoRaw(ctx)
				if err != nil {
					continue
				}
				for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
					if line != "" {
						entries = append(entries, map[string]any{"taskName": p.Labels["tekton.dev/pipelineTask"], "stream": "combined", "message": line})
					}
				}
			}
		} else {
			evs, err := b.kube.CoreV1().Events(p.Namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.name=" + p.Name})
			if err != nil {
				continue
			}
			for _, ev := range evs.Items {
				entries = append(entries, map[string]any{"taskName": p.Labels["tekton.dev/pipelineTask"], "type": ev.Type, "reason": ev.Reason, "message": ev.Message, "timestamp": ev.LastTimestamp.Time})
			}
		}
	}
	start, end, next, err := pageBounds(q, len(entries))
	if err != nil {
		return QueryResponse{}, err
	}
	return QueryResponse{Entries: entries[start:end], ContinuationToken: next}, nil
}
func (b *TektonBackend) Logs(ctx context.Context, r string, q QueryRequest) (QueryResponse, error) {
	return b.query(ctx, r, q, true)
}
func (b *TektonBackend) Events(ctx context.Context, r string, q QueryRequest) (QueryResponse, error) {
	return b.query(ctx, r, q, false)
}
func (b *TektonBackend) Cancel(ctx context.Context, ref string) (bool, error) {
	o, e := b.get(ctx, ref)
	if e != nil {
		return false, e
	}
	state := tektonState(o)
	if state == "Succeeded" || state == "Failed" || state == "Cancelled" {
		return true, nil
	}
	_, e = b.dynamic.Resource(pipelineRunGVR).Namespace(o.GetNamespace()).Patch(ctx, o.GetName(), types.MergePatchType, []byte(`{"spec":{"status":"Cancelled"}}`), metav1.PatchOptions{})
	return false, e
}
func (b *TektonBackend) Delete(ctx context.Context, ref string) error {
	o, e := b.get(ctx, ref)
	if e != nil {
		if errors.Is(e, ErrNotFound) {
			return nil
		}
		return e
	}
	return b.dynamic.Resource(pipelineRunGVR).Namespace(o.GetNamespace()).Delete(ctx, o.GetName(), metav1.DeleteOptions{})
}
