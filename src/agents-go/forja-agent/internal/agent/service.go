package agent

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"cloudiff.local/agents/forja-agent/internal/config"
	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/fileops"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/gitcli"
	"cloudiff.local/agents/forja-agent/internal/identity"
	"cloudiff.local/agents/forja-agent/internal/komodo"
	"cloudiff.local/agents/forja-agent/internal/obs"
	"cloudiff.local/agents/forja-agent/internal/state"
)

// Deps are the collaborators of the service.
type Deps struct {
	Config        config.Config
	Store         *state.Store
	Fileops       *fileops.Store
	Git           gitcli.Runner
	Repos         forgejo.RepoAPI
	Releases      forgejo.ReleaseAPI
	Pulls         forgejo.PullAPI
	Files         forgejo.FileAPI
	Collaborators forgejo.CollabAPI
	Archives      forgejo.ArchiveAPI
	Komodo        komodo.API
	KomodoAgent   komodo.Agent
	Directory     identity.Directory
	Provisioner   identity.Provisioner
	Log           *slog.Logger
	Metrics       *obs.Metrics
}

// Service implements the agent use cases.
type Service struct {
	cfg         config.Config
	store       *state.Store
	fileops     *fileops.Store
	git         gitcli.Runner
	repos       forgejo.RepoAPI
	releases    forgejo.ReleaseAPI
	pulls       forgejo.PullAPI
	files       forgejo.FileAPI
	collab      forgejo.CollabAPI
	archives    forgejo.ArchiveAPI
	komodo      komodo.API
	agent       komodo.Agent
	dir         identity.Directory
	provisioner identity.Provisioner
	log         *slog.Logger
	metrics     *obs.Metrics

	pushSlots chan struct{}
}

// New wires a service.
func New(deps Deps) *Service {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		cfg:         deps.Config,
		store:       deps.Store,
		fileops:     deps.Fileops,
		git:         deps.Git,
		repos:       deps.Repos,
		releases:    deps.Releases,
		pulls:       deps.Pulls,
		files:       deps.Files,
		collab:      deps.Collaborators,
		archives:    deps.Archives,
		komodo:      deps.Komodo,
		agent:       deps.KomodoAgent,
		dir:         deps.Directory,
		provisioner: deps.Provisioner,
		log:         log,
		metrics:     deps.Metrics,
		pushSlots:   make(chan struct{}, 4),
	}
}

// Ready verifies that the agent can persist state. It never touches Forgejo,
// Komodo or Authentik: readiness of dependencies is reported by /status.
func (s *Service) Ready() error { return s.store.Ready() }

// Status answers GET /status: probe Forgejo and Komodo without failing the
// request when either is down.
func (s *Service) Status(ctx context.Context) (int, any) {
	return http.StatusOK, map[string]any{
		"ok":      true,
		"forgejo": s.forgejoStatus(ctx),
		"komodo":  s.komodoStatus(ctx),
	}
}

func (s *Service) forgejoStatus(ctx context.Context) map[string]any {
	if strings.TrimSpace(s.cfg.Forgejo.URL) == "" {
		return map[string]any{"ok": false, "message": "FORGEJO_URL vazio."}
	}
	probe, cancel := context.WithTimeout(ctx, s.cfg.IntegrationTimeout)
	defer cancel()
	body, status, err := s.repos.Version(probe)
	if err == nil && status == http.StatusOK {
		return map[string]any{"ok": true, "message": "Forgejo API respondeu.", "data": body}
	}
	return map[string]any{
		"ok":      false,
		"message": fmt.Sprintf("Forgejo API falhou. Status %d.", status),
		"detail":  upstreamDetail(status, body, err),
	}
}

func (s *Service) komodoStatus(ctx context.Context) map[string]any {
	if strings.TrimSpace(s.cfg.Komodo.URL) == "" {
		return map[string]any{"ok": false, "message": "KOMODO_URL vazio."}
	}
	probe, cancel := context.WithTimeout(ctx, s.cfg.IntegrationTimeout)
	defer cancel()
	result, err := s.komodo.Health(probe)
	if err == nil && result.OK {
		return map[string]any{
			"ok":      true,
			"message": fmt.Sprintf("Komodo respondeu em %s.", result.Path),
			"data":    result.Data,
		}
	}
	return map[string]any{
		"ok":      false,
		"message": fmt.Sprintf("Komodo não respondeu nos endpoints testados. Último status %d.", result.Status),
	}
}

// Projects answers GET /projects.
func (s *Service) Projects(ctx context.Context) (int, any) {
	docs, err := s.store.List()
	if err != nil {
		s.log.WarnContext(ctx, "list projects skipped unreadable documents", "error", err)
	}
	projects := make([]any, 0, len(docs))
	for _, doc := range docs {
		projects = append(projects, doc)
	}
	return http.StatusOK, map[string]any{"ok": true, "projects": projects}
}

// ProjectStatus answers GET /project/status.
func (s *Service) ProjectStatus(ctx context.Context, slug string) (int, any) {
	doc, exists, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "project": nil}
	}
	return http.StatusOK, map[string]any{"ok": true, "project": doc}
}

// EnsureProject answers POST /project/ensure.
func (s *Service) EnsureProject(ctx context.Context, payload map[string]any) (int, any) {
	slug := str(payload["project_slug"])
	if !domain.ValidSlug(slug) {
		// Legacy: HTTP 200 with ok=false, not 400.
		return http.StatusOK, map[string]any{"ok": false, "message": "project_slug inválido."}
	}
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed; starting a new document", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	for key, value := range payload {
		doc[key] = value
	}

	repoResult := s.ensureRepo(ctx, doc)
	doc["forgejo"] = repoResult
	var webhook map[string]any
	if hasBool(repoResult["ok"], false) {
		webhook = s.ensureForgejoWebhook(ctx, doc)
	} else {
		webhook = map[string]any{"ok": false, "message": "Webhook não criado porque repositório Forgejo falhou."}
	}
	doc["forgejo_webhook"] = webhook
	doc["komodo_webhook"] = s.ensureKomodoWebhook(ctx, doc)
	doc["komodo_trigger"] = s.triggerKomodo(ctx, doc)
	doc["forja_agent_status"] = "attention"
	if hasBool(repoResult["ok"], false) && hasBool(webhook["ok"], false) {
		doc["forja_agent_status"] = "ok"
	}
	doc["finished_at"] = domain.Now()

	saved, err := s.store.Save(slug, doc)
	if err != nil {
		s.log.ErrorContext(ctx, "save project failed", "project_slug", slug, "error", err)
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "state_write_failed"}
	}
	return http.StatusOK, map[string]any{"ok": hasBool(repoResult["ok"], false), "message": "Projeto processado.", "project": saved}
}

// EnsureRepo answers POST /forgejo/ensure-repo.
func (s *Service) EnsureRepo(ctx context.Context, payload map[string]any) (int, any) {
	slug := str(payload["project_slug"])
	if !domain.ValidSlug(slug) {
		return http.StatusOK, map[string]any{"ok": false, "message": "project_slug inválido."}
	}
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed; starting a new document", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	for key, value := range payload {
		doc[key] = value
	}
	repoResult := s.ensureRepo(ctx, doc)
	doc["forgejo"] = repoResult
	if hasBool(repoResult["ok"], false) {
		doc["forgejo_webhook"] = s.ensureForgejoWebhook(ctx, doc)
	}
	saved, err := s.store.Save(slug, doc)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "state_write_failed"}
	}
	return http.StatusOK, map[string]any{"ok": hasBool(repoResult["ok"], false), "project": saved}
}

// EnsureWebhook answers POST /forgejo/ensure-webhook.
func (s *Service) EnsureWebhook(ctx context.Context, payload map[string]any) (int, any) {
	slug := str(payload["project_slug"])
	if !domain.ValidSlug(slug) {
		return http.StatusOK, map[string]any{"ok": false, "message": "project_slug inválido."}
	}
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	for key, value := range payload {
		doc[key] = value
	}
	webhook := s.ensureForgejoWebhook(ctx, doc)
	doc["forgejo_webhook"] = webhook
	saved, err := s.store.Save(slug, doc)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "state_write_failed"}
	}
	return http.StatusOK, map[string]any{"ok": hasBool(webhook["ok"], false), "project": saved}
}

// EnsureKomodoWebhook answers POST /komodo/ensure-webhook.
func (s *Service) EnsureKomodoWebhook(ctx context.Context, payload map[string]any) (int, any) {
	slug := str(payload["project_slug"])
	if !domain.ValidSlug(slug) {
		return http.StatusOK, map[string]any{"ok": false, "message": "project_slug inválido."}
	}
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	for key, value := range payload {
		doc[key] = value
	}
	webhook := s.ensureKomodoWebhook(ctx, doc)
	doc["komodo_webhook"] = webhook
	saved, err := s.store.Save(slug, doc)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "state_write_failed"}
	}
	return http.StatusOK, map[string]any{"ok": hasBool(webhook["ok"], false), "project": saved}
}

// TriggerKomodo answers POST /komodo/trigger.
func (s *Service) TriggerKomodo(ctx context.Context, payload map[string]any) (int, any) {
	slug := str(payload["project_slug"])
	if !domain.ValidSlug(slug) {
		return http.StatusOK, map[string]any{"ok": false, "message": "project_slug inválido."}
	}
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{}
	}
	for key, value := range payload {
		doc[key] = value
	}
	trigger := s.triggerKomodo(ctx, doc)
	doc["komodo_trigger"] = trigger
	saved, err := s.store.Save(slug, doc)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "state_write_failed"}
	}
	return http.StatusOK, map[string]any{"ok": hasBool(trigger["ok"], false), "project": saved}
}

func (s *Service) ensureRepo(ctx context.Context, doc map[string]any) map[string]any {
	if strings.TrimSpace(s.cfg.Forgejo.URL) == "" {
		return map[string]any{"ok": false, "message": "FORGEJO_URL vazio."}
	}
	if strings.TrimSpace(s.cfg.Forgejo.Token) == "" {
		return map[string]any{"ok": false, "message": "FORGEJO_TOKEN vazio."}
	}
	slug := getString(doc, "project_slug")
	owner := getString(doc, "forgejo_owner", "owner_user")
	if owner == "" {
		owner = getString(mapOf(doc["access"]), "owner")
	}
	ownerKind := strings.ToLower(getString(doc, "forgejo_owner_kind"))
	if ownerKind == "" {
		ownerKind = "user"
	}
	repo := domain.RepoName(slug, s.cfg.Forgejo.Prefix)
	root := s.cfg.Forgejo.URL

	if owner != "" {
		if ownerKind == "user" {
			if _, status, err := s.repos.UserExists(ctx, owner); err != nil || status != http.StatusOK {
				return map[string]any{
					"ok": false, "error": "forgejo_user_not_found", "owner": owner,
					"message": "O usuário solicitante ainda não existe no Forgejo. Faça o primeiro login e tente novamente.",
				}
			}
		} else if org := s.ensureOrg(ctx, owner); !hasBool(org["ok"], false) {
			return org
		}

		_, status, err := s.repos.Repo(ctx, owner, repo)
		if err == nil && status == http.StatusOK {
			return map[string]any{
				"ok": true, "created": false, "owner": owner, "repo": repo,
				"url": root + "/" + owner + "/" + repo, "message": "Repositório já existe.",
			}
		}
		// Repair the duplicated-prefix name created by older releases.
		legacy := domain.LegacyRepoName(slug, s.cfg.Forgejo.Prefix)
		if legacy != repo {
			if _, legacyStatus, legacyErr := s.repos.Repo(ctx, owner, legacy); legacyErr == nil && legacyStatus == http.StatusOK {
				if renamed, renameErr := s.repos.RenameRepo(ctx, owner, legacy, repo); renameErr == nil && renamed == http.StatusOK {
					return map[string]any{
						"ok": true, "created": false, "repaired": true, "old_repo": legacy, "owner": owner,
						"repo": repo, "url": root + "/" + owner + "/" + repo,
						"message": "Repositório legado renomeado para o padrão canônico.",
					}
				}
			}
		}

		in := forgejo.CreateRepoInput{
			Name:          repo,
			Description:   firstNonEmpty(getString(doc, "description"), "Projeto "+getString(doc, "app_name", "name", "project_slug")),
			Private:       s.cfg.Forgejo.Private,
			AutoInit:      s.cfg.Forgejo.AutoInit,
			DefaultBranch: "main",
		}
		var created forgejo.Repo
		if ownerKind == "user" {
			created, status, err = s.repos.CreateUserRepo(ctx, owner, in)
		} else {
			created, status, err = s.repos.CreateOrgRepo(ctx, owner, in)
		}
		if err == nil && (status == http.StatusCreated || status == http.StatusOK) {
			repoURL := created.HTMLURL
			if repoURL == "" {
				repoURL = root + "/" + owner + "/" + repo
			}
			return map[string]any{
				"ok": true, "created": true, "owner": owner, "repo": repo,
				"url": repoURL, "message": "Repositório criado.",
			}
		}
		return map[string]any{
			"ok": false, "message": "Falha ao criar repositório no namespace pessoal solicitado.",
			"owner": owner, "owner_kind": ownerKind, "detail": upstreamDetail(status, nil, err),
		}
	}

	in := forgejo.CreateRepoInput{
		Name:          repo,
		Description:   firstNonEmpty(getString(doc, "description"), "Projeto "+getString(doc, "app_name", "name", "project_slug")),
		Private:       s.cfg.Forgejo.Private,
		AutoInit:      s.cfg.Forgejo.AutoInit,
		DefaultBranch: "main",
	}
	created, status, err := s.repos.CreateOwnRepo(ctx, in)
	switch {
	case err == nil && (status == http.StatusCreated || status == http.StatusOK):
		name := created.FullName
		if name == "" {
			name = repo
		}
		return map[string]any{
			"ok": true, "created": true, "repo": name, "url": created.HTMLURL,
			"message": "Repositório criado no usuário do token.",
		}
	case err == nil && status == http.StatusConflict:
		return map[string]any{"ok": true, "created": false, "repo": repo, "message": "Repositório já existia."}
	default:
		return map[string]any{"ok": false, "message": "Falha ao criar repositório.", "detail": upstreamDetail(status, nil, err)}
	}
}

func (s *Service) ensureOrg(ctx context.Context, owner string) map[string]any {
	exists, status, err := s.repos.OrgExists(ctx, owner)
	if err == nil && exists {
		return map[string]any{"ok": true, "message": "Organização já existe."}
	}
	if err != nil {
		return map[string]any{"ok": false, "message": "Não foi possível criar organização.", "detail": upstreamDetail(status, nil, err)}
	}
	status, err = s.repos.CreateOrg(ctx, owner)
	if err == nil && (status == http.StatusCreated || status == http.StatusOK) {
		return map[string]any{"ok": true, "message": "Organização criada."}
	}
	return map[string]any{"ok": false, "message": "Não foi possível criar organização.", "detail": upstreamDetail(status, nil, err)}
}

func (s *Service) ensureForgejoWebhook(ctx context.Context, doc map[string]any) map[string]any {
	if strings.TrimSpace(s.cfg.Forgejo.Token) == "" {
		return map[string]any{"ok": false, "message": "FORGEJO_TOKEN vazio."}
	}
	slug := getString(doc, "project_slug")
	forgejoDoc := mapOf(doc["forgejo"])
	owner := firstNonEmpty(getString(forgejoDoc, "owner"), getString(doc, "forgejo_owner"), s.cfg.Forgejo.Owner)
	repo := firstNonEmpty(getString(forgejoDoc, "repo"), domain.RepoName(slug, s.cfg.Forgejo.Prefix))
	owner, repo = splitRepo(repo, owner)
	if owner == "" {
		return map[string]any{"ok": false, "message": "Owner do repositório não definido."}
	}
	secret := getString(doc, "forgejo_webhook_secret")
	if secret == "" {
		generated, err := randomToken()
		if err != nil {
			return map[string]any{"ok": false, "message": "Falha ao gerar segredo do webhook."}
		}
		secret = generated
		doc["forgejo_webhook_secret"] = secret
	}
	hookURL := s.cfg.PrivateURL + "/webhook/forgejo/" + slug

	var existingID int64
	hooks, status, err := s.repos.ListHooks(ctx, owner, repo)
	if err == nil && status == http.StatusOK {
		for _, hook := range hooks {
			if url, _ := hook.Config["url"].(string); url == hookURL {
				existingID = hook.ID
				break
			}
		}
	}
	payload := forgejo.HookInput{
		Config: map[string]any{"url": hookURL, "content_type": "json", "secret": secret},
		Events: []string{"push", "pull_request", "release"},
		Active: true,
	}
	var lastStatus int
	var lastErr error
	for _, hookType := range []string{"forgejo", "gitea"} {
		payload.Type = hookType
		var hook forgejo.Hook
		if existingID != 0 {
			hook, lastStatus, lastErr = s.repos.UpdateHook(ctx, owner, repo, existingID, payload)
		} else {
			hook, lastStatus, lastErr = s.repos.CreateHook(ctx, owner, repo, payload)
		}
		if lastErr == nil && (lastStatus == http.StatusOK || lastStatus == http.StatusCreated) {
			id := existingID
			if id == 0 {
				id = hook.ID
			}
			return map[string]any{
				"ok": true, "message": "Webhook Forgejo configurado.", "url": hookURL,
				"id": id, "type": hookType,
			}
		}
	}
	return map[string]any{
		"ok": false, "message": "Falha ao configurar webhook Forgejo.", "url": hookURL,
		"detail": upstreamDetail(lastStatus, nil, lastErr),
	}
}

func (s *Service) ensureKomodoWebhook(ctx context.Context, doc map[string]any) map[string]any {
	slug := getString(doc, "project_slug")
	token := getString(doc, "komodo_webhook_token")
	if token == "" {
		generated, err := randomToken()
		if err != nil {
			return map[string]any{"ok": false, "created_local": false, "message": "Falha ao gerar token do webhook Komodo."}
		}
		token = generated
		doc["komodo_webhook_token"] = token
	}
	localURL := s.cfg.PrivateURL + "/webhook/komodo/" + slug + "?token=" + url.QueryEscape(token)
	doc["komodo_webhook_url"] = localURL

	if strings.TrimSpace(s.cfg.Komodo.APIBase) == "" || strings.TrimSpace(s.cfg.Komodo.Token) == "" {
		return map[string]any{
			"ok": true, "created_local": true, "created_remote": false,
			"message": "Webhook/token CloudIF-Komodo gerado. API administrativa do Komodo não configurada.",
			"url":     localURL,
		}
	}
	payload := map[string]any{
		"name":        "cloudif-" + slug,
		"project":     slug,
		"tenant":      doc["tenant"],
		"url":         localURL,
		"token":       token,
		"repo":        firstNonEmpty(getString(mapOf(doc["forgejo"]), "url"), getString(doc, "forgejo_expected")),
		"description": getString(doc, "description"),
	}
	result, err := s.komodo.CreateWebhook(ctx, payload)
	if err == nil && result.OK {
		return map[string]any{
			"ok": true, "created_local": true, "created_remote": true,
			"message": fmt.Sprintf("Webhook criado no Komodo em %s.", result.Path),
			"url":     localURL, "detail": result,
		}
	}
	return map[string]any{
		"ok": true, "created_local": true, "created_remote": false,
		"message": "Webhook/token local gerado, mas a API do Komodo não aceitou os endpoints testados.",
		"url":     localURL, "detail": result,
	}
}

func (s *Service) triggerKomodo(ctx context.Context, doc map[string]any) map[string]any {
	slug := getString(doc, "project_slug")
	forgejoDoc := mapOf(doc["forgejo"])
	access := mapOf(doc["access"])
	owner := strings.ToLower(firstNonEmpty(getString(doc, "owner_user"), getString(doc, "forgejo_owner"), getString(access, "owner")))
	repoURL := firstNonEmpty(getString(forgejoDoc, "url"), getString(doc, "repo_url"), getString(doc, "forgejo_expected"))
	name := firstNonEmpty(getString(doc, "name"), getString(doc, "app_name"), slug)
	payload := map[string]any{
		"source":             "cloudif-forja-agent",
		"time":               domain.Now(),
		"project":            slug,
		"project_slug":       slug,
		"slug":               slug,
		"tenant":             doc["tenant"],
		"name":               name,
		"app_name":           name,
		"owner_user":         owner,
		"access":             access,
		"repo_url":           repoURL,
		"repo_url_original":  repoURL,
		"forgejo":            forgejoDoc,
		"supabase_url":       doc["supabase_url"],
		"komodo_webhook_url": doc["komodo_webhook_url"],
	}
	if strings.TrimSpace(s.cfg.Komodo.Webhook) == "" {
		return map[string]any{
			"ok": true, "executed": false,
			"message":         "KOMODO_WEBHOOK_URL não configurado. Estado do projeto atualizado.",
			"payload_preview": payload,
		}
	}
	result, err := s.agent.Trigger(ctx, s.cfg.Komodo.Webhook, payload)
	if err == nil && result.OK {
		return map[string]any{"ok": true, "executed": true, "message": "Komodo acionado.", "detail": result}
	}
	return map[string]any{"ok": false, "executed": false, "message": "Falha ao acionar Komodo.", "detail": result}
}

// ForgejoWebhook answers POST /webhook/forgejo/{slug}.
func (s *Service) ForgejoWebhook(ctx context.Context, slug string, headers http.Header, raw []byte) (int, any) {
	doc, exists, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	if !signatureOK(doc.GetString("forgejo_webhook_secret"), raw, headers) {
		return http.StatusForbidden, map[string]any{"ok": false, "error": "invalid_webhook_signature"}
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_webhook_json"}
	}
	event := firstNonEmpty(headers.Get("X-Forgejo-Event"), headers.Get("X-Gitea-Event"), "unknown")
	delivery := firstNonEmpty(headers.Get("X-Forgejo-Delivery"), headers.Get("X-Gitea-Delivery"))

	if _, err := s.store.Event("forgejo", slug, map[string]any{
		"headers":            map[string]any{"event": event, "delivery": delivery},
		"body":               truncate(string(raw), 5000),
		"time":               domain.Now(),
		"signature_verified": true,
	}); err != nil {
		s.log.WarnContext(ctx, "write webhook event failed", "project_slug", slug, "error", err)
	}
	s.recordActivity(ctx, slug, forgejoActivity(event, body, delivery))

	doc, _, _ = s.store.Load(slug)
	if doc == nil {
		doc = state.Doc{"project_slug": slug}
	}
	doc["last_forgejo_event_at"] = domain.Now()
	doc["last_forgejo_event"] = event
	doc["last_forgejo_delivery"] = delivery
	doc["last_forgejo_signature_verified"] = true
	if _, err := s.store.Save(slug, doc); err != nil {
		s.log.WarnContext(ctx, "save project failed", "project_slug", slug, "error", err)
	}

	isMainPush := event == "push" && str(body["ref"]) == "refs/heads/main"
	if isMainPush {
		after := str(body["after"])
		select {
		case s.pushSlots <- struct{}{}:
			go func() {
				defer func() { <-s.pushSlots }()
				s.runPushDeploy(context.WithoutCancel(ctx), slug, delivery, after, body)
			}()
			return http.StatusAccepted, map[string]any{
				"ok": true, "queued": true, "message": "Push validado; deploy automático enfileirado.",
			}
		default:
			s.log.WarnContext(ctx, "push queue saturated; deploy not queued", "project_slug", slug, "delivery", delivery)
			return http.StatusAccepted, map[string]any{
				"ok": true, "queued": false, "message": "Push validado; fila de deploy saturada.",
			}
		}
	}
	return http.StatusOK, map[string]any{"ok": true, "queued": false, "message": "Evento validado; nenhuma implantação necessária."}
}

// KomodoWebhook answers POST /webhook/komodo/{slug}.
func (s *Service) KomodoWebhook(ctx context.Context, slug string, query url.Values, headers http.Header, raw []byte) (int, any) {
	doc, exists, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	got := query.Get("token")
	if got == "" {
		got = headers.Get("X-CloudIF-Komodo-Token")
	}
	expected := doc.GetString("komodo_webhook_token")
	if expected == "" || !hmac.Equal([]byte(got), []byte(expected)) {
		return http.StatusForbidden, map[string]any{"ok": false, "error": "invalid_project_token"}
	}
	headerMap := map[string]any{}
	for key := range headers {
		headerMap[key] = headers.Get(key)
	}
	if _, err := s.store.Event("komodo", slug, map[string]any{
		"headers": headerMap, "body": truncate(string(raw), 5000), "time": domain.Now(),
	}); err != nil {
		s.log.WarnContext(ctx, "write webhook event failed", "project_slug", slug, "error", err)
	}
	doc["last_komodo_event_at"] = domain.Now()
	doc["komodo_runtime_status"] = "event-received"
	if _, err := s.store.Save(slug, doc); err != nil {
		s.log.WarnContext(ctx, "save project failed", "project_slug", slug, "error", err)
	}
	return http.StatusOK, map[string]any{"ok": true, "message": "Evento Komodo recebido."}
}

// runPushDeploy reproduces _cloudif_forgejo_push_worker: ensure, pull, deploy
// and then poll project status for up to 420 seconds.
func (s *Service) runPushDeploy(ctx context.Context, slug, delivery, after string, body map[string]any) {
	started := domain.Now()
	doc, _, _ := s.store.Load(slug)
	if doc == nil {
		doc = state.Doc{"project_slug": slug}
	}
	repoURL := firstNonEmpty(getString(mapOf(doc["forgejo"]), "url"), getString(doc, "repo_url"), getString(doc, "forgejo_expected"))
	payload := map[string]any{
		"project_slug": slug,
		"project":      slug,
		"slug":         slug,
		"tenant":       getString(doc, "tenant"),
		"name":         firstNonEmpty(getString(doc, "name"), slug),
		"repo_url":     repoURL,
		"actor":        "forgejo-webhook",
		"source":       "forgejo-push",
		"commit":       after,
	}
	call := func(path string, timeout time.Duration) komodo.Result {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		result, err := s.agent.Call(callCtx, path, payload)
		if err != nil {
			return komodo.Result{OK: false, Status: 0, Data: result.Data, Error: err.Error()}
		}
		return result
	}
	ensure := call("/komodo/project/ensure", 90*time.Second)
	pull := komodo.Result{OK: false, Data: map[string]any{"skipped": true}}
	deploy := komodo.Result{OK: false, Data: map[string]any{"skipped": true}}
	if ensure.OK {
		pull = call("/komodo/stack/pull", 90*time.Second)
		if pull.OK {
			deploy = call("/komodo/stack/deploy", 90*time.Second)
		}
	}
	final := map[string]any{}
	ready := false
	deadline := time.Now().Add(420 * time.Second)
	for deploy.OK && time.Now().Before(deadline) {
		status := call("/komodo/project/status", 30*time.Second)
		if status.OK {
			final = mapOf(status.Data)
		}
		runtime := mapOf(final["runtime"])
		stack := mapOf(final["stack"])
		deployed := str(stack["deployed_hash"])
		latest := str(stack["latest_hash"])
		short := after
		if len(short) > 7 {
			short = short[:7]
		}
		hashOK := after == "" || deployed == short || latest == short
		if str(final["deploy_status"]) == "completed" && runtime["running"] == true && hashOK {
			ready = true
			break
		}
		select {
		case <-ctx.Done():
			deploy.OK = false
			ready = false
			deadline = time.Now()
		case <-time.After(5 * time.Second):
		}
	}
	result := map[string]any{
		"ok":           ensure.OK && pull.OK && deploy.OK && ready,
		"delivery":     delivery,
		"project_slug": slug,
		"commit":       after,
		"started_at":   started,
		"finished_at":  domain.Now(),
		"ensure":       ensure,
		"pull":         pull,
		"deploy":       deploy,
		"final":        final,
	}
	if _, err := s.store.Event("automation", slug, result); err != nil {
		s.log.WarnContext(ctx, "write automation event failed", "project_slug", slug, "error", err)
	}
	s.recordActivity(ctx, slug, map[string]any{
		"ts": domain.Now(), "source": "deploy", "event": "forgejo-main-deploy",
		"actor": forgejoActor(body), "commit": truncate(after, 64),
		"summary":  "Deploy automático do push em main",
		"result":   resultWord(hasBool(result["ok"], false)),
		"delivery": truncate(delivery, 128),
	})
	doc, _, _ = s.store.Load(slug)
	if doc == nil {
		doc = state.Doc{"project_slug": slug}
	}
	doc["last_forgejo_automation_at"] = domain.Now()
	doc["last_forgejo_automation_ok"] = hasBool(result["ok"], false)
	doc["last_forgejo_automation_commit"] = after
	doc["last_forgejo_automation_delivery"] = delivery
	doc["last_forgejo_automation_status"] = "failed"
	if hasBool(result["ok"], false) {
		doc["last_forgejo_automation_status"] = "completed"
	}
	if _, err := s.store.Save(slug, doc); err != nil {
		s.log.WarnContext(ctx, "save project failed", "project_slug", slug, "error", err)
	}
}

func (s *Service) recordActivity(ctx context.Context, slug string, entry map[string]any) {
	doc, _, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if doc == nil {
		doc = state.Doc{"project_slug": slug}
	}
	items := make([]any, 0, len(doc.GetSlice("activity"))+1)
	for _, item := range doc.GetSlice("activity") {
		if _, ok := item.(map[string]any); ok {
			items = append(items, item)
		}
	}
	clean := map[string]any{}
	for key, value := range entry {
		if value != nil && value != "" {
			clean[key] = value
		}
	}
	items = append(items, clean)
	if len(items) > domain.MaxActivity {
		items = items[len(items)-domain.MaxActivity:]
	}
	doc["activity"] = items
	doc["last_activity_at"] = firstNonEmpty(str(entry["ts"]), domain.Now())
	if actor := str(entry["actor"]); actor != "" {
		doc["last_forgejo_actor"] = actor
	}
	if _, err := s.store.Save(slug, doc); err != nil {
		s.log.WarnContext(ctx, "save project failed", "project_slug", slug, "error", err)
	}
}

func signatureOK(secret string, raw []byte, headers http.Header) bool {
	if secret == "" {
		return false
	}
	expectedSHA256 := hmac.New(sha256.New, []byte(secret))
	expectedSHA256.Write(raw)
	expected256 := hex.EncodeToString(expectedSHA256.Sum(nil))
	expectedSHA1 := hmac.New(sha1.New, []byte(secret))
	expectedSHA1.Write(raw)
	expected1 := hex.EncodeToString(expectedSHA1.Sum(nil))

	for _, name := range []string{"X-Forgejo-Signature", "X-Gitea-Signature", "X-Hub-Signature-256", "X-Hub-Signature"} {
		value := strings.TrimSpace(headers.Get(name))
		if value == "" {
			continue
		}
		expected := expected256
		if strings.HasPrefix(value, "sha256=") {
			value = strings.TrimPrefix(value, "sha256=")
		} else if strings.HasPrefix(value, "sha1=") {
			value = strings.TrimPrefix(value, "sha1=")
			expected = expected1
		}
		if hmac.Equal([]byte(value), []byte(expected)) {
			return true
		}
	}
	return false
}

func forgejoActor(body map[string]any) string {
	for _, key := range []string{"sender", "pusher", "user"} {
		if user, ok := body[key].(map[string]any); ok {
			actor := strings.ToLower(firstNonEmpty(str(user["login"]), str(user["username"])))
			if actor != "" {
				return truncate(actor, 128)
			}
		}
	}
	return ""
}

func forgejoActivity(event string, body map[string]any, delivery string) map[string]any {
	entry := map[string]any{
		"ts": domain.Now(), "source": "forgejo", "event": truncate(event, 64),
		"actor": forgejoActor(body), "delivery": truncate(delivery, 128),
	}
	switch event {
	case "push":
		head := mapOf(body["head_commit"])
		message := strings.Split(str(head["message"]), "\n")[0]
		entry["ref"] = truncate(str(body["ref"]), 180)
		entry["commit"] = truncate(str(body["after"]), 64)
		entry["summary"] = truncate(message, 240)
	case "pull_request":
		pr := mapOf(body["pull_request"])
		entry["action"] = truncate(str(body["action"]), 48)
		entry["number"] = pr["number"]
		entry["summary"] = truncate(str(pr["title"]), 240)
	case "release":
		release := mapOf(body["release"])
		entry["action"] = truncate(str(body["action"]), 48)
		entry["version"] = truncate(firstNonEmpty(str(release["tag_name"]), str(release["name"])), 120)
		entry["summary"] = truncate(firstNonEmpty(str(release["name"]), str(release["tag_name"])), 240)
	}
	return entry
}

func resultWord(ok bool) string {
	if ok {
		return "success"
	}
	return "error"
}

func upstreamDetail(status int, body any, err error) map[string]any {
	out := map[string]any{"ok": err == nil && status >= 200 && status < 300, "status": status}
	if err == nil {
		if body == nil {
			body = map[string]any{}
		}
		out["data"] = body
	} else {
		out["data"] = map[string]any{}
		out["error"] = err.Error()
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func truncate(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit])
}
