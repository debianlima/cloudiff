package executor

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

var (
	imageIDRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	deployIDRe   = regexp.MustCompile(`^prd_[0-9a-f]{24}$`)
	rollbackIDRe = regexp.MustCompile(`^prb_[0-9a-f]{24}$`)
)

// DeployRequest is the exact POST /v1/deploy body.
type DeployRequest struct {
	ProjectSlug     string `json:"project_slug"`
	ArtifactImageID string `json:"artifact_image_id"`
	ExecutionID     string `json:"execution_id"`
}

// RollbackRequest is the exact POST /v1/rollback body.
type RollbackRequest struct {
	ProjectSlug string `json:"project_slug"`
	ExecutionID string `json:"execution_id"`
}

// HealthSample mirrors probe.Sample in responses.
type HealthSample struct {
	Status int    `json:"status"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// DeployCore is the object stored in result_json and returned by deploy. Field
// order matches the Python dict insertion order.
type DeployCore struct {
	OK                bool          `json:"ok"`
	Status            string        `json:"status"`
	ProjectSlug       string        `json:"project_slug"`
	ArtifactImageID   string        `json:"artifact_image_id"`
	ContainerName     string        `json:"container_name"`
	PreviousReleaseID *int64        `json:"previous_release_id"`
	InternalHealth    *HealthSample `json:"internal_health"`
	ExternalHealth    *HealthSample `json:"external_health"`
	BodySHA256        string        `json:"body_sha256"`
	AtomicSwitch      bool          `json:"atomic_switch"`
	PublicTraffic     bool          `json:"public_traffic"`
	RollbackReady     bool          `json:"rollback_ready"`
	SecretsExposed    bool          `json:"secrets_exposed"`
}

// DeployResponse adds release_id and idempotent at the end, like the Python
// result | {'release_id': ..., 'idempotent': ...}.
type DeployResponse struct {
	DeployCore
	ReleaseID  *int64 `json:"release_id,omitempty"`
	Idempotent bool   `json:"idempotent"`
}

// RollbackResponse is the POST /v1/rollback success body.
type RollbackResponse struct {
	OK              bool         `json:"ok"`
	Status          string       `json:"status"`
	FromReleaseID   int64        `json:"from_release_id"`
	ToReleaseID     int64        `json:"to_release_id"`
	ArtifactImageID string       `json:"artifact_image_id"`
	ExternalHealth  HealthSample `json:"external_health"`
	AtomicSwitch    bool         `json:"atomic_switch"`
	PublicTraffic   bool         `json:"public_traffic"`
	SecretsExposed  bool         `json:"secrets_exposed"`
}

// ReleaseView is the current release object in GET /v1/status. It carries the
// stored result_json string exactly like the legacy row.
type ReleaseView struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	BodySHA256        string `json:"body_sha256"`
	ResultJSON        string `json:"result_json"`
}

// HistoryView is one entry of the status history.
type HistoryView struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	BodySHA256        string `json:"body_sha256"`
}

// StatusResponse is the GET /v1/status body.
type StatusResponse struct {
	OK             bool          `json:"ok"`
	ProjectSlug    string        `json:"project_slug"`
	Current        *ReleaseView  `json:"current"`
	History        []HistoryView `json:"history"`
	PublicURL      string        `json:"public_url"`
	PublicTraffic  bool          `json:"public_traffic"`
	SecretsExposed bool          `json:"secrets_exposed"`
}

func decodeObject(body []byte, required []string) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, invalid("invalid_request")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, invalid("invalid_json")
	}
	if obj == nil || len(obj) != len(required) {
		return nil, invalid("invalid_request")
	}
	for _, key := range required {
		if _, ok := obj[key]; !ok {
			return nil, invalid("invalid_request")
		}
	}
	return obj, nil
}

func stringValue(raw json.RawMessage) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// DecodeDeploy parses the exact deploy body in the same validation order as
// the Python `deploy` function: key set, project slug, execution id, image id.
func DecodeDeploy(body []byte, expectedSlug string) (DeployRequest, error) {
	obj, err := decodeObject(body, []string{"project_slug", "artifact_image_id", "execution_id"})
	if err != nil {
		return DeployRequest{}, err
	}
	slug, ok := stringValue(obj["project_slug"])
	if !ok || slug != expectedSlug {
		return DeployRequest{}, invalid("invalid_request")
	}
	eid, ok := stringValue(obj["execution_id"])
	if !ok || !deployIDRe.MatchString(eid) {
		return DeployRequest{}, invalid("invalid_execution_id")
	}
	image, ok := stringValue(obj["artifact_image_id"])
	if !ok || !imageIDRe.MatchString(image) {
		return DeployRequest{}, invalid("invalid_image_id")
	}
	return DeployRequest{ProjectSlug: slug, ArtifactImageID: image, ExecutionID: eid}, nil
}

// DecodeRollback parses the exact rollback body.
func DecodeRollback(body []byte, expectedSlug string) (RollbackRequest, error) {
	obj, err := decodeObject(body, []string{"project_slug", "execution_id"})
	if err != nil {
		return RollbackRequest{}, err
	}
	slug, ok := stringValue(obj["project_slug"])
	if !ok || slug != expectedSlug {
		return RollbackRequest{}, invalid("invalid_request")
	}
	eid, ok := stringValue(obj["execution_id"])
	if !ok || !rollbackIDRe.MatchString(eid) {
		return RollbackRequest{}, invalid("invalid_execution_id")
	}
	return RollbackRequest{ProjectSlug: slug, ExecutionID: eid}, nil
}

// rootless reports whether the image user is acceptable. It reproduces the
// Python rule: split on ':' and reject empty, "0" and "root".
func rootless(user string) bool {
	first := strings.Split(user, ":")[0]
	switch first {
	case "", "0", "root":
		return false
	default:
		return true
	}
}
