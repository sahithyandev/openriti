// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package main provides the HTTP surface for the Argo workflow engine module.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const apiPrefix = "/api/v1alpha1"

type Backend interface {
	Validate(context.Context, RunInput) error
	Create(context.Context, RunInput) (CreateRunResponse, bool, error)
	Get(context.Context, string) (RunStatus, error)
	Logs(context.Context, string, QueryRequest) (QueryResponse, error)
	Events(context.Context, string, QueryRequest) (QueryResponse, error)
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
		writeError(w, 503, "serviceUnavailable", "Argo backend is not configured")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) capabilitiesHandler(w http.ResponseWriter, _ *http.Request) {
	caps := append([]string(nil), s.capabilities...)
	if caps == nil {
		caps = []string{}
	}
	writeJSON(w, 200, map[string]any{"apiVersion": "v1alpha1", "capabilities": caps})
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
	writeJSON(w, 200, map[string]bool{"valid": true})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var input RunInput
	if !decodeBody(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.WorkflowRunUID) == "" {
		writeError(w, 400, "badRequest", "workflowRunUid is required")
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
	writeJSON(w, 200, result)
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request)   { s.query(w, r, true) }
func (s *Server) events(w http.ResponseWriter, r *http.Request) { s.query(w, r, false) }
func (s *Server) query(w http.ResponseWriter, r *http.Request, logs bool) {
	var query QueryRequest
	if !decodeBody(w, r, &query) {
		return
	}
	var result QueryResponse
	var err error
	if logs {
		result, err = s.backend.Logs(r.Context(), r.PathValue("runRef"), query)
	} else {
		result, err = s.backend.Events(r.Context(), r.PathValue("runRef"), query)
	}
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	terminal, err := s.backend.Cancel(r.Context(), r.PathValue("runRef"))
	if err != nil {
		writeBackendError(w, err)
		return
	}
	if terminal {
		w.WriteHeader(200)
	} else {
		w.WriteHeader(202)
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
		writeError(w, 400, "badRequest", "Invalid JSON request: "+err.Error())
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeError(w, 400, "badRequest", "Request body must contain one JSON value")
		return false
	}
	return true
}

func writeBackendError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	title := "internalServerError"
	switch {
	case errors.Is(err, ErrInvalid):
		status, title = 400, "badRequest"
	case apierrors.IsInvalid(err):
		status, title = 400, "badRequest"
	case errors.Is(err, ErrConflict):
		status, title = 409, "conflict"
	case apierrors.IsConflict(err):
		status, title = 409, "conflict"
	case errors.Is(err, ErrNotImplemented):
		status, title = 501, "notImplemented"
	case errors.Is(err, ErrNotFound) || apierrors.IsNotFound(err):
		status, title = 404, "notFound"
	case apierrors.IsUnauthorized(err):
		status, title = 401, "unauthorized"
	case apierrors.IsForbidden(err):
		status, title = 403, "forbidden"
	case apierrors.IsTooManyRequests(err):
		status, title = 429, "tooManyRequests"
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

func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
}

var (
	ErrInvalid        = errors.New("invalid input")
	ErrConflict       = errors.New("idempotency conflict")
	ErrNotFound       = errors.New("run not found")
	ErrNotImplemented = errors.New("operation not implemented")
)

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
	Entries           []map[string]any `json:"entries"`
	ContinuationToken string           `json:"continuationToken,omitempty"`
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

func pageBounds(q QueryRequest, count int) (int, int, string, error) {
	limit := q.Limit
	if limit == 0 {
		limit = 500
	}
	if limit < 1 || limit > 5000 {
		return 0, 0, "", ErrInvalid
	}
	offset := 0
	if q.ContinuationToken != "" {
		parsed, err := strconv.Atoi(q.ContinuationToken)
		if err != nil || parsed < 0 {
			return 0, 0, "", ErrInvalid
		}
		offset = parsed
	}
	if offset > count {
		return 0, 0, "", ErrInvalid
	}
	end := offset + limit
	if end > count {
		end = count
	}
	next := ""
	if end < count {
		next = strconv.Itoa(end)
	}
	return offset, end, next, nil
}
