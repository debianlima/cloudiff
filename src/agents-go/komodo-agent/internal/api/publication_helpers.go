package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

// Shared helpers for the v144 publication deploy/release handlers. Docker
// writes go through internal/dockerops (allowlisted argv, bounded timeouts),
// read-only git / docker probes go through hostcmd with fixed argv, and state
// goes through the Store (sql/0003 + 0004).

var (
	reTerminalSanitize = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
	reHex64            = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// runtimeStateReady fails closed (503 state_unavailable) when the configured
// backend cannot serve the project runtime tables (JSONL audit sink or none).
func (s *Server) runtimeStateReady(w http.ResponseWriter) bool {
	if s.store == nil {
		s.stateUnavailable(w, nil, "state store is not configured")
		return false
	}
	if s.store.Mode() == "jsonl" {
		s.stateUnavailable(w, nil, "state backend cannot serve project runtime state")
		return false
	}
	return true
}

// publicationDockerPolicy compiles the allowlist for publication DockerOps:
// cloudif-* containers/images/networks and build contexts under the stack,
// publication and base-state roots.
func (s *Server) publicationDockerPolicy() (dockerops.Policy, error) {
	return dockerops.CompilePolicy(dockerops.PolicySpec{
		ContainerNames: []string{`cloudif-[A-Za-z0-9][A-Za-z0-9_.-]*`},
		ImageRepos:     []string{`cloudif/[a-z0-9][a-z0-9._-]*`, `cloudif-[a-z0-9][a-z0-9._-]*`},
		Networks:       []string{`cloudif[-_][A-Za-z0-9_.-]+`},
		BuildRoots:     []string{s.stackRoot, s.publicationRoot, s.baseStateDir},
		HostPathRoots:  []string{s.stackRoot, s.stageRuntimeRoot, s.publicationSecretsRoot},
	})
}

// publicationDockerOps returns the injected DockerOps (tests) or builds a
// HostOps over the live hostcmd runner with the publication allowlist.
func (s *Server) publicationDockerOps() (dockerops.DockerOps, error) {
	if s.dockerOps != nil {
		return s.dockerOps, nil
	}
	policy, err := s.publicationDockerPolicy()
	if err != nil {
		return nil, err
	}
	return dockerops.NewHost(dockerops.HostOptions{Runner: s.host, Policy: policy})
}

// containerStatusHealth extracts "status|health" from a ContainerInspect.
func containerStatusHealth(insp dockerops.ContainerInspect) (string, string) {
	health := ""
	if insp.State.Health != nil {
		health = insp.State.Health.Status
	}
	return insp.State.Status, health
}

// waitContainerHealthOps ports _cloudif_wait_health using DockerOps: it only
// succeeds on `running|healthy` (a container with no healthcheck never counts
// as healthy, matching the legacy `--format` expression).
func waitContainerHealthOps(ctx context.Context, ops dockerops.DockerOps, container string, timeoutSeconds int) map[string]any {
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		if insp, err := ops.InspectContainer(ctx, container); err == nil {
			status, health := containerStatusHealth(insp)
			last = status + "|" + health
			if status == "running" && health == "healthy" {
				return map[string]any{"ok": true, "state": last}
			}
			if strings.HasPrefix(status, "exited") || strings.HasPrefix(status, "dead") {
				break
			}
		} else {
			last = ""
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		if rem > 2*time.Second {
			rem = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return map[string]any{"ok": false, "state": last}
		case <-time.After(rem):
		}
	}
	return map[string]any{"ok": false, "state": last}
}

// sanitizeTerminalName ports _cloudif_ensure_container_terminal's naming.
func sanitizeTerminalName(container string) string {
	clean := reTerminalSanitize.ReplaceAllString(container, "-")
	if len(clean) > 48 {
		clean = clean[len(clean)-48:]
	}
	return "sh-" + clean
}

// ensureContainerTerminal ports _cloudif_ensure_container_terminal.
// resolveDeployServerID ports the server_id resolution used by
// cloudif_publication_deploy: project stack info/config, then ListServers
// preferring "Local", then the first server.
func (s *Server) resolveDeployServerID(ctx context.Context, project string) string {
	stack, _, _ := s.v131Stack(ctx, "", project)
	if stack != nil {
		if v := strings.TrimSpace(strVal(childMap(stack, "info")["server_id"])); v != "" {
			return normalizeResourceID(v)
		}
		if v := strings.TrimSpace(strVal(childMap(stack, "config")["server_id"])); v != "" {
			return normalizeResourceID(v)
		}
	}
	res := s.komodoCall(ctx, komodo.Read, "ListServers", map[string]any{})
	var preferred map[string]any
	for _, raw := range listItems(res.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == "Local" {
			preferred = item
			break
		}
	}
	if preferred == nil {
		for _, raw := range listItems(res.Data) {
			if item, _ := raw.(map[string]any); item != nil {
				preferred = item
				break
			}
		}
	}
	return oidFromMap(preferred)
}

// dockerImageIDHost runs `docker image inspect <ref> --format {{.Id}}` through
// hostcmd. Used for caller-supplied sha256 IDs and tags whose repo may fall
// outside the DockerOps allowlist.
func (s *Server) dockerImageIDHost(ctx context.Context, ref string, timeout time.Duration) string {
	if strings.TrimSpace(ref) == "" {
		return ""
	}
	res := s.hostRun(ctx, "docker", []string{"image", "inspect", ref, "--format", "{{.Id}}"}, "", timeout)
	if !res.OK() {
		return ""
	}
	return strings.TrimSpace(res.Stdout)
}

// dockerImageStartupHost runs `docker image inspect <ref>` and extracts the
// concatenated Entrypoint+Cmd startup argv (legacy base startup).
func (s *Server) dockerImageStartupHost(ctx context.Context, ref string, timeout time.Duration) []string {
	if strings.TrimSpace(ref) == "" {
		return nil
	}
	res := s.hostRun(ctx, "docker", []string{"image", "inspect", ref}, "", timeout)
	if !res.OK() {
		return nil
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &rows); err != nil || len(rows) == 0 {
		return nil
	}
	cfg := mapField(rows[0], "Config")
	return startupFromConfig(cfg)
}

func argList(v any) []string {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, raw := range t {
			if s := strVal(raw); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func startupFromConfig(cfg map[string]any) []string {
	if cfg == nil {
		return nil
	}
	startup := []string{}
	startup = append(startup, argList(cfg["Entrypoint"])...)
	startup = append(startup, argList(cfg["Cmd"])...)
	return startup
}

// opsErrorDetail returns a bounded, secret-free error detail (stderr only for
// dockerops CommandError already collapsed by the package).
func opsErrorDetail(err error, limit int) string {
	if err == nil {
		return ""
	}
	return clipRunes(err.Error(), limit)
}

// storeErrorBody converts a Store failure into the legacy-compatible typed
// 503 body (state_unavailable) while keeping the caller's context.
func storeErrorBody(s *Server, err error) map[string]any {
	body := map[string]any{"ok": false, "error": "state_unavailable", "mode": s.storeMode()}
	if err != nil {
		body["class"] = state.Classify(err)
		body["detail"] = redactError(err)
	}
	return body
}
