package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/state"
)

var (
	reComposeImage = regexp.MustCompile(`(?m)^\s*image:\s*["']?([^"'\s#]+)`)
)

// handleProjectRuntimeInspect ports cloudif_project_runtime_inspect (3691):
// host git metadata + docker ps/inspect + docker exec probes, read-only.
func (s *Server) handleProjectRuntimeInspect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	for key := range payload {
		if key != "project" && key != "public_numbers" {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_request", nil))
			return
		}
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	if strings.TrimSpace(strVal(payload["project"])) == "" || project == "" || project == "unknown" {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_project", nil))
		return
	}
	numbers := []int{}
	if raw, ok := payload["public_numbers"].([]any); ok {
		for _, value := range raw {
			var n int
			switch t := value.(type) {
			case json.Number:
				if v, err := t.Int64(); err == nil {
					n = int(v)
				}
			case float64:
				n = int(t)
			case string:
				_, _ = fmt.Sscanf(strings.TrimSpace(t), "%d", &n)
			}
			if n >= 1 && n <= 999999999 {
				numbers = append(numbers, n)
			}
		}
	}
	repo := s.projectStackDir(project)
	_, gitErr := os.Stat(filepath.Join(repo, ".git"))
	repositoryPresent := gitErr == nil
	files := []string{}
	commit := ""
	composeImages := []string{}
	if repositoryPresent {
		rev := s.hostRun(ctx, "git", []string{"-C", repo, "rev-parse", "HEAD"}, "", 12*time.Second)
		if !rev.OK() {
			files = []string{}
			commit = ""
		} else {
			commit = strings.TrimSpace(rev.Stdout)
			tree := s.hostRun(ctx, "git", []string{"-C", repo, "ls-tree", "-r", "--name-only", commit}, "", 12*time.Second)
			if !tree.OK() {
				files = []string{}
				commit = ""
			} else {
				for _, line := range strings.Split(tree.Stdout, "\n") {
					if line != "" {
						files = append(files, line)
					}
				}
			}
		}
		for _, composeName := range []string{"docker-compose.yml", "compose.yaml", "compose.yml"} {
			show := s.hostRun(ctx, "git", []string{"-C", repo, "show", commit + ":" + composeName}, "", 12*time.Second)
			if !show.OK() {
				continue
			}
			for _, m := range reComposeImage.FindAllStringSubmatch(show.Stdout, -1) {
				composeImages = append(composeImages, m[1])
			}
		}
	}
	fileSet := map[string]bool{}
	for _, f := range files {
		fileSet[f] = true
	}
	has := func(name string) bool {
		if fileSet[name] {
			return true
		}
		for _, f := range files {
			if strings.HasSuffix(f, "/"+name) {
				return true
			}
		}
		return false
	}
	framework := "Não identificado"
	evidence := []string{}
	if repositoryPresent && has("package.json") {
		target := "package.json"
		for _, f := range files {
			if f == "package.json" || strings.HasSuffix(f, "/package.json") {
				target = f
				break
			}
		}
		pkg := map[string]any{}
		show := s.hostRun(ctx, "git", []string{"-C", repo, "show", commit + ":" + target}, "", 12*time.Second)
		if show.OK() {
			_ = json.Unmarshal([]byte(show.Stdout), &pkg)
		}
		deps := map[string]bool{}
		for _, field := range []string{"dependencies", "devDependencies"} {
			if m, ok := pkg[field].(map[string]any); ok {
				for k := range m {
					deps[k] = true
				}
			}
		}
		mapping := [][2]string{{"next", "Next.js"}, {"nuxt", "Nuxt"}, {"@angular/core", "Angular"}, {"@sveltejs/kit", "SvelteKit"}, {"astro", "Astro"}, {"vite", "Vite"}, {"express", "Express"}}
		matched := false
		for _, pair := range mapping {
			if deps[pair[0]] {
				framework = pair[1]
				evidence = append(evidence, "package.json", pair[0])
				matched = true
				break
			}
		}
		if !matched {
			framework = "Node.js"
			evidence = append(evidence, "package.json")
		}
	} else if repositoryPresent && (has("composer.json") || has("index.php")) {
		framework = "PHP"
		if has("composer.json") {
			evidence = append(evidence, "composer.json")
		} else {
			evidence = append(evidence, "index.php")
		}
	} else if repositoryPresent && (has("requirements.txt") || has("pyproject.toml")) {
		framework = "Python"
		if has("requirements.txt") {
			evidence = append(evidence, "requirements.txt")
		} else {
			evidence = append(evidence, "pyproject.toml")
		}
	} else if repositoryPresent && (has("index.html") || hasPublishedHTML(files)) {
		framework = "Site estático"
		evidence = append(evidence, "arquivo HTML publicado")
	}
	if framework == "Não identificado" {
		for _, img := range composeImages {
			if strings.Contains(strings.ToLower(img), "nginx") {
				framework = "Site estático"
				evidence = append(evidence, "imagem Nginx no compose")
				break
			}
		}
	}
	containers := []map[string]any{}
	if ids, err := dockerPSIDs(ctx, s, true); err == nil && len(ids) > 0 {
		if rows, err := dockerInspectRows(ctx, s, ids, 30*time.Second); err == nil {
			expected := map[string]bool{project: true, "cloudif-" + project: true}
			for _, row := range rows {
				cfg := mapField(row, "Config")
				labels := mapField(cfg, "Labels")
				name := strings.TrimPrefix(strVal(row["Name"]), "/")
				composeProject := strVal(labels["com.docker.compose.project"])
				direct := strVal(labels["cloudif.project"])
				publication := false
				for _, n := range numbers {
					if match, _ := regexp.MatchString(fmt.Sprintf(`^cloudif-p%d-d[0-9]+-web$`, n), name); match {
						publication = true
						break
					}
				}
				if direct == project || expected[composeProject] || strings.Contains(name, project) || publication {
					containers = append(containers, map[string]any{
						"name":    name,
						"image":   strVal(cfg["Image"]),
						"running": pyTruthy(mapField(row, "State")["Running"]),
					})
				}
			}
		}
	}
	probes := [][2]string{{"node", "node --version"}, {"npm", "npm --version"}, {"php", "php --version"}, {"python", "python3 --version"}, {"nginx", "nginx -v"}, {"apache", "apache2 -v"}, {"httpd", "httpd -v"}}
	runtimes := map[string]map[string]string{}
	for _, c := range containers {
		if running, _ := c["running"].(bool); !running {
			continue
		}
		name, _ := c["name"].(string)
		found := map[string]string{}
		for _, probe := range probes {
			parts := strings.Fields(probe[1])
			args := append([]string{"exec", name}, parts...)
			res := s.hostRun(ctx, "docker", args, "", 6*time.Second)
			text := strings.Join(strings.Fields(res.Text()), " ")
			if len(text) > 180 {
				text = text[:180]
			}
			if res.OK() && text != "" {
				found[probe[0]] = text
			}
		}
		if len(found) > 0 {
			runtimes[name] = found
		}
	}
	flat := map[string]string{}
	for _, c := range containers {
		name, _ := c["name"].(string)
		for _, probe := range probes {
			if v, ok := runtimes[name][probe[0]]; ok {
				if _, exists := flat[probe[0]]; !exists {
					flat[probe[0]] = v
				}
			}
		}
	}
	var server any
	nginx := false
	if _, ok := flat["nginx"]; ok {
		nginx = true
	}
	if !nginx {
		for _, img := range composeImages {
			if strings.Contains(strings.ToLower(img), "nginx") {
				nginx = true
				break
			}
		}
	}
	if !nginx {
		for _, c := range containers {
			img, _ := c["image"].(string)
			if strings.Contains(strings.ToLower(img), "nginx") {
				nginx = true
				break
			}
		}
	}
	if nginx {
		server = "Nginx"
	} else if _, ok := flat["apache"]; ok {
		server = "Apache"
	} else if _, ok := flat["httpd"]; ok {
		server = "Apache"
	}
	manifestNames := map[string]bool{"package.json": true, "composer.json": true, "requirements.txt": true, "pyproject.toml": true, "index.php": true, "index.html": true, "docker-compose.yml": true, "compose.yaml": true, "compose.yml": true}
	manifest := []string{}
	for _, f := range files {
		base := f
		if i := strings.LastIndex(f, "/"); i >= 0 {
			base = f[i+1:]
		}
		if manifestNames[base] && len(manifest) < 30 {
			manifest = append(manifest, f)
		}
	}
	composeImages = sortedUnique(composeImages)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"read_only": true,
		"project":   project,
		"repository": map[string]any{
			"present":        repositoryPresent,
			"commit":         commit,
			"file_count":     len(files),
			"manifest_files": manifest,
		},
		"detection": map[string]any{
			"framework": framework,
			"evidence":  evidence,
			"server":    server,
			"runtimes":  flat,
		},
		"containers":         containers,
		"container_probes":   runtimes,
		"compose_images":     composeImages,
		"mutation_supported": false,
		"mutation_reason":    "framework_change_requires_transactional_repository_proposal_build_validation_and_rollback",
		"secrets_exposed":    false,
	})
}

func hasPublishedHTML(files []string) bool {
	for _, f := range files {
		if strings.HasSuffix(f, ".html") && (strings.HasPrefix(f, "site/") || strings.HasPrefix(f, "dist/") || strings.HasPrefix(f, "build/") || strings.HasPrefix(f, "public/")) {
			return true
		}
	}
	return false
}

func sortedUnique(items []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}
