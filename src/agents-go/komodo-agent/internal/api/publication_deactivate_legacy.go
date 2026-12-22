package api

import (
	"encoding/json"
	"net/http"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handlePublicationDeactivateLegacy ports cloudif_publication_deactivate_legacy:
// keep the container/volumes, stop it when running and clear the release and
// runtime activation flags atomically.
func (s *Server) handlePublicationDeactivateLegacy(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	pub, ok1 := pyIntStrict(payload["public_number"])
	pubNo, ok2 := pyIntStrict(payload["publication_number"])
	if !ok1 || !ok2 || pub < 1 || pub > 999999999 || pubNo < 1 || pubNo > 999999 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_release_request", nil))
		return
	}
	ctx := r.Context()
	rel, err := s.store.GetStageProductionRelease(ctx, project, pubNo)
	if err != nil || rel.PublicNumber != pub {
		writeJSON(w, http.StatusNotFound, errorEnvelope("legacy_production_release_not_found", nil))
		return
	}
	target := rel.Container
	expected := "cloudif-p" + itoa(pub) + "-p" + itoa(pubNo) + "-publication-web"
	if target != expected {
		writeJSON(w, http.StatusConflict, errorEnvelope("legacy_production_container_identity_invalid", nil))
		return
	}
	dep := 0
	if rel.DeployNumber != nil {
		dep = *rel.DeployNumber
	}
	now := time.Now()
	deactivate := func() error {
		if dep > 0 {
			return s.store.DeactivateProductionRelease(ctx, project, pub, pubNo, dep, now)
		}
		rel.IsActive = 0
		rel.UpdatedAt = now
		return s.store.UpsertStageProductionRelease(ctx, rel)
	}
	inspected := s.hostRun(ctx, "docker", []string{"inspect", target}, "", 30*time.Second)
	if !inspected.OK() {
		if err := deactivate(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", nil))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "project": project, "public_number": pub, "publication_number": pubNo,
			"container": target, "alreadyAbsent": true, "stopped": false,
			"resourcesPreserved": true, "containersRemoved": 0, "volumesRemoved": 0,
			"secretValuesIncluded": false,
		})
		return
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(inspected.Stdout), &items); err != nil || len(items) == 0 {
		writeJSON(w, http.StatusConflict, errorEnvelope("legacy_production_container_inspect_invalid", nil))
		return
	}
	item := items[0]
	cfg := mapField(item, "Config")
	labels := mapField(cfg, "Labels")
	stateMap := mapField(item, "State")
	aliases := []string{}
	if rawNet, ok := item["NetworkSettings"].(map[string]any); ok {
		if nets, ok := rawNet["Networks"].(map[string]any); ok {
			if pubNet, ok := nets["cloudif-publications"].(map[string]any); ok {
				if raw, ok := pubNet["Aliases"].([]any); ok {
					for _, a := range raw {
						aliases = append(aliases, strVal(a))
					}
				}
			}
		}
	}
	if strVal(labels["cloudif.project"]) != project || strVal(labels["cloudif.stage"]) != "publication" ||
		strVal(labels["cloudif.stage-number"]) != itoa(pubNo) {
		writeJSON(w, http.StatusConflict, errorEnvelope("legacy_production_container_labels_invalid", nil))
		return
	}
	active := "cloudif-p" + itoa(pub) + "-active-web"
	for _, a := range aliases {
		if a == active {
			writeJSON(w, http.StatusConflict, errorEnvelope("legacy_production_still_routed", nil))
			return
		}
	}
	running := pyTruthy(stateMap["Running"])
	stopped := false
	if running {
		res := s.hostRun(ctx, "docker", []string{"stop", "--time", "20", target}, "", 45*time.Second)
		if !res.OK() {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("legacy_production_stop_failed", nil))
			return
		}
		stopped = true
		verify := s.hostRun(ctx, "docker", []string{"inspect", target, "--format", "{{.State.Running}}"}, "", 20*time.Second)
		if !verify.OK() || stringsTrim(verify.Stdout) != "false" {
			writeJSON(w, http.StatusBadGateway, errorEnvelope("legacy_production_stop_unverified", nil))
			return
		}
	}
	if err := deactivate(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", nil))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": pub, "publication_number": pubNo,
		"container": target, "stopped": stopped, "alreadyInactive": !running,
		"resourcesPreserved": true, "containersRemoved": 0, "volumesRemoved": 0,
		"secretValuesIncluded": false,
	})
}

func stringsTrim(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\n' || s[0] == '\r' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}
