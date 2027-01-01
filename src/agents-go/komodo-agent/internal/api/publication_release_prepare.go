package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handlePublicationReleasePrepare ports cloudif_publication_release_prepare.
// It starts an existing historical release if needed, verifies health, strips
// the stable alias only when present, and clears is_active for the publication.
func (s *Server) handlePublicationReleasePrepare(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	pub, ok1 := pyIntStrict(payload["public_number"])
	pubNo, ok2 := pyIntStrict(payload["publication_number"])
	if !ok1 || !ok2 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_release_request", nil))
		return
	}
	ctx := r.Context()
	rel, err := s.store.GetStageProductionRelease(ctx, project, pubNo)
	if err != nil || rel.Status != "ready" {
		writeJSON(w, http.StatusNotFound, errorEnvelope("production_release_not_found", nil))
		return
	}
	target := rel.Container
	running := false
	if out, ok := s.dockerInspectFormat(ctx, target, "{{.State.Running}}", 30*time.Second); ok {
		running = strings.TrimSpace(out) == "true"
	} else {
		writeJSON(w, http.StatusNotFound, errorEnvelope("production_release_runtime_missing", nil))
		return
	}
	started := false
	fail := func(code string) {
		if started {
			_ = s.hostRun(ctx, "docker", []string{"stop", "--time", "10", target}, "", 45*time.Second)
		}
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope(code, nil))
	}
	if !running {
		res := s.hostRun(ctx, "docker", []string{"start", target}, "", 90*time.Second)
		if !res.OK() {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("production_release_prepare_failed", nil))
			return
		}
		started = true
	}
	if health := s.waitHealth(ctx, target, 90); health["ok"] != true {
		retry := s.hostRun(ctx, "docker", []string{"restart", "--time", "10", target}, "", 120*time.Second)
		if !retry.OK() || s.waitHealth(ctx, target, 90)["ok"] != true {
			fail("production_release_not_healthy")
			return
		}
	}
	refreshed, ok := s.dockerInspectFormat(ctx, target, "{{json .NetworkSettings.Networks}}", 30*time.Second)
	if !ok {
		fail("production_release_prepare_failed")
		return
	}
	aliases := []string{}
	var nets map[string]map[string]any
	if err := json.Unmarshal([]byte(refreshed), &nets); err == nil {
		if net, ok := nets["cloudif-publications"]; ok {
			if raw, ok := net["Aliases"].([]any); ok {
				for _, a := range raw {
					aliases = append(aliases, strVal(a))
				}
			}
		}
	}
	active := "cloudif-p" + itoa(pub) + "-active-web"
	for _, a := range aliases {
		if a == active {
			_ = s.hostRun(ctx, "docker", []string{"network", "disconnect", "cloudif-publications", target}, "", 30*time.Second)
			connect := s.hostRun(ctx, "docker", []string{"network", "connect", "--alias", target, "cloudif-publications", target}, "", 30*time.Second)
			if !connect.OK() {
				fail("production_release_prepare_failed")
				return
			}
			break
		}
	}
	rel.IsActive = 0
	rel.UpdatedAt = time.Now()
	if err := s.store.UpsertStageProductionRelease(ctx, rel); err != nil {
		fail("production_release_prepare_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "publication_number": pubNo,
		"stageCode": "P" + itoa(pubNo), "container": target, "online": true, "healthy": true,
		"historicalRuntimePrepared": true, "stableAliasApplied": false,
		"containersRecreated": false, "secretValuesIncluded": false,
	})
}
