package api

import (
	"encoding/json"
	"net/http"

	"cloudiff.local/agents/komodo-agent/internal/komodo"
)

// handleStatus mirrors GET /status: three Komodo reads and a per-resource
// envelope. It returns 502 when stacks or servers are not OK, like the legacy
// implementation.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if s.komodo == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":     false,
			"method": "none",
			"error":  "komodo_not_configured",
		})
		return
	}
	ctx := r.Context()
	stacks := s.komodo.Call(ctx, komodo.Read, "ListStacks", map[string]any{})
	servers := s.komodo.Call(ctx, komodo.Read, "ListServers", map[string]any{})
	repos := s.komodo.Call(ctx, komodo.Read, "ListRepos", map[string]any{})

	body := map[string]any{
		"ok":      stacks.OK && servers.OK,
		"method":  s.komodo.AuthMethod(),
		"stacks":  componentView(stacks),
		"servers": componentView(servers),
		"repos":   componentView(repos),
	}
	code := http.StatusOK
	if !(stacks.OK && servers.OK) {
		code = http.StatusBadGateway
	}
	writeJSON(w, code, body)
}

func componentView(res komodo.Result) map[string]any {
	data := res.Data
	if len(data) == 0 {
		data = json.RawMessage(`null`)
	}
	var count any
	var value any
	if err := json.Unmarshal(data, &value); err == nil {
		if list, ok := value.([]any); ok {
			count = len(list)
		}
	}
	out := map[string]any{
		"ok":     res.OK,
		"status": res.Status,
		"count":  count,
		"data":   data,
	}
	if !res.OK && res.Error != "" {
		out["error"] = res.Error
	}
	return out
}

// handleAuthTest is the explicit credential probe.
func (s *Server) handleAuthTest(w http.ResponseWriter, r *http.Request) {
	if s.komodo == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "method": "none", "message": "komodo client not configured",
		})
		return
	}
	res := s.komodo.CheckAuth(r.Context())
	s.storeAuthSnapshot(res)
	code := http.StatusOK
	if !res.OK {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, res)
}
