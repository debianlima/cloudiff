package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestKomodoUpdateSnapshotGetUpdateAndListFallback(t *testing.T) {
	env, _ := newHostEnv(t)
	ctx := context.Background()

	// GetUpdate answers with the update document.
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "GetUpdate" {
			return http.StatusOK, `{"id":"op1","operation":"DeployStack","status":"complete","success":true,"start_ts":"a","end_ts":"b","logs":[]}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	snap := env.api.komodoUpdateSnapshot(ctx, "op1")
	if snap == nil || snap["id"] != "op1" || snap["status"] != "complete" || snap["success"] != true {
		t.Fatalf("GetUpdate snapshot = %#v", snap)
	}

	// GetUpdate unavailable -> ListUpdates fallback matches by _id.
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		switch op {
		case "GetUpdate":
			return http.StatusBadRequest, `{"error":"unknown type GetUpdate"}`
		case "ListUpdates":
			return http.StatusOK, `[{"_id":{"$oid":"op2"},"operation":"DestroyStack","status":"running","success":null,"end_ts":null,"logs":[{"stage":"x"}]}]`
		default:
			return http.StatusOK, defaultKomodoResponse(op)
		}
	}
	snap = env.api.komodoUpdateSnapshot(ctx, "op2")
	if snap == nil || snap["id"] != "op2" || snap["status"] != "running" || snap["logs"] == nil {
		t.Fatalf("ListUpdates snapshot = %#v", snap)
	}

	// Neither API returns the operation -> nil (caller fails closed).
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "GetUpdate" || op == "ListUpdates" {
			return http.StatusOK, `{"ok":true}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	if snap := env.api.komodoUpdateSnapshot(ctx, "missing"); snap != nil {
		t.Fatalf("missing snapshot = %#v", snap)
	}
}

func TestPollKomodoUpdateTerminalAndTimeout(t *testing.T) {
	env, _ := newHostEnv(t)
	env.api.operationPollInterval = time.Millisecond
	ctx := context.Background()

	// Terminal update: one poll, legacy snapshot keys present.
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "GetUpdate" {
			return http.StatusOK, `{"id":"op1","status":"complete","success":true,"end_ts":"2026-12-19T00:00:00Z","logs":[{"stage":"Compose Pull","stderr":"429 Too Many Requests"}]}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	final, snaps := env.api.pollKomodoUpdate(ctx, "op1", 2*time.Second)
	if final["success"] != true || len(snaps) != 1 {
		t.Fatalf("final=%#v snaps=%#v", final, snaps)
	}
	snap, _ := snaps[0].(map[string]any)
	if snap["status"] != "complete" || snap["end_ts"] == nil {
		t.Fatalf("snap = %#v", snap)
	}
	if logs, ok := final["logs"].([]any); !ok || len(logs) != 1 {
		t.Fatalf("logs = %#v", final["logs"])
	}

	// Non-terminal update: bounded by the short timeout, never hangs.
	env.komodo.override = func(op string, params map[string]any) (int, string) {
		if op == "GetUpdate" {
			return http.StatusOK, `{"id":"op2","status":"running","success":null,"end_ts":null}`
		}
		return http.StatusOK, defaultKomodoResponse(op)
	}
	final, snaps = env.api.pollKomodoUpdate(ctx, "op2", 15*time.Millisecond)
	if final["status"] != "running" || len(snaps) == 0 {
		t.Fatalf("timeout final=%#v snaps=%#v", final, snaps)
	}

	// Operation id empty -> no calls, empty maps/arrays.
	before := env.komodo.callCount()
	final, snaps = env.api.pollKomodoUpdate(ctx, "", time.Second)
	if len(final) != 0 || len(snaps) != 0 || env.komodo.callCount() != before {
		t.Fatalf("empty op final=%#v snaps=%#v calls=%d", final, snaps, env.komodo.callCount()-before)
	}
}

func TestNormalizeUpdateDocKeepsLast50Logs(t *testing.T) {
	logs := make([]any, 60)
	for i := range logs {
		logs[i] = map[string]any{"n": i}
	}
	raw, _ := json.Marshal(map[string]any{"status": "x", "logs": logs})
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	out := normalizeUpdateDoc("id", doc)
	kept, _ := out["logs"].([]any)
	if len(kept) != 50 {
		t.Fatalf("logs len = %d, want 50", len(kept))
	}
	first, _ := kept[0].(map[string]any)
	if first["n"].(float64) != 10 {
		t.Fatalf("first kept log = %#v (want n=10)", first)
	}
}
