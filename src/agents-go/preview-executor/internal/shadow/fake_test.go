package shadow

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/preview-executor/internal/preview"
)

// drift is injected into a fake executor to prove the comparator catches it.
type drift struct {
	extraCreateField string
	wrongErrorCode   string
	wrongImageUser   string
	omitCommitHeader bool
}

type fakePreview struct {
	id      string
	slug    string
	image   string
	digest  string
	status  string
	commit  string
	expires int64
	created int64
}

type fakeExecutor struct {
	mu       sync.Mutex
	token    string
	previews map[string]*fakePreview
	drift    drift
	now      func() time.Time
}

func newFakeExecutor(token string) *fakeExecutor {
	return &fakeExecutor{
		token:    token,
		previews: map[string]*fakePreview{},
		now:      time.Now,
	}
}

func (f *fakeExecutor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/health":
		f.write(w, http.StatusOK, `{"ok":true,"service":"preview-executor","mode":"immutable-artifact","listen_port":8080,"secrets_exposed":false}`, nil)
	case r.Method == http.MethodGet && path == "/healthz":
		f.write(w, http.StatusOK, `{"ok":true,"service":"preview-executor","version":"0.1.0"}`, nil)
	case r.Method == http.MethodPost && path == "/v1/previews":
		f.create(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/previews/"):
		f.get(w, r, strings.TrimPrefix(path, "/v1/previews/"))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/remove") && strings.HasPrefix(path, "/v1/previews/"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/previews/"), "/remove")
		f.remove(w, r, id)
	default:
		if !f.authorized(r) {
			f.writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if r.Method == http.MethodPost {
			var payload any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				f.writeError(w, http.StatusBadRequest, "invalid_json")
				return
			}
		}
		f.writeError(w, http.StatusNotFound, "not_found")
	}
}

func (f *fakeExecutor) create(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(r) {
		f.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.ContentLength == 0 {
		f.writeError(w, http.StatusBadRequest, "invalid_preview_id")
		return
	}
	var req struct {
		PreviewID             string `json:"preview_id"`
		ProjectSlug           string `json:"project_slug"`
		TTLSeconds            int64  `json:"ttl_seconds"`
		ArtifactImageID       string `json:"artifact_image_id"`
		ImmutableSourceDigest string `json:"immutable_source_digest"`
		SourceCommit          string `json:"source_commit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.writeError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if !preview.PreviewIDPattern.MatchString(req.PreviewID) {
		f.writeError(w, http.StatusBadRequest, "invalid_preview_id")
		return
	}
	allowed := preview.SlugSet(preview.DefaultProjects)
	if _, ok := allowed[req.ProjectSlug]; !ok {
		f.writeError(w, http.StatusBadRequest, "project_not_allowed")
		return
	}
	if req.TTLSeconds == 0 {
		req.TTLSeconds = preview.DefaultTTLSeconds
	}
	if req.TTLSeconds < preview.MinTTLSeconds || req.TTLSeconds > preview.MaxTTLSeconds {
		f.writeError(w, http.StatusBadRequest, "ttl_not_allowed")
		return
	}
	if len(req.ImmutableSourceDigest) != 64 {
		f.writeError(w, http.StatusBadRequest, "invalid_immutable_source_digest")
		return
	}
	if !strings.HasPrefix(req.ArtifactImageID, "sha256:") || len(req.ArtifactImageID) != 71 {
		f.writeError(w, http.StatusBadRequest, "invalid_artifact_image_id")
		return
	}
	commit := strings.ToLower(strings.TrimSpace(r.Header.Get(preview.SourceCommitHeader)))
	if commit != "" && len(commit) < 40 {
		f.writeError(w, http.StatusBadRequest, "invalid_source_commit")
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if existing, ok := f.previews[req.PreviewID]; ok {
		if existing.image != req.ArtifactImageID || existing.digest != req.ImmutableSourceDigest {
			f.writeError(w, http.StatusBadRequest, "preview_artifact_mismatch")
			return
		}
		if existing.commit != "" && commit != "" && existing.commit != commit {
			f.writeError(w, http.StatusConflict, "source_commit_mismatch")
			return
		}
		if existing.commit == "" && commit != "" {
			existing.commit = commit
		}
		body := map[string]any{
			"ok":                      true,
			"idempotent":              true,
			"preview_id":              existing.id,
			"url":                     preview.PreviewURL(preview.DefaultPublicBaseURL, existing.id),
			"status":                  existing.status,
			"expires_at":              existing.expires,
			"artifact_image_id":       existing.image,
			"immutable_source_digest": existing.digest,
			"secrets_exposed":         false,
		}
		var headers map[string]string
		if existing.commit != "" && !f.drift.omitCommitHeader {
			headers = map[string]string{preview.SourceCommitHeader: existing.commit}
		}
		f.writeJSON(w, http.StatusCreated, body, headers)
		return
	}

	now := f.now().Unix()
	record := &fakePreview{
		id:      req.PreviewID,
		slug:    req.ProjectSlug,
		image:   req.ArtifactImageID,
		digest:  req.ImmutableSourceDigest,
		status:  preview.StatusActive,
		commit:  commit,
		expires: now + req.TTLSeconds,
		created: now,
	}
	f.previews[req.PreviewID] = record

	body := map[string]any{
		"ok":                      true,
		"idempotent":              false,
		"preview_id":              record.id,
		"url":                     preview.PreviewURL(preview.DefaultPublicBaseURL, record.id),
		"status":                  record.status,
		"expires_at":              record.expires,
		"site_digest":             record.digest,
		"artifact_image_id":       record.image,
		"immutable_source_digest": record.digest,
		"image_user":              preview.ContainerUser,
		"published_ports":         []string{},
		"network":                 preview.DefaultNetwork,
		"secrets_exposed":         false,
	}
	if f.drift.extraCreateField != "" {
		body[f.drift.extraCreateField] = true
	}
	if f.drift.wrongImageUser != "" {
		body["image_user"] = f.drift.wrongImageUser
	}
	var headers map[string]string
	if record.commit != "" && !f.drift.omitCommitHeader {
		headers = map[string]string{preview.SourceCommitHeader: record.commit}
	}
	f.writeJSON(w, http.StatusCreated, body, headers)
}

func (f *fakeExecutor) get(w http.ResponseWriter, r *http.Request, id string) {
	if !f.authorized(r) {
		f.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !preview.PreviewIDPattern.MatchString(id) {
		f.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.previews[id]
	if !ok {
		f.writeError(w, http.StatusNotFound, "preview_not_found")
		return
	}
	var headers map[string]string
	if record.commit != "" {
		headers = map[string]string{preview.SourceCommitHeader: record.commit}
	}
	f.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"preview": map[string]any{
			"id":                      record.id,
			"project_slug":            record.slug,
			"container_name":          preview.ContainerName(record.id),
			"url":                     preview.PreviewURL(preview.DefaultPublicBaseURL, record.id),
			"created_at":              record.created,
			"expires_at":              record.expires,
			"status":                  record.status,
			"site_digest":             record.digest,
			"artifact_image_id":       record.image,
			"immutable_source_digest": record.digest,
			"source_commit":           record.commit,
			"container_running":       record.status == preview.StatusActive,
			"secrets_exposed":         false,
		},
	}, headers)
}

func (f *fakeExecutor) remove(w http.ResponseWriter, r *http.Request, id string) {
	if !f.authorized(r) {
		f.writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.writeError(w, http.StatusBadRequest, "invalid_json")
		return
	}
	if !preview.PreviewIDPattern.MatchString(id) {
		f.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.previews[id]
	if !ok {
		f.writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "removed": false, "idempotent": true, "secrets_exposed": false,
		}, nil)
		return
	}
	record.status = preview.StatusRemoved
	f.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "removed": true, "preview_id": id, "secrets_exposed": false,
	}, nil)
}

func (f *fakeExecutor) authorized(r *http.Request) bool {
	return f.token != "" && r.Header.Get("Authorization") == "Bearer "+f.token
}

func (f *fakeExecutor) writeError(w http.ResponseWriter, status int, code string) {
	if f.drift.wrongErrorCode != "" {
		code = f.drift.wrongErrorCode
	}
	f.writeJSON(w, status, map[string]any{"ok": false, "error": code}, nil)
}

func (f *fakeExecutor) writeJSON(w http.ResponseWriter, status int, payload any, headers map[string]string) {
	body, _ := json.Marshal(payload)
	f.write(w, status, string(body), headers)
}

func (f *fakeExecutor) write(w http.ResponseWriter, status int, body string, headers map[string]string) {
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	for key, value := range headers {
		header.Set(key, value)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// fakeFacts returns a valid inspect document for the probe container.
type fakeFacts struct {
	drift   bool
	version string
	err     error
}

func (f *fakeFacts) ContainerInspect(_ context.Context, name string) (preview.ContainerFacts, error) {
	if f.err != nil {
		return preview.ContainerFacts{}, f.err
	}
	id := "prv_" + strings.TrimPrefix(name, "cloudif-prv-")
	facts := preview.ContainerFacts{
		Name:           name,
		Image:          "sha256:" + strings.Repeat("a", 64),
		User:           preview.ContainerUser,
		Running:        true,
		ReadonlyRootfs: true,
		Tmpfs:          map[string]string{preview.TmpfsPath: preview.TmpfsOptions},
		Memory:         preview.ContainerMemoryBytes,
		PidsLimit:      preview.ContainerPidsLimit,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		RestartPolicy:  "no",
		NetworkMode:    preview.DefaultNetwork,
		Networks:       []string{preview.DefaultNetwork},
		Labels: map[string]string{
			preview.LabelKind:         "preview",
			preview.LabelProject:      preview.DefaultProjects[0],
			preview.LabelPreviewID:    id,
			preview.LabelImageID:      "sha256:" + strings.Repeat("a", 64),
			preview.LabelSourceDigest: strings.Repeat("b", 64),
			preview.LabelSourceCommit: strings.Repeat("c", 40),
		},
	}
	if f.drift {
		facts.ReadonlyRootfs = false
	}
	return facts, nil
}

func (f *fakeFacts) Version(context.Context) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if f.version == "" {
		return "1.52", nil
	}
	return f.version, nil
}

func testConfig() Config {
	return Config{
		ProjectSlug:           preview.DefaultProjects[0],
		ArtifactImageID:       "sha256:" + strings.Repeat("a", 64),
		ImmutableSourceDigest: strings.Repeat("b", 64),
		SourceCommit:          strings.Repeat("c", 40),
		TTLSeconds:            preview.DefaultTTLSeconds,
		Network:               preview.DefaultNetwork,
	}
}

func newTestRunner(t *testing.T, legacy, candidate http.Handler, docker DockerFacts) (*Runner, string) {
	t.Helper()
	ledgerPath := t.TempDir() + "/shadow.jsonl"
	ledger, err := OpenLedger(ledgerPath)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	runner, err := NewRunner(
		Target{Name: "legacy", BaseURL: mustURL(t, legacy), Token: "legacy-token"},
		Target{Name: "candidate", BaseURL: mustURL(t, candidate), Token: "candidate-token"},
		testConfig(), ledger, docker, discardLogger(t),
	)
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	runner.Cycles = 1
	runner.Interval = time.Millisecond
	return runner, ledgerPath
}

func mustURL(t *testing.T, handler http.Handler) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

func TestRunnerParityPasses(t *testing.T) {
	legacy := newFakeExecutor("legacy-token")
	candidate := newFakeExecutor("candidate-token")
	runner, ledgerPath := newTestRunner(t, legacy, candidate, &fakeFacts{})
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	samples, err := ReadLedger(ledgerPath)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if len(samples) != 1 {
		t.Fatalf("samples = %d", len(samples))
	}
	if !samples[0].Pass {
		for _, check := range samples[0].Checks {
			if !check.Pass {
				t.Errorf("FAILED %s: %s", check.Name, check.Detail)
			}
		}
		t.Fatalf("sample failed with %d checks", len(samples[0].Checks))
	}
	if samples[0].DockerAPIVersion != "1.52" {
		t.Errorf("docker api = %q", samples[0].DockerAPIVersion)
	}
}

func TestRunnerDetectsCreateDrift(t *testing.T) {
	legacy := newFakeExecutor("legacy-token")
	candidate := newFakeExecutor("candidate-token")
	candidate.drift.extraCreateField = "debug"
	runner, ledgerPath := newTestRunner(t, legacy, candidate, &fakeFacts{})
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	samples, _ := ReadLedger(ledgerPath)
	if len(samples) != 1 || samples[0].Pass {
		t.Fatal("comparator did not flag the extra create field")
	}
	if !hasFailed(samples[0], "create.parity") {
		t.Errorf("missing create.parity failure: %v", failedNames(samples[0]))
	}
}

func TestRunnerDetectsErrorDrift(t *testing.T) {
	legacy := newFakeExecutor("legacy-token")
	candidate := newFakeExecutor("candidate-token")
	candidate.drift.wrongErrorCode = "nope"
	runner, ledgerPath := newTestRunner(t, legacy, candidate, &fakeFacts{})
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	samples, _ := ReadLedger(ledgerPath)
	if len(samples) != 1 || samples[0].Pass {
		t.Fatal("comparator did not flag the error code drift")
	}
}

func TestRunnerDetectsDockerDrift(t *testing.T) {
	legacy := newFakeExecutor("legacy-token")
	candidate := newFakeExecutor("candidate-token")
	runner, ledgerPath := newTestRunner(t, legacy, candidate, &fakeFacts{drift: true})
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	samples, _ := ReadLedger(ledgerPath)
	if len(samples) != 1 || samples[0].Pass {
		t.Fatal("comparator did not flag the container security drift")
	}
	if !hasFailed(samples[0], "docker.facts.candidate") {
		t.Errorf("missing docker fact failure: %v", failedNames(samples[0]))
	}
}

func hasFailed(sample Sample, name string) bool {
	for _, check := range sample.Checks {
		if check.Name == name && !check.Pass {
			return true
		}
	}
	return false
}

func failedNames(sample Sample) []string {
	var out []string
	for _, check := range sample.Checks {
		if !check.Pass {
			out = append(out, check.Name)
		}
	}
	return out
}

func discardLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestPreviewIDForContract(t *testing.T) {
	id := previewIDFor("run", 1, "legacy")
	if !preview.PreviewIDPattern.MatchString(id) {
		t.Fatalf("id %q does not match the preview contract", id)
	}
	if id == previewIDFor("run", 1, "candidate") {
		t.Fatal("legacy and candidate ids must differ")
	}
	if unknownPreviewID(id) == id {
		t.Fatal("unknown id must differ")
	}
}
