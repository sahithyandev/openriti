// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/client-go/kubernetes/fake"
)

func testBackend(t *testing.T, handler http.Handler) *GitHubBackend {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	backend, err := NewGitHubBackend(GitHubConfig{APIURL: server.URL, AppID: "123", InstallationID: "456", PrivateKey: privateKey, HTTPClient: server.Client(), Ledger: newMemoryLedger()})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func validInput() RunInput {
	return RunInput{WorkflowRunUID: "run-uid-1", RunTemplate: map[string]any{"owner": "acme", "repository": "service", "workflow": "build.yml", "ref": "main", "inputs": map[string]any{"imageTag": "stable"}}, Parameters: map[string]string{"imageTag": "release"}}
}

func TestCreateIsIdempotentAndRejectsChangedContent(t *testing.T) {
	created := false
	var displayTitle string
	backend := testBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/456/access_tokens" {
			json.NewEncoder(w).Encode(map[string]any{"token": "installation-token", "expires_at": time.Now().Add(time.Hour)})
			return
		}
		if r.Header.Get("Authorization") != "Bearer installation-token" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/workflows/build.yml"):
			json.NewEncoder(w).Encode(map[string]any{"path": ".github/workflows/build.yml", "state": "active"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/.github/workflows/build.yml"):
			workflow := `name: Build
run-name: OpenChoreo-${{ inputs.openchoreoWorkflowRunUid }}-${{ inputs.openchoreoContentHash }}
on:
  workflow_dispatch:
    inputs:
      openchoreoWorkflowRunUid: {required: true, type: string}
      openchoreoContentHash: {required: true, type: string}
      imageTag: {required: true, type: string}
jobs: {}`
			json.NewEncoder(w).Encode(map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(workflow))})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/workflows/build.yml/runs"):
			if created {
				json.NewEncoder(w).Encode(workflowList{WorkflowRuns: []workflowRun{{ID: 42, DisplayTitle: displayTitle, Status: "in_progress", CreatedAt: time.Now()}}})
			} else {
				json.NewEncoder(w).Encode(workflowList{WorkflowRuns: []workflowRun{}})
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runs/42"):
			json.NewEncoder(w).Encode(workflowRun{ID: 42, Status: "in_progress", CreatedAt: time.Now()})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/actions/runs/42/jobs"):
			json.NewEncoder(w).Encode(jobsList{Jobs: []workflowJob{}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dispatches"):
			var request struct {
				Inputs map[string]string `json:"inputs"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.Inputs["imageTag"] != "release" {
				t.Errorf("parameters did not override template input: %#v", request.Inputs)
			}
			displayTitle = runName(request.Inputs[uidInput], request.Inputs[hashInput])
			created = true
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(workflowResponse{WorkflowRunID: 42})
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	first, existed, err := backend.Create(context.Background(), validInput())
	if err != nil {
		t.Fatal(err)
	}
	if existed {
		t.Fatal("first create reported an existing run")
	}
	if first.State != "Pending" {
		t.Fatalf("state=%s, want Pending", first.State)
	}
	second, existed, err := backend.Create(context.Background(), validInput())
	if err != nil {
		t.Fatal(err)
	}
	if !existed || second.RunRef != first.RunRef {
		t.Fatalf("retry did not resolve the same run: %#v %#v", first, second)
	}
	changed := validInput()
	changed.Parameters["imageTag"] = "different"
	if _, _, err := backend.Create(context.Background(), changed); err != ErrConflict {
		t.Fatalf("changed content error=%v, want ErrConflict", err)
	}
}

func TestValidateRequiresReservedInputsAndRunName(t *testing.T) {
	inputs, ok := workflowDispatchInputsFromString(`name: Build
run-name: OpenChoreo-${{ inputs.openchoreoWorkflowRunUid }}-${{ inputs.openchoreoContentHash }}
on:
  workflow_dispatch:
    inputs:
      openchoreoWorkflowRunUid: {type: string}
      openchoreoContentHash: {type: string}`)
	if !ok {
		t.Fatal("expected workflow_dispatch inputs")
	}
	if _, ok := inputs[uidInput]; !ok {
		t.Fatal("UID input missing")
	}
	if _, ok := inputs[hashInput]; !ok {
		t.Fatal("content hash input missing")
	}
}

func TestMapRunState(t *testing.T) {
	for _, tc := range []struct {
		status     string
		conclusion *string
		want       string
	}{{"queued", nil, "Pending"}, {"in_progress", nil, "Running"}, {"completed", strptr("success"), "Succeeded"}, {"completed", strptr("cancelled"), "Cancelled"}, {"completed", strptr("failure"), "Failed"}} {
		if got := mapRunState(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("mapRunState(%q,%v)=%q, want %q", tc.status, tc.conclusion, got, tc.want)
		}
	}
}

func TestKubernetesLedgerEnforcesUIDContentGlobally(t *testing.T) {
	client := fake.NewSimpleClientset()
	ledger := NewKubernetesRunLedger(client, "workflow-plane")
	ctx := context.Background()
	record, existed, err := ledger.Claim(ctx, "same-uid", "hash-a")
	if err != nil || existed {
		t.Fatalf("initial claim=(%#v,%v,%v)", record, existed, err)
	}
	if _, _, err := ledger.Claim(ctx, "same-uid", "hash-b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed content error=%v, want ErrConflict", err)
	}
	if _, _, err := ledger.Claim(ctx, "same-uid", "hash-a"); !errors.Is(err, ErrInProgress) {
		t.Fatalf("concurrent same-content claim error=%v, want ErrInProgress", err)
	}
	record.RunRef = "opaque-run-ref"
	record.CreatedAt = time.Now().UTC()
	if err := ledger.Save(ctx, "same-uid", record); err != nil {
		t.Fatal(err)
	}
	stored, existed, err := ledger.Claim(ctx, "same-uid", "hash-a")
	if err != nil || !existed || stored.RunRef != "opaque-run-ref" {
		t.Fatalf("repeat claim=(%#v,%v,%v)", stored, existed, err)
	}
	if err := ledger.Delete(ctx, "same-uid"); err != nil {
		t.Fatal(err)
	}
	if _, existed, err := ledger.Claim(ctx, "same-uid", "hash-b"); err != nil || existed {
		t.Fatalf("claim after cleanup=(%v,%v)", existed, err)
	}
}

type memoryLedger struct{ records map[string]LedgerRecord }

func newMemoryLedger() *memoryLedger { return &memoryLedger{records: map[string]LedgerRecord{}} }
func (l *memoryLedger) Claim(_ context.Context, uid, hash string) (LedgerRecord, bool, error) {
	record, ok := l.records[uid]
	if !ok {
		record = LedgerRecord{ContentHash: hash, AttemptAt: time.Now().UTC()}
		l.records[uid] = record
		return record, false, nil
	}
	if record.ContentHash != hash {
		return record, false, ErrConflict
	}
	if record.RunRef != "" {
		return record, true, nil
	}
	return record, false, ErrInProgress
}
func (l *memoryLedger) Save(_ context.Context, uid string, record LedgerRecord) error {
	l.records[uid] = record
	return nil
}
func (l *memoryLedger) Delete(_ context.Context, uid string) error {
	delete(l.records, uid)
	return nil
}

func workflowDispatchInputsFromString(raw string) (map[string]struct{}, bool) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return nil, false
	}
	return workflowDispatchInputs(&root)
}

func strptr(value string) *string { return &value }
