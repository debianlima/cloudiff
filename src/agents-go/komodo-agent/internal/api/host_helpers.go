package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/komodo"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

var (
	reDockerName     = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	reWebContainer   = regexp.MustCompile(`^cloudif-p([0-9]+)-d([0-9]+)-web$`)
	reComposeProject = regexp.MustCompile(`^cloudif-p[0-9]+-d[0-9]+$`)
)

func (s *Server) hostRun(ctx context.Context, name string, args []string, stdin string, timeout time.Duration) hostcmd.Result {
	if s.host == nil {
		return hostcmd.Result{ExitCode: -1, Err: errors.New("host_runner_unavailable")}
	}
	return s.host.Run(ctx, name, args, stdin, timeout)
}

func (s *Server) komodoCall(ctx context.Context, kind komodo.Kind, op string, params any) komodo.Result {
	if s.komodo == nil {
		return komodo.Result{OK: false, Error: "komodo_not_configured", Kind: kind, Type: op}
	}
	return s.komodo.Call(ctx, kind, op, params)
}

func decodeList(raw json.RawMessage) []any {
	if len(raw) == 0 {
		return nil
	}
	var out []any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func mapField(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

func listField(m map[string]any, key string) []any {
	if m == nil {
		return nil
	}
	if v, ok := m[key].([]any); ok {
		return v
	}
	return nil
}

func pyOrDefault(m map[string]any, key, def string) string {
	if m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || !pyTruthy(v) {
		return def
	}
	return strVal(v)
}

// readPublicationPayload mirrors legacy _cloudif_pub_json: a malformed body is
// treated as an empty object, not an error. Only the body cap is enforced.
func (s *Server) readPublicationPayload(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	payload, err := readJSONObject(w, r, s.cfg.Limits.MaxBody)
	if err == nil {
		return payload, true
	}
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, errorEnvelope("request_too_large", nil))
		return nil, false
	}
	return map[string]any{}, true
}

func resolveLocalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		if abs, err := filepath.Abs(resolved); err == nil {
			return abs
		}
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func (s *Server) projectStackDir(project string) string {
	return filepath.Join(s.stackRoot, "cloudif-"+project)
}

func dockerPSIDs(ctx context.Context, s *Server, all bool) ([]string, error) {
	args := []string{"ps", "-q"}
	if all {
		args = []string{"ps", "-aq"}
	}
	res := s.hostRun(ctx, "docker", args, "", 15*time.Second)
	if !res.OK() {
		if res.Err != nil {
			return nil, res.Err
		}
		return nil, errors.New("docker ps failed")
	}
	return strings.Fields(res.Stdout), nil
}

func dockerInspectRows(ctx context.Context, s *Server, ids []string, timeout time.Duration) ([]map[string]any, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := append([]string{"inspect"}, ids...)
	res := s.hostRun(ctx, "docker", args, "", timeout)
	if !res.OK() {
		if res.Err != nil {
			return nil, res.Err
		}
		return nil, errors.New("docker inspect failed")
	}
	return dockerInspectRowsFromStdout(res.Stdout)
}

func dockerInspectRowsFromStdout(stdout string) ([]map[string]any, error) {
	var rows []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *Server) activePublicationStack(ctx context.Context, project, fallbackStackID string) map[string]any {
	fallbackStackID = normalizeResourceID(fallbackStackID)
	publicNumbers := map[string]bool{}
	activeContainer := ""
	composeProject := ""
	if ids, err := dockerPSIDs(ctx, s, false); err == nil && len(ids) > 0 {
		if rows, err := dockerInspectRows(ctx, s, ids, 30*time.Second); err == nil {
			expected := resolveLocalPath(filepath.Join(s.projectStackDir(project), ".cloudif", "docker-compose.yml"))
			for _, row := range rows {
				cfg := mapField(row, "Config")
				labels := mapField(cfg, "Labels")
				name := strings.TrimPrefix(strVal(row["Name"]), "/")
				for _, file := range strings.Split(strVal(labels["com.docker.compose.project.config_files"]), ",") {
					if strings.TrimSpace(file) == expected {
						if m := reWebContainer.FindStringSubmatch(name); m != nil {
							publicNumbers[m[1]] = true
						}
					}
				}
			}
			for _, row := range rows {
				name := strings.TrimPrefix(strVal(row["Name"]), "/")
				net := mapField(row, "NetworkSettings")
				networks := mapField(net, "Networks")
				found := false
				for _, item := range networks {
					nd, _ := item.(map[string]any)
					for _, alias := range listField(nd, "Aliases") {
						aliasName := strVal(alias)
						for number := range publicNumbers {
							if aliasName == "cloudif-p"+number+"-active-web" {
								activeContainer = name
								cfg := mapField(row, "Config")
								labels := mapField(cfg, "Labels")
								composeProject = strVal(labels["com.docker.compose.project"])
								found = true
								break
							}
						}
						if found {
							break
						}
					}
					if found {
						break
					}
				}
				if found {
					break
				}
			}
		}
	}
	if composeProject == "" || !reComposeProject.MatchString(composeProject) {
		return map[string]any{"ok": false, "stack_id": fallbackStackID, "container": activeContainer, "reason": "active_version_stack_not_found"}
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	var stackID string
	for _, raw := range decodeList(listed.Data) {
		item, _ := raw.(map[string]any)
		if item != nil && strVal(item["name"]) == composeProject {
			stackID = oidFromMap(item)
			break
		}
	}
	return map[string]any{"ok": stackID != "", "stack_id": firstNonEmpty(stackID, fallbackStackID), "stack_name": composeProject, "container": activeContainer}
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func (s *Server) relatedStackIDs(ctx context.Context, project string, integration state.Integration) []string {
	project = state.NormalizeProject(project)
	related := []string{}
	seen := map[string]bool{}
	add := func(id string) {
		id = normalizeResourceID(id)
		if id != "" && !seen[id] {
			seen[id] = true
			related = append(related, id)
		}
	}
	listed := s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
	items := decodeList(listed.Data)
	baseID := normalizeResourceID(integration.StackID)
	add(baseID)
	publicNumbers := map[string]bool{}
	if ids, err := dockerPSIDs(ctx, s, true); err == nil && len(ids) > 0 {
		if rows, err := dockerInspectRows(ctx, s, ids, 30*time.Second); err == nil {
			expectedRoot := resolveLocalPath(s.projectStackDir(project))
			for _, row := range rows {
				cfg := mapField(row, "Config")
				labels := mapField(cfg, "Labels")
				name := strings.TrimPrefix(strVal(row["Name"]), "/")
				if strings.Contains(strVal(labels["com.docker.compose.project.config_files"]), expectedRoot) {
					if m := reWebContainer.FindStringSubmatch(name); m != nil {
						publicNumbers[m[1]] = true
					}
				}
			}
		}
	}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		name := strVal(item["name"])
		for number := range publicNumbers {
			if strings.HasPrefix(name, "cloudif-p"+number+"-d") {
				add(oidFromMap(item))
			}
		}
	}
	tenant := strings.TrimSpace(integration.Tenant)
	if tenant != "" {
		tenantName := "cloudif-tenant-" + state.NormalizeProject(tenant)
		var tenantStack map[string]any
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item != nil && strVal(item["name"]) == tenantName {
				tenantStack = item
				break
			}
		}
		if tenantStack == nil {
			servers := s.komodoCall(ctx, komodo.Read, "ListServers", map[string]any{})
			var serverID string
			for _, raw := range decodeList(servers.Data) {
				item, _ := raw.(map[string]any)
				if item != nil && strVal(item["name"]) == "Hospedagem-Supabase" {
					serverID = oidFromMap(item)
					break
				}
			}
			if serverID != "" {
				cfg := map[string]any{
					"server_id": serverID, "files_on_host": true, "run_directory": "/srv/cloudif/tenants/" + tenant,
					"file_paths": []string{"docker-compose.yml"}, "env_file_path": ".env", "project_name": "cloudif_" + tenant,
					"auto_pull": false, "run_build": false, "webhook_enabled": false, "send_alerts": false,
				}
				s.komodoCall(ctx, komodo.Write, "CreateStack", map[string]any{"name": tenantName, "config": cfg})
				listed = s.komodoCall(ctx, komodo.Read, "ListStacks", map[string]any{})
				items = decodeList(listed.Data)
				for _, raw := range items {
					item, _ := raw.(map[string]any)
					if item != nil && strVal(item["name"]) == tenantName {
						tenantStack = item
						break
					}
				}
			}
		}
		if tenantStack != nil {
			add(oidFromMap(tenantStack))
		}
	}
	return related
}
