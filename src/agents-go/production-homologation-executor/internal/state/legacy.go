package state

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

// SQLiteRunner executes a read-only query against a SQLite database and
// returns sqlite3's -json output. It exists so the importer can be tested
// without a SQLite binary and so the Go binary never links a SQLite driver.
type SQLiteRunner interface {
	QueryJSON(ctx context.Context, dbPath, query string) ([]byte, error)
}

// ExecSQLiteRunner shells out to the sqlite3 CLI in read-only mode.
type ExecSQLiteRunner struct {
	Binary string // default "sqlite3"
}

// QueryJSON implements SQLiteRunner.
func (r ExecSQLiteRunner) QueryJSON(ctx context.Context, dbPath, query string) ([]byte, error) {
	bin := r.Binary
	if bin == "" {
		bin = "sqlite3"
	}
	cmd := exec.CommandContext(ctx, bin, "-readonly", "-json", dbPath, query)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, fmt.Errorf("sqlite3 query failed: %w: %s", err, msg)
	}
	return out, nil
}

const (
	legacyReleasesQuery = `SELECT id, execution_id, project_slug, image_id, container_name, status, ` +
		`created_at, activated_at, removed_at, previous_release_id, health_sha256, result_json ` +
		`FROM releases ORDER BY id`
	legacyStateQuery = `SELECT key, value FROM state`
)

// ImportSQLite converts a legacy state.sqlite3 into the JSON state document.
// It performs no writes: the caller decides where to persist the result.
func ImportSQLite(ctx context.Context, runner SQLiteRunner, dbPath string) (domain.State, error) {
	st := domain.NewState()

	raw, err := runner.QueryJSON(ctx, dbPath, legacyReleasesQuery)
	if err != nil {
		return domain.State{}, fmt.Errorf("read legacy releases: %w", err)
	}
	rows, err := decodeLegacyRows(raw)
	if err != nil {
		return domain.State{}, fmt.Errorf("decode legacy releases: %w", err)
	}
	for _, row := range rows {
		rel, err := row.release()
		if err != nil {
			return domain.State{}, err
		}
		st.Releases = append(st.Releases, rel)
	}

	stateRaw, err := runner.QueryJSON(ctx, dbPath, legacyStateQuery)
	if err != nil {
		return domain.State{}, fmt.Errorf("read legacy state: %w", err)
	}
	stateRows, err := decodeLegacyRows(stateRaw)
	if err != nil {
		return domain.State{}, fmt.Errorf("decode legacy state: %w", err)
	}
	for _, row := range stateRows {
		key, _ := row.str("key")
		if key != "current_release_id" {
			continue
		}
		rawValue, ok := row.raw("value")
		if !ok || isJSONNull(rawValue) {
			continue
		}
		id, err := parseInt64(rawValue)
		if err != nil {
			return domain.State{}, fmt.Errorf("legacy current_release_id: %w", err)
		}
		st.CurrentReleaseID = &id
	}

	if err := st.Validate(); err != nil {
		return domain.State{}, fmt.Errorf("legacy state is inconsistent: %w", err)
	}
	return st, nil
}

// legacyRow is a lenient map view of one sqlite3 -json row: SQLite dynamic
// typing can surface numeric columns as JSON strings.
type legacyRow map[string]json.RawMessage

func decodeLegacyRows(raw []byte) ([]legacyRow, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var rows []legacyRow
	if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (r legacyRow) raw(key string) (json.RawMessage, bool) {
	v, ok := r[key]
	return v, ok
}

func (r legacyRow) str(key string) (string, error) {
	raw, ok := r[key]
	if !ok || isJSONNull(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		return n.String(), nil
	}
	return "", fmt.Errorf("column %q is not a string: %s", key, string(raw))
}

func (r legacyRow) int64(key string) (int64, error) {
	raw, ok := r[key]
	if !ok || isJSONNull(raw) {
		return 0, nil
	}
	return parseInt64(raw)
}

func (r legacyRow) nullableInt64(key string) (*int64, error) {
	raw, ok := r[key]
	if !ok || isJSONNull(raw) {
		return nil, nil
	}
	v, err := parseInt64(raw)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (r legacyRow) release() (domain.Release, error) {
	var rel domain.Release
	var err error
	if rel.ID, err = r.int64("id"); err != nil {
		return rel, fmt.Errorf("release id: %w", err)
	}
	if rel.ExecutionID, err = r.str("execution_id"); err != nil {
		return rel, fmt.Errorf("release %d execution_id: %w", rel.ID, err)
	}
	if rel.ProjectSlug, err = r.str("project_slug"); err != nil {
		return rel, fmt.Errorf("release %d project_slug: %w", rel.ID, err)
	}
	if rel.ImageID, err = r.str("image_id"); err != nil {
		return rel, fmt.Errorf("release %d image_id: %w", rel.ID, err)
	}
	if rel.ContainerName, err = r.str("container_name"); err != nil {
		return rel, fmt.Errorf("release %d container_name: %w", rel.ID, err)
	}
	if rel.Status, err = r.str("status"); err != nil {
		return rel, fmt.Errorf("release %d status: %w", rel.ID, err)
	}
	if rel.CreatedAt, err = r.int64("created_at"); err != nil {
		return rel, fmt.Errorf("release %d created_at: %w", rel.ID, err)
	}
	if rel.ActivatedAt, err = r.int64("activated_at"); err != nil {
		return rel, fmt.Errorf("release %d activated_at: %w", rel.ID, err)
	}
	if rel.RemovedAt, err = r.int64("removed_at"); err != nil {
		return rel, fmt.Errorf("release %d removed_at: %w", rel.ID, err)
	}
	if rel.PreviousReleaseID, err = r.nullableInt64("previous_release_id"); err != nil {
		return rel, fmt.Errorf("release %d previous_release_id: %w", rel.ID, err)
	}
	if rel.HealthSHA256, err = r.str("health_sha256"); err != nil {
		return rel, fmt.Errorf("release %d health_sha256: %w", rel.ID, err)
	}
	resultJSON, err := r.str("result_json")
	if err != nil {
		return rel, fmt.Errorf("release %d result_json: %w", rel.ID, err)
	}
	if resultJSON == "" {
		rel.Result = json.RawMessage(`{}`)
	} else {
		rel.Result = json.RawMessage(resultJSON)
	}
	return rel, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func parseInt64(raw json.RawMessage) (int64, error) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		var s string
		if err2 := json.Unmarshal(raw, &s); err2 != nil {
			return 0, fmt.Errorf("not a number: %s", string(raw))
		}
		n = json.Number(strings.TrimSpace(s))
	}
	v, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("not an integer: %s", string(raw))
	}
	return v, nil
}
