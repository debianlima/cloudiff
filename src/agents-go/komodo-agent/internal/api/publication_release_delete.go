package api

import (
	"encoding/json"
	"net/http"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handlePublicationReleaseDelete ports cloudif_publication_release_delete:
// non-active ready release, strict container identity/labels, Docker removal
// and ledger status=deleted. It never removes the image or volumes.
func (s *Server) handlePublicationReleaseDelete(w http.ResponseWriter, r *http.Request) {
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
	if rel.IsActive == 1 {
		writeJSON(w, http.StatusConflict, errorEnvelope("active_production_cannot_be_deleted", nil))
		return
	}
	target := rel.Container
	expected := "cloudif-p" + itoa(pub) + "-p" + itoa(pubNo) + "-publication-web"
	if target != expected {
		writeJSON(w, http.StatusConflict, errorEnvelope("production_container_identity_invalid", nil))
		return
	}
	inspected := s.hostRun(ctx, "docker", []string{"inspect", target}, "", 30*time.Second)
	imageID := rel.ImageID
	imagePreserved := false
	if imageID != "" {
		img := s.hostRun(ctx, "docker", []string{"image", "inspect", imageID}, "", 30*time.Second)
		imagePreserved = img.OK()
	}
	removed := 0
	if inspected.OK() {
		var items []map[string]any
		if err := json.Unmarshal([]byte(inspected.Stdout), &items); err != nil || len(items) == 0 {
			writeJSON(w, http.StatusConflict, errorEnvelope("production_container_inspect_invalid", nil))
			return
		}
		item := items[0]
		cfg := mapField(item, "Config")
		labels := mapField(cfg, "Labels")
		net := mapField(mapField(item, "NetworkSettings"), "Networks")
		// NetworkSettings.Networks is map[string]map; mapField flattens one level.
		aliases := []any{}
		if rawNet, ok := item["NetworkSettings"].(map[string]any); ok {
			if nets, ok := rawNet["Networks"].(map[string]any); ok {
				if pubNet, ok := nets["cloudif-publications"].(map[string]any); ok {
					if a, ok := pubNet["Aliases"].([]any); ok {
						aliases = a
					}
				}
			}
		}
		_ = net
		if strVal(labels["cloudif.project"]) != project || strVal(labels["cloudif.stage"]) != "publication" ||
			strVal(labels["cloudif.stage-number"]) != itoa(pubNo) {
			writeJSON(w, http.StatusConflict, errorEnvelope("production_container_labels_invalid", nil))
			return
		}
		activeAlias := "cloudif-p" + itoa(pub) + "-active-web"
		for _, raw := range aliases {
			if strVal(raw) == activeAlias {
				writeJSON(w, http.StatusConflict, errorEnvelope("active_alias_present", nil))
				return
			}
		}
		rm := s.hostRun(ctx, "docker", []string{"rm", "-f", target}, "", 60*time.Second)
		if !rm.OK() {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("production_container_remove_failed", nil))
			return
		}
		removed = 1
	}
	now := time.Now()
	rel.Status = "deleted"
	rel.IsActive = 0
	rel.UpdatedAt = now
	if err := s.store.UpsertStageProductionRelease(ctx, rel); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("state_unavailable", nil))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": pub, "publication_number": pubNo,
		"stageCode": "P" + itoa(pubNo), "container": target, "containersRemoved": removed,
		"volumesRemoved": 0, "imageId": imageID, "imagePreserved": imagePreserved,
		"canRehydrate": false, "secretValuesIncluded": false,
	})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return sign + string(b[i:])
}
