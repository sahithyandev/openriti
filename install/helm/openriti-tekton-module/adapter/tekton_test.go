// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func newTestTektonBackend() *TektonBackend {
	scheme := runtime.NewScheme()
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		pipelineRunGVR: "PipelineRunList",
	})
	return NewTektonBackend(dynamicClient, kubefake.NewSimpleClientset(), "workflow-plane")
}

func testPipelineRun() map[string]any {
	return map[string]any{
		"apiVersion": "tekton.dev/v1",
		"kind":       "PipelineRun",
		"metadata":   map[string]any{"name": "sample", "namespace": "builds"},
		"spec": map[string]any{
			"pipelineSpec": map[string]any{
				"params": []any{
					map[string]any{"name": "revision", "type": "string"},
					map[string]any{"name": "build-env", "type": "string"},
				},
				"tasks": []any{},
			},
			"params": []any{
				map[string]any{"name": "revision", "value": "main"},
				map[string]any{"name": "build-env", "value": []any{}},
			},
		},
	}
}

func TestTektonPrepareRequiresPipelineRunAndAppliesParameters(t *testing.T) {
	backend := newTestTektonBackend()
	obj, namespace, err := backend.prepare(RunInput{RunTemplate: testPipelineRun(), Parameters: map[string]string{"revision": "abc123", "image": "example/image:tag"}})
	require.NoError(t, err)
	require.Equal(t, "builds", namespace)
	params, found, err := unstructured.NestedSlice(obj.Object, "spec", "params")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "abc123", params[0].(map[string]any)["value"])
	require.Equal(t, "[]", params[1].(map[string]any)["value"])
	require.Equal(t, "image", params[2].(map[string]any)["name"])

	_, _, err = backend.prepare(RunInput{RunTemplate: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow"}})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestTektonCreateIsIdempotentAndRejectsDifferentContent(t *testing.T) {
	backend := newTestTektonBackend()
	input := RunInput{WorkflowRunUID: "workflow-uid", RunTemplate: testPipelineRun()}
	first, existed, err := backend.Create(context.Background(), input)
	require.NoError(t, err)
	require.False(t, existed)
	require.Equal(t, tektonRunName(input.WorkflowRunUID), first.RunRef)

	second, existed, err := backend.Create(context.Background(), input)
	require.NoError(t, err)
	require.True(t, existed)
	require.Equal(t, first.RunRef, second.RunRef)

	input.Parameters = map[string]string{"revision": "different"}
	_, _, err = backend.Create(context.Background(), input)
	require.ErrorIs(t, err, ErrConflict)
}

func TestTektonStateMapsPipelineRunConditions(t *testing.T) {
	for _, test := range []struct{ condition, want string }{
		{"True", "Succeeded"}, {"False", "Failed"}, {"Unknown", "Running"},
	} {
		run := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Succeeded", "status": test.condition}}}}}
		require.Equal(t, test.want, tektonState(run), "condition %s", test.condition)
	}
}
