package api

import (
	"context"
	"math"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
)

// Operation polling for the lifecycle routes that the legacy Python handler
// answered by querying Komodo Mongo through `mongosh` inside the Mongo
// container (`komodo_query_updates`, cloudif-komodo-agent.py:1201).
//
// The Go agent has no Mongo client and never runs `docker exec`. It asks the
// Komodo read API instead: `GetUpdate{id}` when available, falling back to
// `ListUpdates` and matching the operation id. A missing/unavailable update is
// reported as an empty map, so callers fail closed instead of fabricating
// success.

// normalizeUpdateDoc mirrors the legacy projection returned by
// komodo_query_updates: id, operation, status, success, start_ts, end_ts,
// target, operator and the last 50 log entries.
func normalizeUpdateDoc(operationID string, doc map[string]any) map[string]any {
	logs := []any{}
	if raw, ok := doc["logs"].([]any); ok {
		if len(raw) > 50 {
			raw = raw[len(raw)-50:]
		}
		logs = append(logs, raw...)
	}
	return map[string]any{
		"id":        operationID,
		"operation": doc["operation"],
		"status":    doc["status"],
		"success":   doc["success"],
		"start_ts":  doc["start_ts"],
		"end_ts":    doc["end_ts"],
		"target":    doc["target"],
		"operator":  doc["operator"],
		"logs":      logs,
	}
}

func isUpdateDoc(doc map[string]any) bool {
	if doc == nil {
		return false
	}
	for _, key := range []string{"operation", "status", "success", "start_ts", "end_ts", "logs", "target"} {
		if _, ok := doc[key]; ok {
			return true
		}
	}
	return false
}

// komodoUpdateSnapshot returns the normalized update record for operationID or
// nil when neither read API produced it.
func (s *Server) komodoUpdateSnapshot(ctx context.Context, operationID string) map[string]any {
	operationID = strings.TrimSpace(operationID)
	if operationID == "" || s.komodo == nil {
		return nil
	}
	res := s.komodoCall(ctx, komodo.Read, "GetUpdate", map[string]any{"id": operationID})
	if res.OK {
		if doc, ok := decodeMap(res.Data); ok {
			if !isUpdateDoc(doc) {
				if inner, hasData := doc["data"].(map[string]any); hasData && isUpdateDoc(inner) {
					doc = inner
				}
			}
			if isUpdateDoc(doc) {
				return normalizeUpdateDoc(operationID, doc)
			}
		}
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListUpdates", map[string]any{"limit": 100})
	if !listed.OK {
		return nil
	}
	for _, raw := range listItems(listed.Data) {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if resourceIDOf(item) == operationID || strVal(item["id"]) == operationID {
			return normalizeUpdateDoc(operationID, item)
		}
	}
	return nil
}

// pollKomodoUpdate mirrors _cloudif_pub_wait_operation / the v53c poll loop:
// poll every operationPollInterval until the update has an end_ts or
// success=false, the deadline expires or the context is cancelled. It returns
// the final normalized record ({} when none) and the per-poll snapshots in the
// legacy {elapsed,status,success,end_ts} shape.
func (s *Server) pollKomodoUpdate(ctx context.Context, operationID string, timeout time.Duration) (map[string]any, []any) {
	final := map[string]any{}
	snapshots := []any{}
	if strings.TrimSpace(operationID) == "" {
		return final, snapshots
	}
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	interval := s.operationPollInterval
	if interval <= 0 {
		interval = 4 * time.Second
	}
	deadline := time.Now().Add(timeout)
	missing := 0
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		if snap := s.komodoUpdateSnapshot(ctx, operationID); snap != nil {
			final = snap
			missing = 0
		} else {
			final = map[string]any{}
			missing++
		}
		elapsed := timeout.Seconds() - time.Until(deadline).Seconds()
		if elapsed < 0 {
			elapsed = 0
		}
		snapshots = append(snapshots, map[string]any{
			"elapsed": math.Round(elapsed*10) / 10,
			"status":  final["status"],
			"success": final["success"],
			"end_ts":  final["end_ts"],
		})
		// An operation document that never appears after a few polls means the
		// read API cannot serve updates (for example GetUpdate/ListUpdates are
		// unsupported). Fail closed quickly instead of waiting the whole legacy
		// timeout for a document that will not come.
		if missing >= 3 {
			break
		}
		if len(final) > 0 && (pyTruthy(final["end_ts"]) || isFalseBool(final["success"])) {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := interval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return final, snapshots
		case <-timer.C:
		}
	}
	return final, snapshots
}

// waitKomodoUpdate is the destroy-side wrapper: only the final record matters.
func (s *Server) waitKomodoUpdate(ctx context.Context, operationID string, timeout time.Duration) map[string]any {
	final, _ := s.pollKomodoUpdate(ctx, operationID, timeout)
	return final
}

func isTrueBool(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func isFalseBool(v any) bool {
	b, ok := v.(bool)
	return ok && !b
}

func lastNSnapshots(list []any, n int) []any {
	if n <= 0 || len(list) <= n {
		return list
	}
	return list[len(list)-n:]
}
