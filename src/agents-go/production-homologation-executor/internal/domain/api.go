package domain

import "encoding/json"

// SmokeProof is the digest of the candidate's /__cloudif_health response.
// Field order matches the Python response body.
type SmokeProof struct {
	Status int    `json:"status"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// RuntimePolicy is the non-secret description of the candidate runtime that
// the Python executor reports on every deploy.
type RuntimePolicy struct {
	User           string   `json:"user"`
	ReadOnly       bool     `json:"read_only"`
	CapDrop        []string `json:"cap_drop"`
	PublishedPorts []int    `json:"published_ports"`
	NetworkAlias   string   `json:"network_alias"`
}

// DeployResult is the JSON body of a successful POST /v1/deploy that created
// a release. It is also the object persisted as releases.result.
type DeployResult struct {
	OK                bool          `json:"ok"`
	Status            string        `json:"status"`
	ProjectSlug       string        `json:"project_slug"`
	ArtifactImageID   string        `json:"artifact_image_id"`
	ContainerName     string        `json:"container_name"`
	PreviousReleaseID *int64        `json:"previous_release_id"`
	PreSwitchSmoke    SmokeProof    `json:"pre_switch_smoke"`
	PostSwitchSmoke   SmokeProof    `json:"post_switch_smoke"`
	Runtime           RuntimePolicy `json:"runtime"`
	AtomicSwitch      bool          `json:"atomic_switch"`
	RollbackReady     bool          `json:"rollback_ready"`
	SecretsExposed    bool          `json:"secrets_exposed"`
}

// DeployResponse is DeployResult plus the assigned release id and the
// idempotency flag, in the exact Python key order.
type DeployResponse struct {
	DeployResult
	ReleaseID  int64 `json:"release_id"`
	Idempotent bool  `json:"idempotent"`
}

// ReplayResponse is what POST /v1/deploy returns when the same execution_id
// is seen again. The Python executor echoes the stored release row plus the
// parsed result object; that shape is part of the frozen contract.
type ReplayResponse struct {
	ID                int64           `json:"id"`
	ExecutionID       string          `json:"execution_id"`
	ProjectSlug       string          `json:"project_slug"`
	ImageID           string          `json:"image_id"`
	ContainerName     string          `json:"container_name"`
	Status            string          `json:"status"`
	CreatedAt         int64           `json:"created_at"`
	ActivatedAt       int64           `json:"activated_at"`
	RemovedAt         int64           `json:"removed_at"`
	PreviousReleaseID *int64          `json:"previous_release_id"`
	HealthSHA256      string          `json:"health_sha256"`
	Result            json.RawMessage `json:"result"`
	Idempotent        bool            `json:"idempotent"`
	SecretsExposed    bool            `json:"secrets_exposed"`
}

// DeployOutcome carries exactly one of Created or Replay.
type DeployOutcome struct {
	Created *DeployResponse
	Replay  *ReplayResponse
}

// RollbackResponse is the JSON body of a successful POST /v1/rollback.
type RollbackResponse struct {
	OK              bool       `json:"ok"`
	Status          string     `json:"status"`
	ProjectSlug     string     `json:"project_slug"`
	FromReleaseID   int64      `json:"from_release_id"`
	ToReleaseID     int64      `json:"to_release_id"`
	ArtifactImageID string     `json:"artifact_image_id"`
	PreSwitchSmoke  SmokeProof `json:"pre_switch_smoke"`
	PostSwitchSmoke SmokeProof `json:"post_switch_smoke"`
	AtomicSwitch    bool       `json:"atomic_switch"`
	SecretsExposed  bool       `json:"secrets_exposed"`
}

// CurrentRelease is the /v1/status view of the active release. It keeps the
// Python quirk of exposing the stored result as a JSON string in
// "result_json".
type CurrentRelease struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ProjectSlug       string `json:"project_slug"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	ActivatedAt       int64  `json:"activated_at"`
	RemovedAt         int64  `json:"removed_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	HealthSHA256      string `json:"health_sha256"`
	ResultJSON        string `json:"result_json"`
}

// HistoryEntry is one element of /v1/status history (no result payload).
type HistoryEntry struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	ActivatedAt       int64  `json:"activated_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	HealthSHA256      string `json:"health_sha256"`
}

// StatusResponse is the JSON body of GET /v1/status.
type StatusResponse struct {
	OK             bool            `json:"ok"`
	ProjectSlug    string          `json:"project_slug"`
	Current        *CurrentRelease `json:"current"`
	History        []HistoryEntry  `json:"history"`
	PublicPath     string          `json:"public_path"`
	SecretsExposed bool            `json:"secrets_exposed"`
}

// HealthResponse is the body of GET /health and GET /healthz.
type HealthResponse struct {
	OK             bool   `json:"ok"`
	Service        string `json:"service"`
	ProjectSlug    string `json:"project_slug"`
	AtomicSwitch   bool   `json:"atomic_switch"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

// ErrorResponse is the validation/auth/not-found envelope.
type ErrorResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// OperationFailedResponse is the 502 envelope. It deliberately carries no
// internal detail.
type OperationFailedResponse struct {
	OK             bool   `json:"ok"`
	Error          string `json:"error"`
	SecretsExposed bool   `json:"secrets_exposed"`
}

// ReadyResponse is the body of GET /readyz.
type ReadyResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// DeployRequest is a validated POST /v1/deploy payload.
type DeployRequest struct {
	ProjectSlug     string
	ArtifactImageID string
	ExecutionID     string
}

// RollbackRequest is a validated POST /v1/rollback payload.
type RollbackRequest struct {
	ProjectSlug string
	ExecutionID string
}
