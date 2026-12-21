// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const apiPrefix = "/api/v1alpha1"

type Backend interface {
	Validate(context.Context, RunInput) error
	Create(context.Context, RunInput) (CreateRunResponse, bool, error)
	Get(context.Context, string) (RunStatus, error)
	Logs(context.Context, string, QueryRequest) (QueryResponse, error)
	Cancel(context.Context, string) (bool, error)
	Delete(context.Context, string) error
}

type Server struct {
	logger       *slog.Logger
	capabilities []string
	backend      Backend
}

func NewServer(logger *slog.Logger, capabilities []string, backend Backend) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{logger: logger, capabilities: capabilities, backend: backend}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET "+apiPrefix+"/capabilities", s.capabilitiesHandler)
	mux.HandleFunc("POST "+apiPrefix+"/workflow-runs/validate", s.validate)
	mux.HandleFunc("POST "+apiPrefix+"/workflow-runs", s.create)
	mux.HandleFunc("GET "+apiPrefix+"/workflow-runs/{runRef}", s.get)
	mux.HandleFunc("POST "+apiPrefix+"/workflow-runs/{runRef}/logs/query", s.logs)
	mux.HandleFunc("POST "+apiPrefix+"/workflow-runs/{runRef}/events/query", s.events)
	mux.HandleFunc("POST "+apiPrefix+"/workflow-runs/{runRef}/cancel", s.cancel)
	mux.HandleFunc("DELETE "+apiPrefix+"/workflow-runs/{runRef}", s.delete)
	return mux
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if s.backend == nil {
		writeError(w, http.StatusServiceUnavailable, "serviceUnavailable", "GitHub Actions backend is not configured")
		return
	}
	if err := s.backend.(*GitHubBackend).Health(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "serviceUnavailable", "GitHub API is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) capabilitiesHandler(w http.ResponseWriter, _ *http.Request) {
	caps := append([]string(nil), s.capabilities...)
	if caps == nil {
		caps = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"apiVersion": "v1alpha1", "capabilities": caps})
}

func (s *Server) validate(w http.ResponseWriter, r *http.Request) {
	var input RunInput
	if !decodeBody(w, r, &input) {
		return
	}
	if err := s.backend.Validate(r.Context(), input); err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"valid": true})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var input RunInput
	if !decodeBody(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.WorkflowRunUID) == "" {
		writeError(w, http.StatusBadRequest, "badRequest", "workflowRunUid is required")
		return
	}
	result, existed, err := s.backend.Create(r.Context(), input)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	status := http.StatusCreated
	if existed {
		status = http.StatusOK
	}
	writeJSON(w, status, result)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	result, err := s.backend.Get(r.Context(), r.PathValue("runRef"))
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	var query QueryRequest
	if !decodeBody(w, r, &query) {
		return
	}
	result, err := s.backend.Logs(r.Context(), r.PathValue("runRef"), query)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) events(w http.ResponseWriter, _ *http.Request) {
	writeBackendError(w, ErrNotImplemented)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	terminal, err := s.backend.Cancel(r.Context(), r.PathValue("runRef"))
	if err != nil {
		writeBackendError(w, err)
		return
	}
	if terminal {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusAccepted)
	}
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	if err := s.backend.Delete(r.Context(), r.PathValue("runRef")); err != nil {
		writeBackendError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeBody(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "Invalid JSON request: "+err.Error())
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "badRequest", "Request body must contain one JSON value")
		return false
	}
	return true
}

func writeBackendError(w http.ResponseWriter, err error) {
	status, title := http.StatusInternalServerError, "internalServerError"
	switch {
	case errors.Is(err, ErrInvalid):
		status, title = http.StatusBadRequest, "badRequest"
	case errors.Is(err, ErrConflict):
		status, title = http.StatusConflict, "conflict"
	case errors.Is(err, ErrNotImplemented):
		status, title = http.StatusNotImplemented, "notImplemented"
	case errors.Is(err, ErrNotFound):
		status, title = http.StatusNotFound, "notFound"
	case errors.Is(err, ErrUnauthorized):
		status, title = http.StatusUnauthorized, "unauthorized"
	case errors.Is(err, ErrForbidden):
		status, title = http.StatusForbidden, "forbidden"
	case errors.Is(err, ErrRateLimited):
		status, title = http.StatusTooManyRequests, "tooManyRequests"
	case errors.Is(err, ErrInProgress):
		status, title = http.StatusServiceUnavailable, "serviceUnavailable"
	}
	writeError(w, status, title, err.Error())
}

func writeError(w http.ResponseWriter, status int, title, message string) {
	writeJSON(w, status, map[string]string{"title": title, "errorCode": "", "message": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type RunInput struct {
	WorkflowRunUID string            `json:"workflowRunUid,omitempty"`
	RunTemplate    map[string]any    `json:"runTemplate"`
	Parameters     map[string]string `json:"parameters,omitempty"`
}
type CreateRunResponse struct {
	RunRef    string    `json:"runRef"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
}
type QueryRequest struct {
	TaskName          string     `json:"taskName,omitempty"`
	SinceTime         *time.Time `json:"sinceTime,omitempty"`
	Limit             int        `json:"limit,omitempty"`
	ContinuationToken string     `json:"continuationToken,omitempty"`
}
type QueryResponse struct {
	Available         bool             `json:"available"`
	Entries           []map[string]any `json:"entries,omitempty"`
	ContinuationToken string           `json:"continuationToken,omitempty"`
}

func (r QueryResponse) MarshalJSON() ([]byte, error) {
	response := struct {
		Available         bool              `json:"available"`
		Entries           *[]map[string]any `json:"entries,omitempty"`
		ContinuationToken string            `json:"continuationToken,omitempty"`
	}{Available: r.Available, ContinuationToken: r.ContinuationToken}
	if r.Available {
		entries := r.Entries
		if entries == nil {
			entries = []map[string]any{}
		}
		response.Entries = &entries
	}
	return json.Marshal(response)
}

type RunStatus struct {
	RunRef      string       `json:"runRef"`
	State       string       `json:"state"`
	Message     string       `json:"message,omitempty"`
	StartedAt   *time.Time   `json:"startedAt"`
	CompletedAt *time.Time   `json:"completedAt"`
	Tasks       []TaskStatus `json:"tasks"`
}
type TaskStatus struct {
	Name        string     `json:"name"`
	State       string     `json:"state"`
	Message     string     `json:"message,omitempty"`
	StartedAt   *time.Time `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt"`
}

func parseOffset(q QueryRequest) (int, int, error) {
	limit := q.Limit
	if limit == 0 {
		limit = 500
	}
	if limit < 1 || limit > 5000 {
		return 0, 0, ErrInvalid
	}
	offset := 0
	if q.ContinuationToken != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(q.ContinuationToken)
		if err != nil {
			return 0, 0, ErrInvalid
		}
		offset, err = strconv.Atoi(string(decoded))
		if err != nil || offset < 0 || offset > 1_000_000 {
			return 0, 0, ErrInvalid
		}
	}
	return offset, limit, nil
}

func continuation(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

var (
	ErrInvalid        = errors.New("invalid input")
	ErrConflict       = errors.New("idempotency conflict")
	ErrNotFound       = errors.New("run not found")
	ErrNotImplemented = errors.New("operation not implemented")
	ErrUnauthorized   = errors.New("GitHub authentication failed")
	ErrForbidden      = errors.New("GitHub access denied")
	ErrRateLimited    = errors.New("GitHub API rate limit exceeded")
	ErrInProgress     = errors.New("a create request for this WorkflowRun UID is already in progress")
)
