package domain

import (
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Change is one normalized entry of a change set, mirroring the "clean"
// dictionaries built by _change_set_validate_payload.
type Change struct {
	Operation      string
	Path           string
	EffectivePath  string
	ExpectedSHA256 string
	ArtifactID     string
	ContentBase64  string
	ContentSHA256  string
	Size           int64
}

// ChangeSet is a validated change-set request.
type ChangeSet struct {
	Slug            string
	Base            string
	WorkspaceID     string
	ChangeSetDigest string
	ArchiveSHA256   string
	Ref             string
	Title           string
	Description     string
	Trace           string
	ApprovalID      string
	RequestedBy     string
	Changes         []Change
}

// ArtifactLoader proves that a staged artifact exists, belongs to the project
// and still matches its digest. It mirrors _change_set_artifact_load, which
// the Python validator calls while validating the payload.
type ArtifactLoader func(artifactID, sha256 string, size int64) ([]byte, error)

// ValidationError carries the legacy error slug returned to the caller.
type ValidationError struct {
	Code string
}

func (e *ValidationError) Error() string { return e.Code }

func invalid(code string) error { return &ValidationError{Code: code} }

// ValidateChangeSet reproduces _change_set_validate_payload. On success it
// returns the normalized request; on failure the error is a *ValidationError
// whose Code is exactly the legacy error string.
func ValidateChangeSet(data map[string]any, loadArtifact ArtifactLoader) (ChangeSet, error) {
	required := []string{
		"project_slug", "base_branch", "workspace_id", "change_set_digest", "archive_sha256",
		"ref", "title", "description", "changes", "trace_id", "approval_id", "requested_by",
	}
	if !ExactKeys(data, required...) {
		return ChangeSet{}, invalid("invalid_request_fields")
	}
	slug := str(data["project_slug"])
	base := str(data["base_branch"])
	workspaceID := str(data["workspace_id"])
	changeDigest := strings.ToLower(str(data["change_set_digest"]))
	archiveSHA := strings.ToLower(str(data["archive_sha256"]))
	ref := str(data["ref"])
	title := str(data["title"])
	description := str(data["description"])
	trace := str(data["trace_id"])
	approvalID := str(data["approval_id"])
	requestedBy := str(data["requested_by"])

	if !ValidSlug(slug) || base != "main" || ref != "main" {
		return ChangeSet{}, invalid("invalid_project_or_base")
	}
	if !WorkspaceRe.MatchString(workspaceID) || !SHA256Re.MatchString(changeDigest) || !SHA256Re.MatchString(archiveSHA) {
		return ChangeSet{}, invalid("invalid_workspace_or_digest")
	}
	if !ApprovalRe.MatchString(approvalID) || trace == "" || requestedBy == "" {
		return ChangeSet{}, invalid("invalid_approval_identity")
	}
	if utf8.RuneCountInString(title) < 4 || utf8.RuneCountInString(title) > 160 || utf8.RuneCountInString(description) > 4000 {
		return ChangeSet{}, invalid("invalid_title_or_description")
	}
	rawChanges, ok := data["changes"].([]any)
	if !ok || len(rawChanges) < 1 || len(rawChanges) > ChangeSetMaxFiles {
		return ChangeSet{}, invalid("invalid_changes")
	}

	seen := map[string]struct{}{}
	var total int64
	normalized := make([]Change, 0, len(rawChanges))
	for _, entry := range rawChanges {
		item, ok := entry.(map[string]any)
		if !ok {
			return ChangeSet{}, invalid("invalid_change")
		}
		operation := str(item["operation"])
		path := str(item["path"])
		effective := path
		if v, exists := item["effective_path"]; exists {
			effective = str(v)
		}
		if !validOperation(operation) || !ValidChangeSetPath(path) || !ValidChangeSetPath(effective) ||
			hasBadPathPart(path) || hasBadPathPart(effective) {
			return ChangeSet{}, invalid("invalid_change_path_or_operation")
		}
		if _, duplicate := seen[effective]; duplicate {
			return ChangeSet{}, invalid("duplicate_change_path")
		}
		seen[effective] = struct{}{}
		expected := str(item["expected_sha256"])
		if (operation == "update" || operation == "delete") && !SHA256Re.MatchString(expected) {
			return ChangeSet{}, invalid("expected_sha256_required")
		}
		change := Change{Operation: operation, Path: path, EffectivePath: effective, ExpectedSHA256: expected}
		switch operation {
		case "create", "update", "mkdir":
			artifactID := str(item["artifact_id"])
			encoded := item["content_base64"]
			switch {
			case operation == "mkdir":
				if artifactID != "" || !isString(encoded) {
					return ChangeSet{}, invalid("invalid_mkdir_content")
				}
				raw, err := base64.StdEncoding.DecodeString(str(encoded))
				if err != nil || len(raw) != 0 {
					return ChangeSet{}, invalid("invalid_mkdir_content")
				}
				change.ContentBase64 = ""
				change.ContentSHA256 = SHA256Hex(raw)
				change.Size = 0
			case artifactID != "":
				if encoded != nil && str(encoded) != "" {
					return ChangeSet{}, invalid("multiple_content_sources")
				}
				contentSHA := strings.ToLower(str(item["content_sha256"]))
				size, ok := int64Value(item["size"])
				if !ArtifactRe.MatchString(artifactID) || !SHA256Re.MatchString(contentSHA) || !ok || size < 0 || size > ArtifactMaxBytes {
					return ChangeSet{}, invalid("invalid_artifact_metadata")
				}
				if loadArtifact == nil {
					return ChangeSet{}, invalid("invalid_artifact_metadata")
				}
				if _, err := loadArtifact(artifactID, contentSHA, size); err != nil {
					return ChangeSet{}, &ValidationError{Code: artifactErrorCode(err)}
				}
				total += size
				if total > ChangeSetMaxTotalBytes {
					return ChangeSet{}, invalid("change_set_too_large")
				}
				change.ArtifactID = artifactID
				change.ContentSHA256 = contentSHA
				change.Size = size
			default:
				if !isString(encoded) {
					return ChangeSet{}, invalid("content_base64_required")
				}
				raw, err := base64.StdEncoding.DecodeString(str(encoded))
				if err != nil {
					return ChangeSet{}, invalid("invalid_content_base64")
				}
				if len(raw) > ChangeSetMaxFileBytes || strings.ContainsRune(string(raw), 0) {
					return ChangeSet{}, invalid("invalid_content")
				}
				if !utf8.Valid(raw) {
					return ChangeSet{}, invalid("invalid_content_utf8")
				}
				total += int64(len(raw))
				if total > ChangeSetMaxTotalBytes {
					return ChangeSet{}, invalid("change_set_too_large")
				}
				contentSHA := SHA256Hex(raw)
				size, _ := int64Value(item["size"])
				if str(item["content_sha256"]) != contentSHA || size != int64(len(raw)) {
					return ChangeSet{}, invalid("content_metadata_mismatch")
				}
				change.ContentBase64 = base64.StdEncoding.EncodeToString(raw)
				change.ContentSHA256 = contentSHA
				change.Size = int64(len(raw))
			}
		}
		normalized = append(normalized, change)
	}

	computed := CanonicalChangeSetDigest(slug, ref, archiveSHA, title, description, normalized)
	if computed != changeDigest {
		return ChangeSet{}, invalid("change_set_digest_mismatch")
	}
	return ChangeSet{
		Slug: slug, Base: base, WorkspaceID: workspaceID, ChangeSetDigest: changeDigest,
		ArchiveSHA256: archiveSHA, Ref: ref, Title: title, Description: description,
		Trace: trace, ApprovalID: approvalID, RequestedBy: requestedBy, Changes: normalized,
	}, nil
}

func artifactErrorCode(err error) string {
	var v *ValidationError
	if errors.As(err, &v) {
		return v.Code
	}
	msg := err.Error()
	switch msg {
	case "invalid_artifact_id", "artifact_not_staged", "artifact_metadata_invalid",
		"artifact_binding_mismatch", "artifact_stage_expired", "artifact_integrity_failed":
		return msg
	}
	return "artifact_not_staged"
}

func validOperation(op string) bool {
	switch op {
	case "create", "update", "delete", "mkdir":
		return true
	}
	return false
}

func hasBadPathPart(path string) bool {
	for _, part := range strings.Split(path, "/") {
		switch part {
		case "", ".", "..", ".git":
			return true
		}
	}
	return false
}

func isString(value any) bool {
	_, ok := value.(string)
	return ok
}

// str mirrors Python's str(value or ""): nil becomes "", numbers use their
// shortest representation and booleans become "True"/"False".
func str(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func int64Value(value any) (int64, bool) {
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// CanonicalChangeSetDigest reproduces _change_set_canonical_digest: SHA-256 of
// json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(',', ':')).
func CanonicalChangeSetDigest(slug, ref, archiveSHA, title, description string, changes []Change) string {
	value := map[string]any{
		"version":        1,
		"project_slug":   slug,
		"ref":            ref,
		"archive_sha256": archiveSHA,
		"title":          title,
		"description":    description,
		"changes":        changeMaps(changes),
	}
	return SHA256Hex([]byte(canonicalJSON(value)))
}

func changeMaps(changes []Change) []any {
	out := make([]any, 0, len(changes))
	for _, change := range changes {
		item := map[string]any{"operation": change.Operation, "path": change.Path}
		if change.EffectivePath != "" && change.EffectivePath != change.Path {
			item["effective_path"] = change.EffectivePath
		}
		switch change.Operation {
		case "create", "update", "mkdir":
			if change.ArtifactID == "" {
				item["content_base64"] = change.ContentBase64
			} else {
				item["artifact_id"] = change.ArtifactID
			}
			item["content_sha256"] = change.ContentSHA256
			item["size"] = change.Size
		}
		if change.Operation == "update" || change.Operation == "delete" {
			item["expected_sha256"] = change.ExpectedSHA256
		}
		out = append(out, item)
	}
	return out
}

// canonicalJSON renders a Python-compatible compact JSON document: map keys
// sorted, no spaces, ensure_ascii=False escaping rules.
func canonicalJSON(value any) string {
	var b strings.Builder
	writeCanonical(&b, value)
	return b.String()
}

func writeCanonical(b *strings.Builder, value any) {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writePythonString(b, v)
	case int:
		b.WriteString(strconv.Itoa(v))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case float64:
		b.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
	case []any:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, item)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writePythonString(b, key)
			b.WriteByte(':')
			writeCanonical(b, v[key])
		}
		b.WriteByte('}')
	default:
		fmt.Fprintf(b, "%v", v)
	}
}

// writePythonString matches json.encoder.py_encode_basestring with
// ensure_ascii=False: \\ and \" plus the short escapes for \b \f \n \r \t and
// \u00XX for the remaining C0 controls. Valid UTF-8 is emitted as-is.
func writePythonString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}
