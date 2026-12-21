// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type stubBackend struct{}

func (stubBackend) Validate(context.Context, RunInput) error { return nil }
func (stubBackend) Create(context.Context, RunInput) (CreateRunResponse, bool, error) {
	return CreateRunResponse{}, false, nil
}
func (stubBackend) Get(context.Context, string) (RunStatus, error) { return RunStatus{}, nil }
func (stubBackend) Logs(context.Context, string, QueryRequest) (QueryResponse, error) {
	return QueryResponse{Available: true, Entries: []map[string]any{}}, nil
}
func (stubBackend) Cancel(context.Context, string) (bool, error) { return false, nil }
func (stubBackend) Delete(context.Context, string) error         { return nil }

func TestOptionalOperationAndAvailableEmptyLogsWireShape(t *testing.T) {
	server := NewServer(nil, []string{"logs", "cancel", "delete"}, stubBackend{})
	events := httptest.NewRecorder()
	server.Handler().ServeHTTP(events, httptest.NewRequest(http.MethodPost, apiPrefix+"/workflow-runs/ref/events/query", nil))
	if events.Code != http.StatusNotImplemented {
		t.Fatalf("events status=%d, want 501", events.Code)
	}
	var errorBody map[string]any
	if err := json.Unmarshal(events.Body.Bytes(), &errorBody); err != nil {
		t.Fatal(err)
	}
	if errorBody["title"] != "notImplemented" {
		t.Fatalf("events error body=%v", errorBody)
	}

	logs := httptest.NewRecorder()
	server.Handler().ServeHTTP(logs, httptest.NewRequest(http.MethodPost, apiPrefix+"/workflow-runs/ref/logs/query", nil))
	if logs.Code != http.StatusBadRequest {
		t.Fatalf("malformed logs request status=%d, want 400", logs.Code)
	}
	response, err := json.Marshal(QueryResponse{Available: true, Entries: []map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(response, &body); err != nil {
		t.Fatal(err)
	}
	entries, ok := body["entries"].([]any)
	if !ok || len(entries) != 0 || body["available"] != true {
		t.Fatalf("available empty log result has incorrect wire shape: %s", response)
	}
}
