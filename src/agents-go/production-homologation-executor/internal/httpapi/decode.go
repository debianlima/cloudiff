package httpapi

import (
	"bytes"
	"encoding/json"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

// decodeDeploy enforces the exact key set {project_slug, artifact_image_id,
// execution_id} and the Python validation order: key set, project, execution
// id, image id.
func decodeDeploy(body []byte) (domain.DeployRequest, error) {
	obj, err := decodeObject(body)
	if err != nil {
		return domain.DeployRequest{}, err
	}
	if !sameKeySet(obj, "project_slug", "artifact_image_id", "execution_id") {
		return domain.DeployRequest{}, domain.Invalid(domain.CodeInvalidRequest)
	}
	slug, ok := stringField(obj, "project_slug")
	if !ok {
		return domain.DeployRequest{}, domain.Invalid(domain.CodeProjectNotAllowed)
	}
	executionID, ok := stringField(obj, "execution_id")
	if !ok {
		return domain.DeployRequest{}, domain.Invalid(domain.CodeInvalidExecutionID)
	}
	imageID, ok := stringField(obj, "artifact_image_id")
	if !ok {
		return domain.DeployRequest{}, domain.Invalid(domain.CodeInvalidImageID)
	}
	return domain.DeployRequest{ProjectSlug: slug, ArtifactImageID: imageID, ExecutionID: executionID}, nil
}

// decodeRollback enforces the exact key set {project_slug, execution_id}.
func decodeRollback(body []byte) (domain.RollbackRequest, error) {
	obj, err := decodeObject(body)
	if err != nil {
		return domain.RollbackRequest{}, err
	}
	if !sameKeySet(obj, "project_slug", "execution_id") {
		return domain.RollbackRequest{}, domain.Invalid(domain.CodeInvalidRequest)
	}
	slug, ok := stringField(obj, "project_slug")
	if !ok {
		return domain.RollbackRequest{}, domain.Invalid(domain.CodeProjectNotAllowed)
	}
	executionID, ok := stringField(obj, "execution_id")
	if !ok {
		return domain.RollbackRequest{}, domain.Invalid(domain.CodeInvalidExecutionID)
	}
	return domain.RollbackRequest{ProjectSlug: slug, ExecutionID: executionID}, nil
}

func decodeObject(body []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		// A missing body behaves like {} in Python and fails the key-set check.
		return map[string]json.RawMessage{}, nil
	}
	if !json.Valid(trimmed) {
		return nil, domain.Invalid(domain.CodeInvalidJSON)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		// Valid JSON that is not an object (array, string, number, bool).
		return nil, domain.Invalid(domain.CodeInvalidRequest)
	}
	if obj == nil {
		// Valid JSON "null": Python's set(None) path failed the key-set check.
		return map[string]json.RawMessage{}, nil
	}
	return obj, nil
}

func sameKeySet(obj map[string]json.RawMessage, keys ...string) bool {
	if len(obj) != len(keys) {
		return false
	}
	for _, k := range keys {
		if _, ok := obj[k]; !ok {
			return false
		}
	}
	return true
}

func stringField(obj map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := obj[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}
