package api

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

type membershipTarget struct {
	StackID      string
	DeployNumber int
	Container    string
	Stage        string
	Target       map[string]any
}

// handleProjectMembershipReconcile ports the effective
// cloudif_project_membership_reconcile (6622; the 5932 definition is shadowed).
// It syncs the Authentik/Komodo ACL through AuthzSyncer and reconciles one
// member terminal per desired user on the preview stack and every ready
// publication runtime, persisting rows in project_member_terminals
// (sql/0004: project, username, stack_id, terminal, target_json).
func (s *Server) handleProjectMembershipReconcile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	rawProject := payload["project"]
	if !pyTruthy(rawProject) {
		rawProject = payload["slug"]
	}
	project := state.NormalizeProject(strVal(rawProject))
	access := mapField(payload, "access")
	if access == nil {
		access = map[string]any{}
	}
	ownerRaw := access["owner"]
	if !pyTruthy(ownerRaw) {
		ownerRaw = payload["owner_user"]
	}
	owner := strings.ToLower(strings.TrimSpace(strVal(ownerRaw)))
	acl := []any{}
	if raw, ok := access["acl"].([]any); ok {
		acl = raw
	}
	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	if strings.TrimSpace(integration.Project) == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok": false, "error": "project_not_integrated", "project": project,
		})
		return
	}
	if s.store == nil {
		s.stateUnavailable(w, state.ErrUnsupported, "")
		return
	}
	// Validate the state backend can serve this table before any Komodo write.
	knownRows, err := s.store.ListProjectMemberTerminals(ctx, project)
	if err != nil {
		s.stateUnavailable(w, err, "")
		return
	}
	stackIDs := s.relatedStackIDs(ctx, project, integration)
	authz := s.syncProjectAuthzViaSyncer(ctx, project, owner, acl,
		normalizeResourceID(integration.StackID), normalizeResourceID(integration.RepoID),
		stackIDs, normalizeResourceID(integration.ServerID))
	if !pyTruthy(authz["ok"]) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "authz_sync_failed", "authz": authz,
		})
		return
	}

	desired := map[string]bool{}
	if owner != "" {
		desired[owner] = true
	}
	for _, raw := range acl {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if strings.ToLower(strings.TrimSpace(strVal(item["type"]))) == "user" {
			username := strings.ToLower(strings.TrimSpace(strVal(item["subject"])))
			if username != "" {
				desired[username] = true
			}
		}
	}
	desiredUsers := make([]string, 0, len(desired))
	for username := range desired {
		desiredUsers = append(desiredUsers, username)
	}
	sort.Strings(desiredUsers)

	targets := []membershipTarget{}
	preview, found, perr := s.previewStateRow(ctx, project)
	if perr != nil {
		s.stateUnavailable(w, perr, "")
		return
	}
	previewStackID := ""
	if found {
		previewStackID = normalizeResourceID(preview.StackID)
		if previewStackID != "" {
			if target := s.stackTargetFor(ctx, previewStackID); target != nil {
				targets = append(targets, membershipTarget{
					StackID: previewStackID, DeployNumber: 0, Container: preview.Container,
					Stage: "preview", Target: target,
				})
			}
		}
	}
	runtimes, err := s.store.ListPublicationRuntimes(ctx, project)
	if err != nil {
		s.stateUnavailable(w, err, "")
		return
	}
	sort.SliceStable(runtimes, func(i, j int) bool {
		if runtimes[i].DeployNumber != runtimes[j].DeployNumber {
			return runtimes[i].DeployNumber < runtimes[j].DeployNumber
		}
		return runtimes[i].PublicNumber < runtimes[j].PublicNumber
	})
	for _, runtime := range runtimes {
		if runtime.Status != "ready" {
			continue
		}
		sid := normalizeResourceID(runtime.StackID)
		container := strings.TrimSpace(runtime.Container)
		if sid == "" || container == "" {
			continue
		}
		running := s.hostRun(ctx, "docker", []string{"inspect", container, "--format", "{{.State.Running}}"}, "", 15*time.Second)
		if strings.TrimSpace(running.Stdout) != "true" {
			continue
		}
		if target := s.stackTargetFor(ctx, sid); target != nil {
			targets = append(targets, membershipTarget{
				StackID: sid, DeployNumber: runtime.DeployNumber, Container: container,
				Stage: "runtime", Target: target,
			})
		}
	}

	known := map[string]state.ProjectMemberTerminal{}
	for _, row := range knownRows {
		key := membershipRowKey(strVal(row.Username), normalizeResourceID(row.StackID))
		known[key] = row
	}
	currentStacks := map[string]bool{}
	for _, tr := range targets {
		currentStacks[tr.StackID] = true
	}

	created := []any{}
	existing := []any{}
	removed := []any{}
	errorsList := []any{}
	for _, tr := range targets {
		listed := s.komodoCall(ctx, komodo.Read, "ListTerminals", map[string]any{"target": tr.Target})
		items := decodeList(listed.Data)
		for _, username := range desiredUsers {
			terminal := clipRunes("cloudif-"+project+"-"+legacySafeSlug(username), 120)
			foundTerminal := false
			for _, raw := range items {
				item, _ := raw.(map[string]any)
				if item != nil && strVal(item["name"]) == terminal {
					foundTerminal = true
					break
				}
			}
			descriptor := map[string]any{
				"username": username, "stack_id": tr.StackID, "deploy_number": tr.DeployNumber,
				"runtime_stage": tr.Stage, "terminal": terminal,
			}
			if foundTerminal {
				existing = append(existing, descriptor)
			} else {
				result := s.komodoCall(ctx, komodo.Write, "CreateTerminal", map[string]any{
					"target": tr.Target, "name": terminal, "command": "sh", "mode": "exec",
				})
				if result.OK {
					created = append(created, descriptor)
				} else {
					failed := cloneMap(descriptor)
					failed["stage"] = "create_terminal"
					failed["result"] = result
					errorsList = append(errorsList, failed)
					continue
				}
			}
			if err := s.store.UpsertProjectMemberTerminal(ctx, state.ProjectMemberTerminal{
				Project: project, Username: username, StackID: tr.StackID,
				Terminal: terminal, TargetJSON: marshalAudit(tr.Target), UpdatedAt: time.Now().UTC(),
			}); err != nil {
				s.stateUnavailable(w, err, "")
				return
			}
		}
	}

	knownKeys := make([]string, 0, len(known))
	for key := range known {
		knownKeys = append(knownKeys, key)
	}
	sort.Strings(knownKeys)
	for _, key := range knownKeys {
		row := known[key]
		username := strVal(row.Username)
		sid := normalizeResourceID(row.StackID)
		if desired[username] && currentStacks[sid] {
			continue
		}
		oldTarget := map[string]any{}
		if strings.TrimSpace(row.TargetJSON) != "" {
			if err := json.Unmarshal([]byte(row.TargetJSON), &oldTarget); err != nil || oldTarget == nil {
				oldTarget = map[string]any{}
			}
		}
		result := s.komodoCall(ctx, komodo.Write, "DeleteTerminal", map[string]any{
			"target": oldTarget, "terminal": row.Terminal,
		})
		descriptor := map[string]any{"username": username, "stack_id": sid, "terminal": row.Terminal}
		low := strings.ToLower(marshalAudit(result))
		absent := result.OK
		if !absent {
			for _, token := range []string{"not found", "did not find", "no such", "does not exist", "notfound"} {
				if strings.Contains(low, token) {
					absent = true
					break
				}
			}
		}
		if absent {
			if err := s.store.DeleteProjectMemberTerminalRow(ctx, project, username, sid); err != nil {
				s.stateUnavailable(w, err, "")
				return
			}
			removed = append(removed, descriptor)
			continue
		}
		failed := cloneMap(descriptor)
		failed["stage"] = "delete_terminal"
		failed["result"] = result
		errorsList = append(errorsList, failed)
	}

	active := s.projectActivePublicationStack(ctx, project, normalizeResourceID(integration.StackID))
	status := http.StatusOK
	if len(errorsList) > 0 {
		status = http.StatusMultiStatus
	}
	writeJSON(w, status, map[string]any{
		"ok": len(errorsList) == 0, "project": project, "owner": owner, "desired_users": desiredUsers,
		"authz": authz, "active_publication": active, "runtime_targets": len(targets),
		"terminals": map[string]any{
			"created": created, "existing": existing, "removed": removed, "errors": errorsList,
		},
		"waiting_for_identity":    pyTruthy(authz["pending"]),
		"waiting_for_publication": len(targets) == 0,
		"previewIncluded":         previewStackID != "",
	})
}

func membershipRowKey(username, stackID string) string {
	return username + "\x00" + stackID
}
