package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

type deploymentView struct {
	state.Deployment
	OperationIDs        []string `json:"operation_ids"`
	KomodoUpdates       []any    `json:"komodo_updates"`
	OperationStatus     string   `json:"operation_status"`
	OperationQueryError string   `json:"operation_query_error,omitempty"`
}

// handleDeployments serves the legacy audit list. Komodo update enrichment is
// not ported (it shells out to mongosh via docker exec); rows that reference
// operations are marked operation_status=unavailable instead of pretending
// there was no operation.
func (s *Server) handleDeployments(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", map[string]any{
			"mode": "none",
		}))
		return
	}
	project := ""
	if raw := r.URL.Query().Get("project"); raw != "" {
		project = state.NormalizeProject(raw)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	rows, err := s.store.ListDeployments(ctx, project, 100)
	if err != nil {
		s.metrics.Inc("cloudif_komodo_agent_state_operations_total", map[string]string{"op": "list_deployments", "result": "error"})
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", map[string]any{
			"mode":   s.store.Mode(),
			"class":  state.Classify(err),
			"detail": redactError(err),
		}))
		return
	}
	s.metrics.Inc("cloudif_komodo_agent_state_operations_total", map[string]string{"op": "list_deployments", "result": "ok"})

	items := make([]deploymentView, 0, len(rows))
	for _, row := range rows {
		ids := extractOperationIDs([]byte(row.ResponseJSON))
		view := deploymentView{
			Deployment:    row,
			OperationIDs:  ids,
			KomodoUpdates: []any{},
		}
		if len(ids) == 0 {
			view.OperationStatus = "sem_operação"
		} else {
			view.OperationStatus = "unavailable"
			view.OperationQueryError = "legacy_enrichment_requires_komodo_mongo_docker_exec_not_ported"
		}
		items = append(items, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}

// extractOperationIDs ports the legacy recursive walk over response_json.
func extractOperationIDs(raw []byte) []string {
	if len(raw) == 0 {
		return []string{}
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return []string{}
	}
	ids := []string{}
	seen := map[string]bool{}
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			var oid string
			if idMap, ok := t["_id"].(map[string]any); ok {
				oid = strVal(idMap["$oid"])
				if oid == "" {
					oid = strVal(idMap["oid"])
				}
			}
			if data, ok := t["data"].(map[string]any); ok {
				if idMap, ok := data["_id"].(map[string]any); ok {
					if v := strVal(idMap["$oid"]); v != "" {
						oid = v
					} else if v := strVal(idMap["oid"]); v != "" {
						oid = v
					}
				}
				if v, ok := data["id"].(string); ok && len(v) == 24 {
					oid = v
				}
			}
			if v, ok := t["id"].(string); ok && len(v) == 24 {
				oid = v
			}
			if oid != "" && !seen[oid] {
				seen[oid] = true
				ids = append(ids, oid)
			}
			for _, child := range t {
				walk(child)
			}
		case []any:
			for _, child := range t {
				walk(child)
			}
		}
	}
	walk(root)
	return ids
}
