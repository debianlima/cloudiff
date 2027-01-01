package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloudiff.local/agents/komodo-agent/internal/dockerops"
	"cloudiff.local/agents/komodo-agent/internal/hostcmd"
	"cloudiff.local/agents/komodo-agent/internal/state"
)

var reImageIDStrict = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// handleProjectPreviewSnapshot ports cloudif_preview_snapshot (4281): freeze
// the preview workspace as a git commit in a temporary index, freeze the
// container runtime with DockerOps.Commit (ENTRYPOINT/CMD from startup_json)
// and report both diffs.
func (s *Server) handleProjectPreviewSnapshot(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	payload, ok := s.readPublicationPayload(w, r)
	if !ok {
		return
	}
	project := state.NormalizeProject(strVal(payload["project"]))
	num, okNum := pyIntStrict(payload["public_number"])
	candidate, okCandidate := pyIntStrict(payload["candidate_number"])
	if !okNum || !okCandidate {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("invalid_candidate_request", nil))
		return
	}
	row, found, err := s.previewStateRow(ctx, project)
	if err != nil {
		s.stateUnavailable(w, err, "")
		return
	}
	if !found {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_not_ready", "message": "O Preview ainda não foi preparado.",
		})
		return
	}
	container := strings.TrimSpace(row.Container)
	generation := row.Generation
	if generation <= 0 {
		generation = 1
	}
	if !pyTruthy(s.waitHealth(ctx, container, 2)["ok"]) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "preview_not_healthy", "message": "O Preview não está saudável para homologação.",
		})
		return
	}

	labels := map[string]string{}
	ops := s.dockerOpsFor()
	if ops != nil {
		if inspected, ierr := ops.InspectContainer(ctx, container); ierr == nil {
			if inspected.Config.Labels != nil {
				labels = inspected.Config.Labels
			}
		}
	}
	artifactKind := strings.ToLower(strings.TrimSpace(labels["org.cloudiff.artifact-kind"]))
	compositeApp := fmt.Sprintf("cloudif-p%d-w%d-preview-app", num, generation)
	compositeExists := false
	if ops != nil {
		if _, ierr := ops.InspectContainer(ctx, compositeApp); ierr == nil {
			compositeExists = true
		}
	}
	if compositeExists || strings.HasSuffix(artifactKind, "sidecar") || strings.Contains(artifactKind, "gateway") {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "preview_composite_runtime_requires_manifest",
			"message":              "Este Preview usa runtime composto (app/gateway ou volume próprio). Configure o manifest/runtime completo antes de enviar para Homologação; o gateway não será congelado como se fosse a aplicação.",
			"container":            container,
			"compositeAppDetected": compositeExists,
			"secretValuesIncluded": false,
		})
		return
	}

	workspace := strings.TrimSpace(row.WorkspacePath)
	git := s.previewGitSync(ctx, workspace, true, 45*time.Second, "")
	if !pyTruthy(git["remoteAvailable"]) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "error": "git_remote_unavailable",
			"message": "Estamos com dificuldade de conexão com o repositório Git. O Preview continua disponível, mas o envio para homologação está temporariamente bloqueado. Tente novamente em alguns instantes ou procure o administrador.",
			"git":     git,
		})
		return
	}
	if strVal(git["status"]) == "conflict" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "git_sync_conflict", "message": git["message"], "git": git,
		})
		return
	}

	parent := s.gitRevParse(ctx, workspace, "HEAD", 60*time.Second)
	indexPath := filepath.Join(os.TempDir(), fmt.Sprintf("cloudif-stage-index-%d-%d", os.Getpid(), time.Now().UnixNano()))
	envPairs := []string{
		"GIT_INDEX_FILE=" + indexPath,
		"GIT_AUTHOR_NAME=CloudIFF Candidate",
		"GIT_AUTHOR_EMAIL=cloudiff@local",
		"GIT_COMMITTER_NAME=CloudIFF Candidate",
		"GIT_COMMITTER_EMAIL=cloudiff@local",
	}
	commit := ""
	failedStage := ""
	func() {
		defer os.Remove(indexPath)
		if res := s.gitWithEnv(ctx, workspace, envPairs, []string{"read-tree", "HEAD"}, "", 30*time.Second); !res.OK() {
			failedStage = "candidate_index_init_failed"
			return
		}
		if res := s.gitWithEnv(ctx, workspace, envPairs, []string{"add", "-A", "--", "."}, "", 60*time.Second); !res.OK() {
			failedStage = "candidate_index_add_failed"
			return
		}
		treeRes := s.gitWithEnv(ctx, workspace, envPairs, []string{"write-tree"}, "", 30*time.Second)
		tree := strings.TrimSpace(treeRes.Stdout)
		commitRes := s.gitWithEnv(ctx, workspace, envPairs,
			[]string{"commit-tree", tree, "-p", parent},
			fmt.Sprintf("CloudIFF homologation H%d\n", candidate), 30*time.Second)
		commit = strings.TrimSpace(commitRes.Stdout)
	}()
	if failedStage != "" || !reHex40.MatchString(commit) {
		message := "Não foi possível congelar o código atual para homologação."
		if failedStage != "" {
			message = "Não foi possível congelar o código atual para homologação (" + failedStage + ")."
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "candidate_git_snapshot_failed", "message": message,
		})
		return
	}

	files := []any{}
	added, removed := 0, 0
	numstat := s.hostRun(ctx, "git", []string{"-C", workspace, "diff", "--numstat", parent, commit}, "", 60*time.Second)
	for _, line := range strings.Split(numstat.Stdout, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		a, r := 0, 0
		if n, err := strconv.Atoi(parts[0]); err == nil {
			a = n
		}
		if n, err := strconv.Atoi(parts[1]); err == nil {
			r = n
		}
		added += a
		removed += r
		files = append(files, map[string]any{"path": clipRunes(parts[2], 300), "added": a, "removed": r})
	}

	runtimeChanges := []any{}
	diffProc := s.hostRun(ctx, "docker", []string{"diff", container}, "", 30*time.Second)
	if diffProc.OK() {
		for _, raw := range strings.Split(diffProc.Stdout, "\n") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			parts := strings.SplitN(raw, " ", 2)
			if len(parts) != 2 {
				continue
			}
			kind, path := parts[0], parts[1]
			if strings.HasPrefix(path, "/var/www/html") || strings.HasPrefix(path, "/run/") ||
				strings.HasPrefix(path, "/var/run/") || strings.HasPrefix(path, "/tmp/") ||
				strings.HasPrefix(path, "/var/log/") {
				continue
			}
			runtimeChanges = append(runtimeChanges, map[string]any{"kind": kind, "path": clipRunes(path, 300)})
		}
	}

	startup := map[string]any{}
	if strings.TrimSpace(row.StartupJSON) != "" {
		_ = json.Unmarshal([]byte(row.StartupJSON), &startup)
	}
	entrypoint, hasEntrypoint := stringListField(startup["entrypoint"])
	cmd, hasCmd := stringListField(startup["cmd"])
	// Python adds --change for any entrypoint/cmd value that is a list, even an
	// empty one; stringListField reports presence separately.
	hasEntrypoint = hasEntrypoint && isJSONList(startup["entrypoint"])
	hasCmd = hasCmd && isJSONList(startup["cmd"])

	tag := fmt.Sprintf("cloudif/project-%d:preview-w%d-h%d-runtime", num, generation, candidate)
	if _, err := s.dockerOpsCommit(ctx, dockerops.CommitSpec{
		Container: container, Image: tag, Entrypoint: entrypoint, Cmd: cmd,
		HasEntrypoint: hasEntrypoint, HasCmd: hasCmd,
	}); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"ok": false, "error": "candidate_runtime_snapshot_failed",
			"message": "Não foi possível congelar o runtime atual do Preview.",
		})
		return
	}
	if ops == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "candidate_runtime_snapshot_invalid"})
		return
	}
	img, err := ops.InspectImage(ctx, tag)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "candidate_runtime_snapshot_invalid"})
		return
	}
	startupTokens := []string{}
	for _, value := range append(append([]string{}, img.Config.Entrypoint...), img.Config.Cmd...) {
		if value != "" {
			startupTokens = append(startupTokens, value)
		}
	}
	if len(startupTokens) == 0 || !reImageIDStrict.MatchString(img.ID) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "candidate_runtime_snapshot_invalid"})
		return
	}

	fileCount := len(files)
	changeCount := len(runtimeChanges)
	if len(files) > 300 {
		files = files[:300]
	}
	if len(runtimeChanges) > 200 {
		runtimeChanges = runtimeChanges[:200]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "project": project, "public_number": num, "candidate_number": candidate,
		"stageCode": "H" + itoa(candidate), "previewGeneration": generation,
		"commit": commit, "parentCommit": parent, "baseImage": tag, "baseImageId": img.ID,
		"baseRevision": generation,
		"diff": map[string]any{
			"files": files, "fileCount": fileCount, "added": added, "removed": removed,
		},
		"runtimeDiff": map[string]any{
			"changes": runtimeChanges, "changeCount": changeCount,
		},
		"git": git, "secretValuesIncluded": false,
	})
}

// gitWithEnv runs `env KEY=VALUE... git -C workspace <args>` through hostcmd
// (fixed argv, no shell). The legacy snapshot needs GIT_INDEX_FILE for a
// throwaway index; hostcmd.Runner has no env parameter, so the fixed `env`
// binary wrapper carries it without touching the agent process environment.
func (s *Server) gitWithEnv(ctx context.Context, workspace string, envPairs, args []string, stdin string, timeout time.Duration) hostcmd.Result {
	argv := make([]string, 0, len(envPairs)+3+len(args))
	argv = append(argv, envPairs...)
	argv = append(argv, "git", "-C", workspace)
	argv = append(argv, args...)
	return s.hostRun(ctx, "env", argv, stdin, timeout)
}

func isJSONList(v any) bool {
	_, ok := v.([]any)
	return ok
}

// stringListField converts a JSON array (or a single string) into []string.
func stringListField(v any) ([]string, bool) {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, raw := range t {
			out = append(out, strVal(raw))
		}
		return out, true
	case string:
		return []string{t}, true
	default:
		return nil, false
	}
}
