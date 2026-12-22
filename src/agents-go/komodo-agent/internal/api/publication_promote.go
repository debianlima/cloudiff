package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

// handlePublicationPromote ports cloudif_publication_promote: verify target
// health, move all stable aliases, roll back on failure and update active
// deploy/publication runtime flags.
func (s *Server) handlePublicationPromote(w http.ResponseWriter, r *http.Request) {
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, ok1 := pyIntStrict(payload["public_number"])
	dep, ok2 := pyIntStrict(payload["deploy_number"])
	if !ok1 || !ok2 {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_numbers", nil))
		return
	}
	ctx := r.Context()
	target := "cloudif-p" + itoa(num) + "-d" + itoa(dep) + "-web"
	chk := s.hostRun(ctx, "docker", []string{"inspect", target, "--format", "{{.State.Status}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}"}, "", 30*time.Second)
	if !chk.OK() || strings.TrimSpace(chk.Stdout) != "running|healthy" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "target_not_healthy", "target": target})
		return
	}
	ps := s.hostRun(ctx, "docker", []string{"ps", "-a", "--format", "{{.Names}}"}, "", 30*time.Second)
	pattern := regexp.MustCompile(`^cloudif-p` + itoa(num) + `-d\d+-web$`)
	var candidates []string
	for _, line := range strings.Split(ps.Stdout, "\n") {
		if n := strings.TrimSpace(line); pattern.MatchString(n) {
			candidates = append(candidates, n)
		}
	}
	window := "cloudif-p" + itoa(num) + "-active-web"
	previous := ""
	for _, n := range candidates {
		if contains(s.aliasesFor(ctx, n), window) {
			previous = n
			break
		}
	}
	reconnect := func(name string, active bool) error {
		_ = s.hostRun(ctx, "docker", []string{"network", "disconnect", "cloudif-publications", name}, "", 30*time.Second)
		args := []string{"network", "connect", "--alias", name}
		if active {
			args = append(args, "--alias", window)
		}
		args = append(args, "cloudif-publications", name)
		if res := s.hostRun(ctx, "docker", args, "", 30*time.Second); !res.OK() {
			return errConnect
		}
		return nil
	}
	failed := false
	for _, n := range candidates {
		if n != target {
			if reconnect(n, false) != nil {
				failed = true
				break
			}
		}
	}
	if !failed {
		if reconnect(target, true) != nil {
			failed = true
		}
	}
	if !failed {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) && !contains(s.aliasesFor(ctx, target), window) {
			time.Sleep(time.Second)
		}
		if !contains(s.aliasesFor(ctx, target), window) {
			failed = true
		}
	}
	if failed {
		if previous != "" {
			_ = reconnect(previous, true)
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "promotion_failed", "previous": previous})
		return
	}
	if project != "" {
		if i, f := s.integrationFor(ctx, project); f == nil {
			i.PublicNumber = num
			i.ActiveDeploy = dep
			i.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			if wtr, ok := s.store.(interface {
				UpsertIntegrationBinding(ctx2 context.Context, i state.Integration) error
			}); ok {
				_ = wtr.UpsertIntegrationBinding(ctx, i)
			}
		}
		_ = s.store.ActivatePublicationRuntime(ctx, project, num, dep, time.Now())
	}
	aliases := s.aliasesFor(ctx, target)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "deploy_number": dep,
		"target": target, "previous": previous, "active_alias": window, "aliases": aliases,
	})
}

func (s *Server) aliasesFor(ctx context.Context, name string) []string {
	out := s.hostRun(ctx, "docker", []string{"inspect", name, "--format", "{{json (index .NetworkSettings.Networks \"cloudif-publications\").Aliases}}"}, "", 20*time.Second)
	if !out.OK() {
		return nil
	}
	raw := strings.TrimSpace(out.Stdout)
	if raw == "" || raw == "null" {
		return nil
	}
	var aliases []string
	if err := json.Unmarshal([]byte(raw), &aliases); err != nil {
		return nil
	}
	return aliases
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
