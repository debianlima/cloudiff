// Package domain holds the pure validation rules of the forja-agent.
//
// Every regular expression below is copied from the legacy Python agent so the
// same inputs are accepted and rejected. Nothing here performs I/O: this is the
// layer that contract tests can pin without a network or a filesystem.
package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// SlugRe is SLUG_RE: project slugs start alphanumeric and are 2-63 chars.
	SlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}$`)
	// ReleaseRe is RELEASE_RE: vMAJOR.MINOR.PATCH with no leading zeros.
	ReleaseRe = regexp.MustCompile(`^v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z.-]+)?$`)
	// CommitRe is COMMIT_RE: abbreviated or full hex commit ids.
	CommitRe = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	// MigrationRe is MIGRATION_RE: SQL files that sort by name.
	MigrationRe = regexp.MustCompile(`^[0-9][0-9A-Za-z_.-]*\.sql$`)
	// ProposalPathRe is _PROPOSAL_PATH_RE: only site/*.html may be proposed.
	ProposalPathRe = regexp.MustCompile(`^site/(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_.-]+\.html$`)
	// SHA256Re is _PROPOSAL_SHA_RE / _CHANGESET_DIGEST_RE: lowercase hex digest.
	SHA256Re = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// ProposalCommitRe is _PROPOSAL_COMMIT_RE: full 40-char commit id.
	ProposalCommitRe = regexp.MustCompile(`^[a-f0-9]{40}$`)
	// ApprovalRe is _PROPOSAL_APPROVAL_RE: apr_ followed by 20 hex chars.
	ApprovalRe = regexp.MustCompile(`^apr_[a-f0-9]{20}$`)
	// ArtifactRe is _CHANGESET_ARTIFACT_RE: art_ followed by 24 hex chars.
	ArtifactRe = regexp.MustCompile(`^art_[a-f0-9]{24}$`)
	// WorkspaceRe is _CHANGESET_WORKSPACE_RE: ws_ followed by 24 hex chars.
	WorkspaceRe = regexp.MustCompile(`^ws_[a-f0-9]{24}$`)
	// ImportSourceRe is _CLOUDIF_V122_SOURCE_RE: owner/repository only.
	ImportSourceRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	// ImportBranchRe is _CLOUDIF_V122_BRANCH_RE: one branch name component list.
	ImportBranchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,120}$`)
	// RepoSegmentRe is the Git path component rule of _v119_git_ephemeral_auth.
	RepoSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

const (
	// ReleaseMaxMigrations mirrors RELEASE_MAX_MIGRATIONS.
	ReleaseMaxMigrations = 200
	// ReleaseMaxBytes mirrors RELEASE_MAX_BYTES (4 MiB of decoded SQL).
	ReleaseMaxBytes = 4 * 1024 * 1024
	// ChangeSetMaxFiles mirrors _CHANGESET_MAX_FILES.
	ChangeSetMaxFiles = 100
	// ChangeSetMaxFileBytes mirrors _CHANGESET_MAX_FILE_BYTES (256 KiB).
	ChangeSetMaxFileBytes = 256 * 1024
	// ChangeSetMaxTotalBytes mirrors the 128 MiB ceiling enforced inside
	// _change_set_validate_payload. The 2 MiB _CHANGESET_MAX_TOTAL_BYTES
	// constant in the Python module is declared but never read; the Go
	// implementation follows the code path that runs.
	ChangeSetMaxTotalBytes = 128 * 1024 * 1024
	// ArtifactMaxBytes mirrors _CHANGESET_ARTIFACT_MAX_BYTES (64 MiB).
	ArtifactMaxBytes = 64 * 1024 * 1024
	// ArtifactMaxTTL mirrors the 24h ceiling on staged artifact expiry.
	ArtifactMaxTTL = 24 * time.Hour
	// MaxActivity mirrors the 100-entry activity ring.
	MaxActivity = 100
	// TimestampLayout is the legacy now() layout (local time, second precision).
	TimestampLayout = "2006-01-02T15:04:05"
)

// ValidChangeSetPath reproduces _CHANGESET_PATH_RE without lookahead: a
// relative path with non-empty segments, no backslash, no control characters
// and no ".." or ".git" segment. RE2 (Go's regexp) cannot express the three
// negative lookaheads of the Python pattern, so the rule is written out.
func ValidChangeSetPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") {
		return false
	}
	for _, r := range path {
		if r < 0x20 || r == '\\' || r == 0 {
			return false
		}
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == ".." || part == ".git" {
			return false
		}
	}
	return true
}

// ValidSlug reports whether the value is a legal project slug.
func ValidSlug(value string) bool { return SlugRe.MatchString(value) }

// SafeSlug lowercases and coerces a value into a slug-shaped string, the way
// _v117_slug / _v118_slug do: every run of characters outside [a-z0-9] becomes
// one dash, then leading and trailing dashes are removed. Note that dots and
// underscores are NOT preserved even though SLUG_RE accepts them in project
// slugs; that is what forgejo_repo_name() does.
func SafeSlug(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	pendingDash := false
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if pendingDash && b.Len() > 0 {
				b.WriteByte('-')
			}
			pendingDash = false
			b.WriteRune(r)
			continue
		}
		pendingDash = true
	}
	return strings.Trim(b.String(), "-")
}

// RepoName applies the canonical "cloudif-" prefix once, like
// forgejo_repo_name: an already-prefixed slug is not prefixed twice.
func RepoName(slug, prefix string) string {
	if prefix == "" {
		prefix = "cloudif-"
	}
	s := SafeSlug(slug)
	if strings.HasPrefix(s, prefix) {
		return s
	}
	return prefix + s
}

// LegacyRepoName is forgejo_legacy_repo_name: prefix + canonical repo, i.e.
// the duplicated-prefix name that older releases created.
func LegacyRepoName(slug, prefix string) string {
	if prefix == "" {
		prefix = "cloudif-"
	}
	return prefix + RepoName(slug, prefix)
}

// Now returns the legacy timestamp: local time without a zone suffix.
func Now() string { return time.Now().Format(TimestampLayout) }

// SHA256Hex returns the lowercase hex digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ParseApprovalNumber accepts an int-like JSON value in [1, 2147483647].
func ParseApprovalNumber(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		n := int(v)
		if n < 1 || n > 2147483647 {
			return 0, false
		}
		return n, true
	case int:
		if v < 1 || v > 2147483647 {
			return 0, false
		}
		return v, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 || n > 2147483647 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// ExactKeys reports whether data has exactly the wanted keys.
func ExactKeys(data map[string]any, wanted ...string) bool {
	if len(data) != len(wanted) {
		return false
	}
	for _, key := range wanted {
		if _, ok := data[key]; !ok {
			return false
		}
	}
	return true
}

// AllowedKeys reports whether every key in data is in allowed.
func AllowedKeys(data map[string]any, allowed ...string) bool {
	set := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		set[key] = struct{}{}
	}
	for key := range data {
		if _, ok := set[key]; !ok {
			return false
		}
	}
	return true
}

// SafeFilePath reproduces _v118_safe_path: the literal sequence "\\" becomes
// "/", leading slashes are dropped, and any ".." segment rejects the path.
// Single backslashes are preserved because the legacy helper never touched
// them; Forgejo then stores them as part of the file name.
func SafeFilePath(path string) string {
	path = strings.TrimSpace(strings.ReplaceAll(path, `\\`, "/"))
	path = strings.TrimLeft(path, "/")
	if path == "" {
		return ""
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return ""
		}
	}
	return path
}

// SafeBranch is the branch validator of the FileOps routes: the legacy code
// accepted any non-empty string and defaulted to main. Values containing
// control characters, spaces or leading dashes would be interpolated into a
// ref or a query, so they are rejected instead of silently corrupting the
// request.
func SafeBranch(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "main"
	}
	if len(value) > 128 || strings.HasPrefix(value, "-") {
		return ""
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\\' || r == '?' || r == '#' || r == '%' {
			return ""
		}
	}
	if strings.Contains(value, "..") || strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") {
		return ""
	}
	return value
}
