// Command dockerstub is a test/benchmark stand-in for the `docker` CLI used
// by taiga-reconciler. It accepts the same argv as
//
//	docker exec -i <container> /opt/venv/bin/python /taiga-back/manage.py shell -c <script>
//
// reads the JSON payload from stdin and prints a deterministic JSON document
// for the operation, without touching Docker or Taiga. It exists only to
// exercise the HTTP contract and to compare Go against the Python baseline on
// a host without a taiga-back container.
//
// DOCKER_STUB_MODE:
//
//	ok        (default) operation response on stdout, exit 0
//	exit3     no stdout, message on stderr, exit 3
//	empty     nothing on stdout, exit 0
//	garbage   "not json" on stdout, exit 0
//	badjson   "{not valid json" on stdout, exit 0
//	multi     log line + bogus line + final JSON result
//	sleep     sleep DOCKER_STUB_SLEEP_MS before the ok response
//
// DOCKER_STUB_RECORD=<path> appends one JSON line per call with argv and
// stdin so tests can assert exactly what was sent to docker.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	argv := os.Args[1:]
	stdin, _ := io.ReadAll(os.Stdin)

	if path := os.Getenv("DOCKER_STUB_RECORD"); path != "" {
		recordCall(path, argv, stdin)
	}

	mode := os.Getenv("DOCKER_STUB_MODE")
	if mode == "" {
		mode = "ok"
	}
	switch mode {
	case "sleep":
		ms, _ := strconv.Atoi(os.Getenv("DOCKER_STUB_SLEEP_MS"))
		if ms <= 0 {
			ms = 500
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
	case "exit3":
		fmt.Fprintln(os.Stderr, "stub: simulated docker failure")
		os.Exit(3)
	case "empty":
		return
	case "garbage":
		fmt.Println("not json")
		return
	case "badjson":
		fmt.Println("{not valid json")
		return
	case "multi":
		fmt.Println("INFO: stub boot")
		fmt.Println("some non json line")
		fmt.Println(`{"ok": false, "error": "stale"}`)
		writeResponse(stdin)
		return
	}
	writeResponse(stdin)
}

func recordCall(path string, argv []string, stdin []byte) {
	entry := map[string]any{
		"argv":  argv,
		"stdin": string(stdin),
	}
	b, _ := json.Marshal(entry)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

func writeResponse(stdin []byte) {
	var payload map[string]any
	if err := json.Unmarshal(stdin, &payload); err != nil {
		fmt.Println(`{"ok": false, "error": "stub_invalid_stdin"}`)
		return
	}
	slug, _ := payload["slug"].(string)

	// Test hook: lets the HTTP contract exercise the project_not_found paths
	// of all four operations without Docker.
	if slug == "missing" {
		emit(map[string]any{"ok": false, "error": "project_not_found", "secrets_exposed": false})
		return
	}

	switch {
	case hasKey(payload, "desired_members"):
		writeReconcile(slug, payload)
	case hasKey(payload, "username"):
		writeGrant(slug, payload)
	case hasKey(payload, "subject") || hasKey(payload, "include_members"):
		writeSummary(slug, payload)
	default:
		writeDelete(slug)
	}
}

func hasKey(m map[string]any, k string) bool {
	_, ok := m[k]
	return ok
}

func writeReconcile(slug string, payload map[string]any) {
	usernames := []string{}
	pending := []string{}
	owner, _ := payload["owner"].(string)
	owner = strings.ToLower(strings.TrimSpace(owner))
	if members, ok := payload["desired_members"].([]any); ok {
		for _, raw := range members {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			u, _ := m["username"].(string)
			if u == "" {
				continue
			}
			usernames = append(usernames, u)
			email, _ := m["email"].(string)
			if email == "" || strings.HasSuffix(email, "@pending.cloudif.invalid") {
				pending = append(pending, u)
			}
		}
	}
	sort.Strings(usernames)
	sort.Strings(pending)
	added := usernames
	if owner != "" {
		// Mirror the Django script: owner is merged into by_name and ends up
		// in resolved/added.
		found := false
		for _, u := range added {
			if u == owner {
				found = true
				break
			}
		}
		if !found {
			added = append(append([]string{}, added...), owner)
			sort.Strings(added)
		}
	}
	resp := map[string]any{
		"ok":               true,
		"status":           "ready",
		"slug":             slug,
		"project_id":       7,
		"project_created":  false,
		"created_users":    []string{},
		"unresolved":       []string{},
		"pending_identity": pending,
		"added":            added,
		"removed":          []string{},
		"kept":             []string{},
		"desired_count":    countMembers(payload),
		"secrets_exposed":  false,
	}
	emit(resp)
}

func countMembers(payload map[string]any) int {
	if members, ok := payload["desired_members"].([]any); ok {
		return len(members)
	}
	return 0
}

func writeGrant(slug string, payload map[string]any) {
	username, _ := payload["username"].(string)
	email, _ := payload["email"].(string)
	emit(map[string]any{
		"ok":                 true,
		"slug":               slug,
		"taiga_username":     username,
		"created_user":       true,
		"created_membership": true,
		"is_admin":           true,
		"identity_pending":   email == "" || strings.HasSuffix(email, "@pending.cloudif.invalid"),
		"secrets_exposed":    false,
	})
}

func writeSummary(slug string, payload map[string]any) {
	subject, _ := payload["subject"].(string)
	includeMembers, _ := payload["include_members"].(bool)
	summary := map[string]any{
		"ok": true,
		"project": map[string]any{
			"id":   7,
			"slug": slug,
			"name": "Projeto São <" + slug + "> & \"x\"",
		},
		"counts": map[string]any{
			"tasks":              3,
			"tasks_closed":       1,
			"userstories":        2,
			"userstories_closed": 1,
			"milestones":         1,
			"milestones_closed":  0,
			"members":            2,
		},
		"subject": nil,
		"members": []any{},
		"timeline": []any{
			map[string]any{"ts": "2026-01-02T03:04:05Z", "actor": "alice", "type": "tasks", "key": "task:1"},
		},
		"secrets_exposed": false,
	}
	if subject != "" {
		summary["subject"] = map[string]any{
			"username":         subject,
			"last_login":       "2026-01-01T00:00:00Z",
			"tasks_assigned":   2,
			"tasks_closed":     1,
			"stories_assigned": 1,
			"stories_closed":   0,
			"history_events":   3,
			"last_activity":    "2026-01-02T03:04:05Z",
		}
	}
	if includeMembers {
		summary["members"] = []any{
			map[string]any{
				"username":         "alice",
				"last_login":       "2026-01-01T00:00:00Z",
				"tasks_assigned":   2,
				"tasks_closed":     1,
				"stories_assigned": 1,
				"stories_closed":   0,
				"history_events":   3,
				"last_activity":    "2026-01-02T03:04:05Z",
				"full_name":        "Alice",
				"role":             "Membro CloudIFF",
				"is_admin":         false,
			},
		}
	}
	emit(summary)
}

func writeDelete(slug string) {
	emit(map[string]any{
		"ok":                   true,
		"status":               "deleted",
		"slug":                 slug,
		"project_id":           7,
		"project_deleted":      true,
		"memberships_removed":  2,
		"global_users_deleted": 0,
		"secrets_exposed":      false,
	})
}

func emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Println(`{"ok": false, "error": "stub_marshal_error"}`)
		return
	}
	fmt.Println(string(b))
}
