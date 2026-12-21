// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	uidInput             = "openchoreoWorkflowRunUid"
	hashInput            = "openchoreoContentHash"
	defaultRunNamePrefix = "OpenChoreo"
)

type GitHubConfig struct {
	APIURL         string
	AppID          string
	InstallationID string
	PrivateKey     []byte
	HTTPClient     *http.Client
	Ledger         RunLedger
}

type GitHubBackend struct {
	apiURL         *url.URL
	appID          string
	installationID string
	privateKey     *rsa.PrivateKey
	http           *http.Client
	mu             sync.Mutex
	token          string
	tokenExpiry    time.Time
	ledger         RunLedger
}

type LedgerRecord struct {
	ContentHash string
	RunRef      string
	CreatedAt   time.Time
	AttemptAt   time.Time
}

type RunLedger interface {
	Claim(context.Context, string, string) (LedgerRecord, bool, error)
	Save(context.Context, string, LedgerRecord) error
	Delete(context.Context, string) error
}

func NewGitHubBackend(config GitHubConfig) (*GitHubBackend, error) {
	u, err := url.Parse(strings.TrimRight(config.APIURL, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("GITHUB_API_URL must be an absolute URL")
	}
	if config.AppID == "" || config.InstallationID == "" || len(config.PrivateKey) == 0 {
		return nil, fmt.Errorf("GITHUB_APP_ID, GITHUB_INSTALLATION_ID, and GITHUB_PRIVATE_KEY are required")
	}
	if config.Ledger == nil {
		return nil, fmt.Errorf("GitHub workflow run idempotency ledger is required")
	}
	key, err := parsePrivateKey(config.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("parse GitHub App private key: %w", err)
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &GitHubBackend{apiURL: u, appID: config.AppID, installationID: config.InstallationID, privateKey: key, http: client, ledger: config.Ledger}, nil
}

type KubernetesRunLedger struct {
	client    kubernetes.Interface
	namespace string
}

func NewKubernetesRunLedger(client kubernetes.Interface, namespace string) *KubernetesRunLedger {
	return &KubernetesRunLedger{client: client, namespace: namespace}
}

func ledgerName(uid string) string {
	digest := sha256.Sum256([]byte(uid))
	return "github-actions-run-" + hex.EncodeToString(digest[:20])
}

func (l *KubernetesRunLedger) Claim(ctx context.Context, uid, contentHash string) (LedgerRecord, bool, error) {
	configMaps := l.client.CoreV1().ConfigMaps(l.namespace)
	name := ledgerName(uid)
	now := time.Now().UTC()
	cm, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		created, createErr := configMaps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app.kubernetes.io/managed-by": "openchoreo-github-actions-module"}}, Data: map[string]string{"workflowRunUid": uid, "contentHash": contentHash, "attemptAt": now.Format(time.RFC3339Nano)}}, metav1.CreateOptions{})
		if createErr == nil {
			return ledgerRecordFromConfigMap(created), false, nil
		}
		if !apierrors.IsAlreadyExists(createErr) {
			return LedgerRecord{}, false, createErr
		}
		cm, err = configMaps.Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return LedgerRecord{}, false, err
	}
	record := ledgerRecordFromConfigMap(cm)
	if record.ContentHash != contentHash {
		return LedgerRecord{}, false, ErrConflict
	}
	if record.RunRef != "" {
		return record, true, nil
	}
	if now.Sub(record.AttemptAt) < time.Minute {
		return record, false, ErrInProgress
	}
	cm.Data["attemptAt"] = now.Format(time.RFC3339Nano)
	updated, err := configMaps.Update(ctx, cm, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return record, false, ErrInProgress
	}
	if err != nil {
		return LedgerRecord{}, false, err
	}
	return ledgerRecordFromConfigMap(updated), false, nil
}

func ledgerRecordFromConfigMap(cm *corev1.ConfigMap) LedgerRecord {
	record := LedgerRecord{ContentHash: cm.Data["contentHash"], RunRef: cm.Data["runRef"]}
	record.CreatedAt, _ = time.Parse(time.RFC3339Nano, cm.Data["createdAt"])
	record.AttemptAt, _ = time.Parse(time.RFC3339Nano, cm.Data["attemptAt"])
	return record
}

func (l *KubernetesRunLedger) Save(ctx context.Context, uid string, record LedgerRecord) error {
	client := l.client.CoreV1().ConfigMaps(l.namespace)
	name := ledgerName(uid)
	for attempt := 0; attempt < 3; attempt++ {
		cm, err := client.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if cm.Data["contentHash"] != record.ContentHash {
			return ErrConflict
		}
		cm.Data["runRef"] = record.RunRef
		if record.CreatedAt.IsZero() {
			record.CreatedAt = time.Now().UTC()
		}
		cm.Data["createdAt"] = record.CreatedAt.Format(time.RFC3339Nano)
		if _, err = client.Update(ctx, cm, metav1.UpdateOptions{}); apierrors.IsConflict(err) {
			continue
		}
		return err
	}
	return fmt.Errorf("update GitHub run idempotency record after repeated conflicts")
}

func (l *KubernetesRunLedger) Delete(ctx context.Context, uid string) error {
	err := l.client.CoreV1().ConfigMaps(l.namespace).Delete(ctx, ledgerName(uid), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func parsePrivateKey(raw []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("private key is not PEM encoded")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key must be RSA")
	}
	return key, nil
}

type runTemplate struct {
	Owner      string         `json:"owner"`
	Repository string         `json:"repository"`
	Workflow   string         `json:"workflow"`
	Ref        string         `json:"ref"`
	Inputs     map[string]any `json:"inputs,omitempty"`
}
type runRef struct {
	Owner          string `json:"owner"`
	Repository     string `json:"repository"`
	Workflow       string `json:"workflow"`
	RunID          int64  `json:"runId"`
	WorkflowRunUID string `json:"workflowRunUid"`
}
type workflowRun struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	DisplayTitle string     `json:"display_title"`
	Status       string     `json:"status"`
	Conclusion   *string    `json:"conclusion"`
	CreatedAt    time.Time  `json:"created_at"`
	RunStartedAt *time.Time `json:"run_started_at"`
	UpdatedAt    *time.Time `json:"updated_at"`
	HTMLURL      string     `json:"html_url"`
}
type workflowList struct {
	WorkflowRuns []workflowRun `json:"workflow_runs"`
}
type workflowResponse struct {
	WorkflowRunID int64 `json:"workflow_run_id"`
}
type workflowJob struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  *string    `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}
type jobsList struct {
	Jobs []workflowJob `json:"jobs"`
}

func (b *GitHubBackend) Health(ctx context.Context) error {
	var result map[string]any
	return b.request(ctx, http.MethodGet, "/"+strings.TrimPrefix(path.Join(apiBasePath(b.apiURL.Path), "rate_limit"), "/"), nil, &result)
}

func (b *GitHubBackend) Validate(ctx context.Context, input RunInput) error {
	t, values, _, err := b.prepare(input)
	if err != nil {
		return err
	}
	var workflow struct {
		Path  string `json:"path"`
		State string `json:"state"`
	}
	if err := b.request(ctx, http.MethodGet, b.repoPath(t)+"/actions/workflows/"+url.PathEscape(t.Workflow), nil, &workflow); err != nil {
		return err
	}
	if workflow.State != "active" {
		return fmt.Errorf("%w: GitHub workflow is not active", ErrInvalid)
	}
	var content struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	contentPath := b.repoPath(t) + "/contents/" + escapeGitHubPath(workflow.Path) + "?ref=" + url.QueryEscape(t.Ref)
	if err := b.request(ctx, http.MethodGet, contentPath, nil, &content); err != nil {
		return err
	}
	if content.Encoding != "base64" {
		return fmt.Errorf("%w: GitHub returned workflow content in an unsupported encoding", ErrInvalid)
	}
	workflowBytes, err := base64.StdEncoding.DecodeString(content.Content)
	if err != nil {
		return fmt.Errorf("decode GitHub workflow content: %w", err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(workflowBytes, &root); err != nil {
		return fmt.Errorf("%w: parse GitHub workflow YAML: %v", ErrInvalid, err)
	}
	inputs, ok := workflowDispatchInputs(&root)
	if !ok {
		return fmt.Errorf("%w: GitHub workflow must declare on.workflow_dispatch", ErrInvalid)
	}
	if _, ok := inputs[uidInput]; !ok {
		return fmt.Errorf("%w: GitHub workflow_dispatch must declare input %q", ErrInvalid, uidInput)
	}
	if _, ok := inputs[hashInput]; !ok {
		return fmt.Errorf("%w: GitHub workflow_dispatch must declare input %q", ErrInvalid, hashInput)
	}
	nameTemplate := workflowRunNameTemplate(&root)
	if !strings.Contains(nameTemplate, "${{ inputs."+uidInput+" }}") || !strings.Contains(nameTemplate, "${{ inputs."+hashInput+" }}") {
		return fmt.Errorf("%w: workflow run-name must include both reserved input expressions", ErrInvalid)
	}
	for name := range values {
		if _, ok := inputs[name]; !ok {
			return fmt.Errorf("%w: workflow_dispatch does not declare input %q", ErrInvalid, name)
		}
	}
	if len(values)+2 > 25 {
		return fmt.Errorf("%w: GitHub workflow_dispatch supports at most 25 inputs", ErrInvalid)
	}
	return nil
}

func escapeGitHubPath(value string) string {
	parts := strings.Split(value, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func workflowDispatchInputs(root *yaml.Node) (map[string]struct{}, bool) {
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, false
	}
	var workflowNode *yaml.Node
	for i := 0; i+1 < len(root.Content[0].Content); i += 2 {
		if root.Content[0].Content[i].Value == "on" {
			workflowNode = root.Content[0].Content[i+1]
			break
		}
	}
	if workflowNode == nil {
		return nil, false
	}
	for i := 0; i+1 < len(workflowNode.Content); i += 2 {
		if workflowNode.Content[i].Value == "workflow_dispatch" {
			inputs := make(map[string]struct{})
			dispatch := workflowNode.Content[i+1]
			for j := 0; j+1 < len(dispatch.Content); j += 2 {
				if dispatch.Content[j].Value == "inputs" {
					inputNode := dispatch.Content[j+1]
					for k := 0; k+1 < len(inputNode.Content); k += 2 {
						inputs[inputNode.Content[k].Value] = struct{}{}
					}
					return inputs, true
				}
			}
			return inputs, true
		}
	}
	return nil, false
}

func workflowRunNameTemplate(root *yaml.Node) string {
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return ""
	}
	content := root.Content[0].Content
	for i := 0; i+1 < len(content); i += 2 {
		if content[i].Value == "run-name" {
			return content[i+1].Value
		}
	}
	return ""
}

func (b *GitHubBackend) prepare(input RunInput) (runTemplate, map[string]string, string, error) {
	raw, err := json.Marshal(input.RunTemplate)
	if err != nil {
		return runTemplate{}, nil, "", fmt.Errorf("%w: runTemplate is invalid JSON", ErrInvalid)
	}
	var t runTemplate
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, nil, "", fmt.Errorf("%w: runTemplate must include owner, repository, workflow, and ref", ErrInvalid)
	}
	t.Owner, t.Repository, t.Workflow, t.Ref = strings.TrimSpace(t.Owner), strings.TrimSpace(t.Repository), strings.TrimSpace(t.Workflow), strings.TrimSpace(t.Ref)
	if t.Owner == "" || t.Repository == "" || t.Workflow == "" || t.Ref == "" {
		return t, nil, "", fmt.Errorf("%w: runTemplate.owner, repository, workflow, and ref are required", ErrInvalid)
	}
	if !validGitHubSegment(t.Owner) || !validGitHubSegment(t.Repository) || !validWorkflowPath(t.Workflow) {
		return t, nil, "", fmt.Errorf("%w: GitHub owner, repository, or workflow contains invalid path characters", ErrInvalid)
	}
	inputs := make(map[string]string, len(t.Inputs)+len(input.Parameters)+2)
	for key, value := range t.Inputs {
		if key == uidInput || key == hashInput {
			return t, nil, "", fmt.Errorf("%w: runTemplate.inputs.%s is reserved", ErrInvalid, key)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return t, nil, "", fmt.Errorf("%w: invalid input %q", ErrInvalid, key)
		}
		if len(encoded) > 65535 {
			return t, nil, "", fmt.Errorf("%w: input %q exceeds GitHub's input size limit", ErrInvalid, key)
		}
		inputs[key] = string(encoded)
		if v, ok := value.(string); ok {
			inputs[key] = v
		}
	}
	for key, value := range input.Parameters {
		if strings.TrimSpace(key) == "" || key == uidInput || key == hashInput {
			return t, nil, "", fmt.Errorf("%w: parameter name is empty or reserved", ErrInvalid)
		}
		inputs[key] = value
	}
	canonical, err := json.Marshal(struct {
		Template   map[string]any    `json:"runTemplate"`
		Parameters map[string]string `json:"parameters,omitempty"`
	}{input.RunTemplate, input.Parameters})
	if err != nil {
		return t, nil, "", fmt.Errorf("%w: encode run content", ErrInvalid)
	}
	digest := sha256.Sum256(canonical)
	return t, inputs, hex.EncodeToString(digest[:]), nil
}

func validGitHubSegment(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("-_.", r) {
			continue
		}
		return false
	}
	return true
}

func validWorkflowPath(value string) bool {
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func (b *GitHubBackend) Create(ctx context.Context, input RunInput) (CreateRunResponse, bool, error) {
	if strings.TrimSpace(input.WorkflowRunUID) == "" {
		return CreateRunResponse{}, false, fmt.Errorf("%w: workflowRunUid is required", ErrInvalid)
	}
	if err := b.Validate(ctx, input); err != nil {
		return CreateRunResponse{}, false, err
	}
	t, inputs, digest, err := b.prepare(input)
	if err != nil {
		return CreateRunResponse{}, false, err
	}
	record, existed, err := b.ledger.Claim(ctx, input.WorkflowRunUID, digest)
	if err != nil {
		return CreateRunResponse{}, false, err
	}
	if existed && record.RunRef != "" {
		status, getErr := b.Get(ctx, record.RunRef)
		if getErr != nil {
			return CreateRunResponse{}, true, getErr
		}
		state := status.State
		createdAt := record.CreatedAt
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		return CreateRunResponse{RunRef: record.RunRef, State: state, CreatedAt: createdAt}, true, nil
	}
	existing, err := b.findRun(ctx, t, input.WorkflowRunUID, digest)
	if err != nil {
		return CreateRunResponse{}, false, err
	}
	if existing != nil {
		response := responseFor(t, *existing, input.WorkflowRunUID, digest)
		record.RunRef = response.RunRef
		record.CreatedAt = response.CreatedAt
		if err := b.ledger.Save(ctx, input.WorkflowRunUID, record); err != nil {
			return CreateRunResponse{}, false, err
		}
		return response, true, nil
	}
	inputs[uidInput] = input.WorkflowRunUID
	inputs[hashInput] = digest
	request := map[string]any{"ref": t.Ref, "inputs": inputs}
	var result workflowResponse
	if err := b.request(ctx, http.MethodPost, b.repoPath(t)+"/actions/workflows/"+url.PathEscape(t.Workflow)+"/dispatches", request, &result); err != nil {
		return CreateRunResponse{}, false, err
	}
	if result.WorkflowRunID == 0 {
		deadline := time.NewTimer(10 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			existing, findErr := b.findRun(ctx, t, input.WorkflowRunUID, digest)
			if findErr != nil {
				return CreateRunResponse{}, false, findErr
			}
			if existing != nil {
				response := responseFor(t, *existing, input.WorkflowRunUID, digest)
				record.RunRef = response.RunRef
				record.CreatedAt = response.CreatedAt
				if err := b.ledger.Save(ctx, input.WorkflowRunUID, record); err != nil {
					return CreateRunResponse{}, false, err
				}
				return response, false, nil
			}
			select {
			case <-ctx.Done():
				return CreateRunResponse{}, false, ctx.Err()
			case <-deadline.C:
				return CreateRunResponse{}, false, fmt.Errorf("GitHub accepted workflow dispatch but the run was not visible before timeout")
			case <-ticker.C:
			}
		}
	}
	name := runName(input.WorkflowRunUID, digest)
	run := workflowRun{ID: result.WorkflowRunID, Name: name, DisplayTitle: name, Status: "queued", CreatedAt: time.Now().UTC()}
	response := responseFor(t, run, input.WorkflowRunUID, digest)
	record.RunRef = response.RunRef
	record.CreatedAt = response.CreatedAt
	if err := b.ledger.Save(ctx, input.WorkflowRunUID, record); err != nil {
		return CreateRunResponse{}, false, err
	}
	return response, false, nil
}

func runName(uid, digest string) string { return defaultRunNamePrefix + "-" + uid + "-" + digest }

func (b *GitHubBackend) findRun(ctx context.Context, t runTemplate, uid, digest string) (*workflowRun, error) {
	wanted := runName(uid, digest)
	var found *workflowRun
	for page := 1; page <= 10; page++ {
		var result workflowList
		endpoint := b.repoPath(t) + "/actions/workflows/" + url.PathEscape(t.Workflow) + "/runs?per_page=100&event=workflow_dispatch&page=" + strconv.Itoa(page)
		if err := b.request(ctx, http.MethodGet, endpoint, nil, &result); err != nil {
			return nil, err
		}
		for i := range result.WorkflowRuns {
			run := &result.WorkflowRuns[i]
			title := run.DisplayTitle
			if title == "" {
				title = run.Name
			}
			if strings.HasPrefix(title, defaultRunNamePrefix+"-"+uid+"-") && title != wanted {
				return nil, ErrConflict
			}
			if title == wanted {
				if found != nil {
					return nil, fmt.Errorf("multiple GitHub runs use the same OpenChoreo idempotency key")
				}
				found = run
			}
		}
		if len(result.WorkflowRuns) < 100 {
			break
		}
	}
	return found, nil
}

func responseFor(t runTemplate, run workflowRun, uid, digest string) CreateRunResponse {
	created := run.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	return CreateRunResponse{RunRef: encodeRunRef(runRef{Owner: t.Owner, Repository: t.Repository, Workflow: t.Workflow, RunID: run.ID, WorkflowRunUID: uid}), State: mapRunState(run.Status, run.Conclusion), CreatedAt: created}
}

func (b *GitHubBackend) Get(ctx context.Context, ref string) (RunStatus, error) {
	r, err := decodeRunRef(ref)
	if err != nil {
		return RunStatus{}, ErrNotFound
	}
	t := runTemplate{Owner: r.Owner, Repository: r.Repository, Workflow: r.Workflow}
	var run workflowRun
	if err := b.request(ctx, http.MethodGet, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10), nil, &run); err != nil {
		return RunStatus{}, err
	}
	var jobs jobsList
	if err := b.request(ctx, http.MethodGet, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10)+"/jobs?per_page=100", nil, &jobs); err != nil {
		return RunStatus{}, err
	}
	tasks := make([]TaskStatus, 0, len(jobs.Jobs))
	for _, job := range jobs.Jobs {
		message := ""
		if job.Conclusion != nil {
			message = *job.Conclusion
		}
		tasks = append(tasks, TaskStatus{Name: job.Name, State: mapRunState(job.Status, job.Conclusion), Message: message, StartedAt: job.StartedAt, CompletedAt: job.CompletedAt})
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].StartedAt == nil {
			return false
		}
		if tasks[j].StartedAt == nil {
			return true
		}
		return tasks[i].StartedAt.Before(*tasks[j].StartedAt)
	})
	message := ""
	if run.Conclusion != nil {
		message = *run.Conclusion
	}
	var completedAt *time.Time
	if mapRunState(run.Status, run.Conclusion) == "Succeeded" || mapRunState(run.Status, run.Conclusion) == "Failed" || mapRunState(run.Status, run.Conclusion) == "Cancelled" {
		completedAt = run.UpdatedAt
	}
	return RunStatus{RunRef: ref, State: mapRunState(run.Status, run.Conclusion), Message: message, StartedAt: run.RunStartedAt, CompletedAt: completedAt, Tasks: tasks}, nil
}

func mapRunState(status string, conclusion *string) string {
	if conclusion != nil {
		switch strings.ToLower(*conclusion) {
		case "success":
			return "Succeeded"
		case "cancelled":
			return "Cancelled"
		case "failure", "timed_out", "startup_failure":
			return "Failed"
		case "skipped", "neutral":
			return "Succeeded"
		}
	}
	switch strings.ToLower(status) {
	case "queued", "requested", "waiting", "pending":
		return "Pending"
	case "in_progress":
		return "Running"
	case "completed":
		return "Unknown"
	default:
		return "Unknown"
	}
}

func (b *GitHubBackend) Logs(ctx context.Context, ref string, q QueryRequest) (QueryResponse, error) {
	r, err := decodeRunRef(ref)
	if err != nil {
		return QueryResponse{}, ErrNotFound
	}
	offset, limit, err := parseOffset(q)
	if err != nil {
		return QueryResponse{}, err
	}
	t := runTemplate{Owner: r.Owner, Repository: r.Repository, Workflow: r.Workflow}
	var jobs jobsList
	if err := b.request(ctx, http.MethodGet, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10)+"/jobs?per_page=100", nil, &jobs); err != nil {
		return QueryResponse{}, err
	}
	entries := make([]map[string]any, 0)
	availableLogs := len(jobs.Jobs) == 0
	maxEntries := offset + limit + 1
	stopReading := false
	for _, job := range jobs.Jobs {
		if q.TaskName != "" && q.TaskName != job.Name {
			continue
		}
		var raw []byte
		endpoint := b.repoPath(t) + "/actions/jobs/" + strconv.FormatInt(job.ID, 10) + "/logs"
		if err := b.requestRaw(ctx, http.MethodGet, endpoint, &raw); err != nil {
			if errorsIsNotFound(err) {
				continue
			}
			return QueryResponse{}, err
		}
		availableLogs = true
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		for _, line := range lines {
			if line == "" {
				continue
			}
			fmt.Println(line)
			entry := map[string]any{"taskName": job.Name, "stream": "combined", "message": line}
			if timestamp, message, ok := splitLogTimestamp(line); ok {
				if q.SinceTime != nil && timestamp.Before(*q.SinceTime) {
					continue
				}
				entry["timestamp"] = timestamp
				entry["message"] = message
			}
			entries = append(entries, entry)
			if len(entries) >= maxEntries {
				stopReading = true
				break
			}
		}
		if stopReading {
			break
		}
	}
	if offset > len(entries) {
		return QueryResponse{}, ErrInvalid
	}
	end := offset + limit
	if end > len(entries) {
		end = len(entries)
	}
	result := QueryResponse{Available: availableLogs, Entries: entries[offset:end]}
	if end < len(entries) {
		result.ContinuationToken = continuation(end)
	}
	return result, nil
}

func splitLogTimestamp(line string) (time.Time, string, bool) {
	separator := strings.IndexByte(line, ' ')
	if separator < 0 {
		return time.Time{}, line, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, line[:separator])
	if err != nil {
		return time.Time{}, line, false
	}
	return parsed, strings.TrimSpace(line[separator+1:]), true
}

func errorsIsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

func (b *GitHubBackend) Cancel(ctx context.Context, ref string) (bool, error) {
	r, err := decodeRunRef(ref)
	if err != nil {
		return false, ErrNotFound
	}
	t := runTemplate{Owner: r.Owner, Repository: r.Repository, Workflow: r.Workflow}
	var run workflowRun
	if err := b.request(ctx, http.MethodGet, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10), nil, &run); err != nil {
		return false, err
	}
	if mapRunState(run.Status, run.Conclusion) != "Pending" && mapRunState(run.Status, run.Conclusion) != "Running" {
		return true, nil
	}
	err = b.request(ctx, http.MethodPost, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10)+"/cancel", map[string]any{}, nil)
	if errors.Is(err, ErrConflict) {
		if err := b.request(ctx, http.MethodGet, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10), nil, &run); err != nil {
			return false, err
		}
		state := mapRunState(run.Status, run.Conclusion)
		if state != "Pending" && state != "Running" {
			return true, nil
		}
	}
	return false, err
}

func (b *GitHubBackend) Delete(ctx context.Context, ref string) error {
	r, err := decodeRunRef(ref)
	if err != nil {
		return ErrNotFound
	}
	t := runTemplate{Owner: r.Owner, Repository: r.Repository, Workflow: r.Workflow}
	err = b.request(ctx, http.MethodDelete, b.repoPath(t)+"/actions/runs/"+strconv.FormatInt(r.RunID, 10), nil, nil)
	if errors.Is(err, ErrNotFound) {
		err = nil
	}
	if err != nil {
		return err
	}
	return b.ledger.Delete(ctx, r.WorkflowRunUID)
}

func encodeRunRef(r runRef) string {
	raw, _ := json.Marshal(r)
	return base64.RawURLEncoding.EncodeToString(raw)
}
func decodeRunRef(s string) (runRef, error) {
	var r runRef
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(raw, &r)
	if err != nil || r.Owner == "" || r.Repository == "" || r.Workflow == "" || r.RunID <= 0 {
		return r, ErrNotFound
	}
	return r, nil
}
func (b *GitHubBackend) repoPath(t runTemplate) string {
	base := apiBasePath(b.apiURL.Path)
	return "/" + strings.TrimPrefix(path.Join(base, "repos", url.PathEscape(t.Owner), url.PathEscape(t.Repository)), "/")
}

func apiBasePath(value string) string {
	if strings.HasSuffix(value, "/api/v3") {
		return value
	}
	return ""
}

func (b *GitHubBackend) request(ctx context.Context, method, endpoint string, body any, target any) error {
	token, err := b.getInstallationToken(ctx)
	if err != nil {
		return err
	}
	var data io.Reader
	if body != nil {
		encoded, e := json.Marshal(body)
		if e != nil {
			return e
		}
		data = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.apiURL.Scheme+"://"+b.apiURL.Host+endpoint, data)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode == http.StatusForbidden {
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			return ErrRateLimited
		}
		return ErrForbidden
	}
	if resp.StatusCode == http.StatusConflict {
		return ErrConflict
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return ErrRateLimited
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("GitHub API returned %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	if target == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(target); err != nil {
		return fmt.Errorf("decode GitHub API response: %w", err)
	}
	return nil
}

func (b *GitHubBackend) requestRaw(ctx context.Context, method, endpoint string, target *[]byte) error {
	token, err := b.getInstallationToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, b.apiURL.Scheme+"://"+b.apiURL.Host+endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode == http.StatusForbidden {
		return ErrForbidden
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return ErrRateLimited
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub API returned %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if len(data) > 2 && data[0] == 0x50 && data[1] == 0x4b {
		archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return err
		}
		var out strings.Builder
		for _, file := range archive.File {
			f, e := file.Open()
			if e != nil {
				continue
			}
			content, _ := io.ReadAll(io.LimitReader(f, 16<<20))
			_ = f.Close()
			out.Write(content)
			out.WriteByte('\n')
		}
		data = []byte(out.String())
	}
	*target = data
	return nil
}

func (b *GitHubBackend) getInstallationToken(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.token != "" && time.Until(b.tokenExpiry) > time.Minute {
		return b.token, nil
	}
	now := time.Now()
	claims := jwt.RegisteredClaims{Issuer: b.appID, IssuedAt: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute))}
	assertion, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(b.privateKey)
	if err != nil {
		return "", err
	}
	endpoint := "/" + strings.TrimPrefix(path.Join(b.apiURL.Path, "app", "installations", b.installationID, "access_tokens"), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiURL.Scheme+"://"+b.apiURL.Host+endpoint, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+assertion)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", ErrUnauthorized
	}
	if resp.StatusCode == http.StatusForbidden {
		return "", ErrForbidden
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("GitHub App token endpoint returned %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var result struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.Token == "" {
		return "", fmt.Errorf("GitHub App token response did not contain a token")
	}
	b.token = result.Token
	b.tokenExpiry = result.ExpiresAt
	return b.token, nil
}
