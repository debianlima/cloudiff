package preview

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Literal values from cloudif-preview-executor.py (64 lines, cycle119).
const (
	// StatusActive and StatusRemoved are the only statuses the legacy service
	// ever wrote to the previews table.
	StatusActive  = "active"
	StatusRemoved = "removed"

	// DefaultTTLSeconds, MinTTLSeconds and MaxTTLSeconds reproduce the legacy
	// default and the accepted range of ttl_seconds.
	DefaultTTLSeconds int64 = 3600
	MinTTLSeconds     int64 = 300
	MaxTTLSeconds     int64 = 86400

	// SourceCommitHeader is the GitOps provenance header propagated by the
	// CloudIFF gateway and checked by cloudiff_preview_status.
	SourceCommitHeader = "X-CloudIFF-Source-Commit"

	// LegacyMode and LegacyListenPort are returned verbatim by GET /health.
	// listen_port 8080 is the container-internal port advertised by the
	// Python service, not the listening port (18215); it is preserved for
	// wire compatibility and documented in CONTRACT.md.
	LegacyMode       = "immutable-artifact"
	LegacyListenPort = 8080

	previewURLPrefix = "/preview/"
)

var (
	// PreviewIDPattern is the preview identifier contract: prv_ + 20 hex.
	PreviewIDPattern    = regexp.MustCompile(`^prv_[0-9a-f]{20}$`)
	slugPattern         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	imageIDPattern      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	sourceDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	sourceCommitPattern = regexp.MustCompile(`^[a-f0-9]{40,64}$`)
)

// CreateRequest is the validated form of POST /v1/previews.
type CreateRequest struct {
	PreviewID             string
	ProjectSlug           string
	TTLSeconds            int64
	ArtifactImageID       string
	ImmutableSourceDigest string
	SourceCommit          string
}

// Validate applies the checks in the same order as the legacy create():
// preview_id, project allowlist, TTL range, immutable digest, image id and
// the optional GitOps source commit.
func (r CreateRequest) Validate(allowed map[string]struct{}) *APIError {
	if !PreviewIDPattern.MatchString(r.PreviewID) {
		return apiError(400, "invalid_preview_id")
	}
	if _, ok := allowed[r.ProjectSlug]; !ok {
		return apiError(400, "project_not_allowed")
	}
	if r.TTLSeconds < MinTTLSeconds || r.TTLSeconds > MaxTTLSeconds {
		return apiError(400, "ttl_not_allowed")
	}
	if !sourceDigestPattern.MatchString(r.ImmutableSourceDigest) {
		return apiError(400, "invalid_immutable_source_digest")
	}
	if !imageIDPattern.MatchString(r.ArtifactImageID) {
		return apiError(400, "invalid_artifact_image_id")
	}
	if r.SourceCommit != "" && !sourceCommitPattern.MatchString(r.SourceCommit) {
		return apiError(400, "invalid_source_commit")
	}
	return nil
}

// ParseCreateRequest decodes the JSON body with the coercions the Python
// service performed (ttl_seconds accepts numbers and numeric strings and
// defaults on null/zero) and resolves the GitOps source commit from the
// header and the optional body field.
func ParseCreateRequest(body []byte, headerCommit string) (CreateRequest, *APIError) {
	fields := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &fields); err != nil {
			return CreateRequest{}, apiError(400, "invalid_json")
		}
	}
	req := CreateRequest{
		PreviewID:             rawString(fields["preview_id"]),
		ProjectSlug:           rawString(fields["project_slug"]),
		ArtifactImageID:       rawString(fields["artifact_image_id"]),
		ImmutableSourceDigest: rawString(fields["immutable_source_digest"]),
	}
	ttl, aerr := rawTTL(fields["ttl_seconds"])
	if aerr != nil {
		return CreateRequest{}, aerr
	}
	req.TTLSeconds = ttl

	fromHeader, aerr := normalizeSourceCommit(headerCommit)
	if aerr != nil {
		return CreateRequest{}, aerr
	}
	fromBody, aerr := normalizeSourceCommit(rawString(fields["source_commit"]))
	if aerr != nil {
		return CreateRequest{}, aerr
	}
	switch {
	case fromHeader != "" && fromBody != "" && fromHeader != fromBody:
		return CreateRequest{}, apiError(400, "source_commit_mismatch")
	case fromHeader != "":
		req.SourceCommit = fromHeader
	default:
		req.SourceCommit = fromBody
	}
	return req, nil
}

// normalizeSourceCommit lowercases and trims the header value, mirroring the
// portal and the forja agent. Empty means "not supplied" and is valid.
func normalizeSourceCommit(raw string) (string, *APIError) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", nil
	}
	if !sourceCommitPattern.MatchString(v) {
		return "", apiError(400, "invalid_source_commit")
	}
	return v, nil
}

func rawString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&n) == nil {
		return n.String()
	}
	return ""
}

// rawTTL reproduces int(a.get('ttl_seconds') or 3600): missing, null, zero
// and the empty string fall back to the default; numbers truncate toward zero.
func rawTTL(raw json.RawMessage) (int64, *APIError) {
	if len(raw) == 0 || string(raw) == "null" {
		return DefaultTTLSeconds, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "0" {
		return DefaultTTLSeconds, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0, apiError(400, "invalid_ttl")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return DefaultTTLSeconds, nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, apiError(400, "invalid_ttl")
		}
		return n, nil
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, apiError(400, "invalid_ttl")
	}
	if f == 0 {
		return DefaultTTLSeconds, nil
	}
	return int64(f), nil
}

// Preview is one row of the legacy previews table. SourceCommit is additive:
// the legacy table has no source-commit column, so the Go state starts it
// empty for imported rows.
type Preview struct {
	ID                    string `json:"id"`
	ProjectSlug           string `json:"project_slug"`
	ContainerName         string `json:"container_name"`
	URL                   string `json:"url"`
	CreatedAt             int64  `json:"created_at"`
	ExpiresAt             int64  `json:"expires_at"`
	Status                string `json:"status"`
	SiteDigest            string `json:"site_digest"`
	ArtifactImageID       string `json:"artifact_image_id"`
	ImmutableSourceDigest string `json:"immutable_source_digest"`
	SourceCommit          string `json:"source_commit"`
}

// PreviewView is the object returned by GET /v1/previews/{id}. Field order
// mirrors the Python dict: table columns first, then container_running and
// secrets_exposed. source_commit is inserted before container_running so the
// GitOps binding is visible in every read.
type PreviewView struct {
	ID                    string `json:"id"`
	ProjectSlug           string `json:"project_slug"`
	ContainerName         string `json:"container_name"`
	URL                   string `json:"url"`
	CreatedAt             int64  `json:"created_at"`
	ExpiresAt             int64  `json:"expires_at"`
	Status                string `json:"status"`
	SiteDigest            string `json:"site_digest"`
	ArtifactImageID       string `json:"artifact_image_id"`
	ImmutableSourceDigest string `json:"immutable_source_digest"`
	SourceCommit          string `json:"source_commit"`
	ContainerRunning      bool   `json:"container_running"`
	SecretsExposed        bool   `json:"secrets_exposed"`
}

// NewPreviewView builds the read projection for one preview.
func NewPreviewView(p Preview, running bool) PreviewView {
	return PreviewView{
		ID:                    p.ID,
		ProjectSlug:           p.ProjectSlug,
		ContainerName:         p.ContainerName,
		URL:                   p.URL,
		CreatedAt:             p.CreatedAt,
		ExpiresAt:             p.ExpiresAt,
		Status:                p.Status,
		SiteDigest:            p.SiteDigest,
		ArtifactImageID:       p.ArtifactImageID,
		ImmutableSourceDigest: p.ImmutableSourceDigest,
		SourceCommit:          p.SourceCommit,
		ContainerRunning:      running,
		SecretsExposed:        false,
	}
}

// CreatedPreview is the 201 body for a first create. published_ports is
// always an empty array, never null (the Python contract advertises no
// published ports because the preview is reached through the gateway).
type CreatedPreview struct {
	OK                    bool     `json:"ok"`
	Idempotent            bool     `json:"idempotent"`
	PreviewID             string   `json:"preview_id"`
	URL                   string   `json:"url"`
	Status                string   `json:"status"`
	ExpiresAt             int64    `json:"expires_at"`
	SiteDigest            string   `json:"site_digest"`
	ArtifactImageID       string   `json:"artifact_image_id"`
	ImmutableSourceDigest string   `json:"immutable_source_digest"`
	ImageUser             string   `json:"image_user"`
	PublishedPorts        []string `json:"published_ports"`
	Network               string   `json:"network"`
	SecretsExposed        bool     `json:"secrets_exposed"`
}

// ReplayedPreview is the 201 body when the same preview_id and artifact are
// replayed. The legacy service returned a strict subset of the create fields.
type ReplayedPreview struct {
	OK                    bool   `json:"ok"`
	Idempotent            bool   `json:"idempotent"`
	PreviewID             string `json:"preview_id"`
	URL                   string `json:"url"`
	Status                string `json:"status"`
	ExpiresAt             int64  `json:"expires_at"`
	ArtifactImageID       string `json:"artifact_image_id"`
	ImmutableSourceDigest string `json:"immutable_source_digest"`
	SecretsExposed        bool   `json:"secrets_exposed"`
}

// CreateOutcome carries exactly one of Created/Replayed. SourceCommit is the
// commit actually bound to the record; the handler echoes it as
// X-CloudIFF-Source-Commit on both 201 paths (D4).
type CreateOutcome struct {
	Replay       bool
	SourceCommit string
	Created      *CreatedPreview
	Replayed     *ReplayedPreview
}

// RemoveResult matches the two distinct legacy remove bodies. preview_id is
// present only when a record was removed; idempotent is present only when
// nothing existed.
type RemoveResult struct {
	OK             bool   `json:"ok"`
	Removed        bool   `json:"removed"`
	Idempotent     bool   `json:"idempotent,omitempty"`
	PreviewID      string `json:"preview_id,omitempty"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

// LegacyHealth is the exact GET /health body.
type LegacyHealth struct {
	OK             bool   `json:"ok"`
	Service        string `json:"service"`
	Mode           string `json:"mode"`
	ListenPort     int    `json:"listen_port"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

// Liveness is GET /healthz.
type Liveness struct {
	OK      bool   `json:"ok"`
	Service string `json:"service"`
	Version string `json:"version"`
}

// Readiness is GET /readyz on success.
type Readiness struct {
	OK     bool              `json:"ok"`
	Checks map[string]string `json:"checks"`
}

// ReadinessFailure is GET /readyz when a dependency is unavailable.
type ReadinessFailure struct {
	OK    bool   `json:"ok"`
	Dep   string `json:"dep"`
	Error string `json:"error"`
}

// ErrorResponse is the common error body.
type ErrorResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// PreviewURL builds the public preview URL from the configured base.
func PreviewURL(baseURL, id string) string {
	return strings.TrimRight(baseURL, "/") + previewURLPrefix + id + "/"
}

// ContainerName derives the container name exactly like the Python service:
// host = "prv-" + pid[4:], container = "cloudif-" + host.
func ContainerName(id string) string {
	if len(id) <= 4 {
		return "cloudif-prv-"
	}
	return "cloudif-prv-" + id[4:]
}

// SlugSet turns an allowlist slice into a lookup set.
func SlugSet(slugs []string) map[string]struct{} {
	out := make(map[string]struct{}, len(slugs))
	for _, s := range slugs {
		out[s] = struct{}{}
	}
	return out
}

// ValidSlug reports whether a string matches the shared CloudIFF slug regex.
func ValidSlug(slug string) bool { return slugPattern.MatchString(slug) }
