package api

import (
	"net/http"
	"strings"

	"cloudiff.local/agents/komodo-agent/internal/authz"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handleProjectAuthzSync ports cloudif_project_authz_sync. The helper remains
// the single authority for Authentik/Mongo writes; this handler preserves the
// legacy 404/422 envelopes and the exit-3 pending semantics.
func (s *Server) handleProjectAuthzSync(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	project := state.NormalizeProject(strVal(payload["project"]))
	if project == "" || project == "unknown" {
		project = state.NormalizeProject(strVal(payload["slug"]))
	}
	integration, fail := s.integrationFor(ctx, project)
	if fail != nil {
		writeJSON(w, fail.Status, errorEnvelope(fail.Code, fail.Extra))
		return
	}
	if strings.TrimSpace(integration.Project) == "" {
		writeJSON(w, http.StatusNotFound, errorEnvelope("project_not_integrated", nil))
		return
	}
	access, _ := payload["access"].(map[string]any)
	owner := strVal(access["owner"])
	if owner == "" {
		owner = strVal(payload["owner_user"])
	}
	acl := []authz.ACLEntry{}
	if raw, ok := access["acl"]; ok {
		if list, ok := raw.([]any); ok {
			for _, item := range list {
				m, _ := item.(map[string]any)
				if m == nil {
					continue
				}
				acl = append(acl, authz.ACLEntry{Type: strVal(m["type"]), Subject: strVal(m["subject"])})
			}
		}
	}
	stackIDs := s.relatedStackIDs(ctx, project, integration)
	result, err := authz.New(s.host, s.authzHelper).Sync(ctx, authz.Request{
		Project: project, Owner: owner, ACL: acl,
		StackID:  normalizeResourceID(integration.StackID),
		StackIDs: stackIDs,
		RepoID:   normalizeResourceID(integration.RepoID),
		ServerID: normalizeResourceID(integration.ServerID),
	})
	if err != nil {
		if ae, ok := err.(*authz.Error); ok {
			writeJSON(w, http.StatusUnprocessableEntity, ae.Response())
			return
		}
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("komodo_authz_sync_failed", nil))
		return
	}
	if result.OK() {
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeJSON(w, http.StatusUnprocessableEntity, result)
}
