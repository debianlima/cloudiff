package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

var errConnect = errors.New("active alias connect failed")

// handlePublicationReleaseActivate ports cloudif_publication_release_activate:
// ensure the historical container is healthy, move the stable alias, stop the
// previous runtime and atomically activate release + publication_runtime.
func (s *Server) handlePublicationReleaseActivate(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, ok1 := pyIntStrict(payload["public_number"])
	pubNo, ok2 := pyIntStrict(payload["publication_number"])
	if !ok1 || !ok2 || num < 1 || pubNo < 1 {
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
	if out, ok := s.dockerInspectFormat(ctx, target, "{{.State.Running}}", 30*time.Second); !ok {
		writeJSON(w, http.StatusNotFound, errorEnvelope("production_release_runtime_missing", nil))
		return
	} else if strings.TrimSpace(out) != "true" {
		start := s.hostRun(ctx, "docker", []string{"start", target}, "", 90*time.Second)
		if !start.OK() {
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("production_release_start_failed", nil))
			return
		}
	}
	if s.waitHealth(ctx, target, 90)["ok"] != true {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("production_release_not_healthy", nil))
		return
	}
	activeAlias := "cloudif-p" + itoa(num) + "-active-web"
	previous, err := s.reconnectPublicationActive(ctx, num, target, activeAlias)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("production_activation_failed", nil))
		return
	}
	if previous != "" && previous != target {
		stopped := s.hostRun(ctx, "docker", []string{"stop", "--time", "20", previous}, "", 45*time.Second)
		if !stopped.OK() {
			_, _ = s.reconnectPublicationActive(ctx, num, previous, activeAlias)
			writeJSON(w, http.StatusUnprocessableEntity, errorEnvelope("previous_production_stop_failed", nil))
			return
		}
	}
	now := time.Now()
	dep := 0
	if rel.DeployNumber != nil {
		dep = *rel.DeployNumber
	}
	if err := s.store.ActivateStageProductionRelease(ctx, project, pubNo, now); err != nil {
		_ = s.restorePublicationActive(ctx, num, previous, target, activeAlias)
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("production_db_recovery_failed", nil))
		return
	}
	if dep > 0 {
		if err := s.store.ActivatePublicationRuntime(ctx, project, num, dep, now); err != nil {
			_ = s.restorePublicationActive(ctx, num, previous, target, activeAlias)
			writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("production_db_recovery_failed", nil))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "publication_number": pubNo,
		"stageCode": "P" + itoa(pubNo), "container": target, "previous": previous,
		"activeAlias": activeAlias, "reactivatedInPlace": true, "secretValuesIncluded": false,
	})
}

func (s *Server) reconnectPublicationActive(ctx context.Context, num int, target, activeAlias string) (string, error) {
	out := s.hostRun(ctx, "docker", []string{"ps", "-q", "--filter", "network=cloudif-publications"}, "", 30*time.Second)
	previous := ""
	for _, id := range nonEmptyLines(out.Stdout) {
		info := s.hostRun(ctx, "docker", []string{"inspect", "--format", "{{.Name}} {{json .NetworkSettings.Networks}}", id}, "", 20*time.Second)
		if !info.OK() {
			continue
		}
		parts := strings.SplitN(strings.TrimSpace(info.Stdout), " ", 2)
		if len(parts) < 2 {
			continue
		}
		if strings.Contains(parts[1], "\"cloudif-publications\"") && strings.Contains(parts[1], activeAlias) {
			previous = strings.TrimPrefix(parts[0], "/")
			break
		}
	}
	if previous == target {
		return previous, nil
	}
	if previous != "" {
		_ = s.hostRun(ctx, "docker", []string{"network", "disconnect", "cloudif-publications", previous}, "", 30*time.Second)
	}
	connect := s.hostRun(ctx, "docker", []string{"network", "connect", "--alias", activeAlias, "cloudif-publications", target}, "", 30*time.Second)
	if !connect.OK() && !strings.Contains(strings.ToLower(connect.Stderr), "already exists") {
		if previous != "" {
			_ = s.hostRun(ctx, "docker", []string{"network", "connect", "--alias", activeAlias, "cloudif-publications", previous}, "", 30*time.Second)
		}
		return previous, errConnect
	}
	if previous != "" {
		_ = s.hostRun(ctx, "docker", []string{"network", "connect", "cloudif-publications", previous}, "", 30*time.Second)
	}
	return previous, nil
}

func (s *Server) restorePublicationActive(ctx context.Context, num int, previous, target, activeAlias string) error {
	if previous == "" {
		return nil
	}
	_ = s.hostRun(ctx, "docker", []string{"network", "disconnect", "cloudif-publications", target}, "", 30*time.Second)
	_ = s.hostRun(ctx, "docker", []string{"network", "connect", "--alias", activeAlias, "cloudif-publications", previous}, "", 30*time.Second)
	return nil
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if v := strings.TrimSpace(line); v != "" {
			out = append(out, v)
		}
	}
	return out
}

var _ = json.Valid
