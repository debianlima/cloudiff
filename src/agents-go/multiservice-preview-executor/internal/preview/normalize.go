package preview

import (
	"encoding/json"
	"math"
	"sort"
	"strings"

	"cloudiff.local/agents/multiservice-preview-executor/internal/contract"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

// Application is one normalized service request.
type Application struct {
	Service           string
	ImageID           string
	ApplicationDigest string
	Port              int
	Healthcheck       string
}

// Request is the normalized /v1/previews payload.
type Request struct {
	PreviewID      string
	ProjectSlug    string
	BuildJobID     string
	PlanDigest     string
	ConfigRevision int
	ArchiveSHA256  string
	Applications   []Application
	Routes         []state.Route
	TTLSeconds     int
}

var requiredFields = []string{
	"preview_id",
	"project_slug",
	"build_job_id",
	"plan_digest",
	"config_revision",
	"archive_sha256",
	"applications",
	"routes",
	"ttl_seconds",
}

// Normalize validates and normalizes a decoded JSON payload. Validation
// follows the reference executor field by field, including error codes and
// messages, so brokers observe the same contract.
func Normalize(payload any) (*Request, *contract.Error) {
	object, ok := payload.(map[string]any)
	if !ok {
		return nil, contract.BadRequest("invalid_request", "A solicitação deve ser um objeto.")
	}
	var missing []string
	for _, field := range requiredFields {
		if _, ok := object[field]; !ok {
			missing = append(missing, field)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, contract.NewError("required_field_missing", "Campos obrigatórios estão ausentes.", 400, map[string]any{"missing": missing})
	}

	previewID := stringField(object, "preview_id")
	slug := stringField(object, "project_slug")
	jobID := stringField(object, "build_job_id")
	planDigest := strings.ToLower(stringField(object, "plan_digest"))
	archive := strings.ToLower(stringField(object, "archive_sha256"))
	revision, revisionOK := intField(object, "config_revision")
	ttl, ttlOK := intField(object, "ttl_seconds")

	if !contract.PreviewID.MatchString(previewID) {
		return nil, contract.BadRequest("invalid_preview_id", "preview_id é inválido.")
	}
	if !contract.ProjectSlug.MatchString(slug) {
		return nil, contract.BadRequest("invalid_project_slug", "project_slug é inválido.")
	}
	if !contract.BuildJobID.MatchString(jobID) {
		return nil, contract.BadRequest("invalid_build_job_id", "build_job_id é inválido.")
	}
	if !contract.SHA256.MatchString(planDigest) || !contract.SHA256.MatchString(archive) {
		return nil, contract.BadRequest("invalid_digest", "plan_digest ou archive_sha256 é inválido.")
	}
	if !revisionOK {
		return nil, contract.BadRequest("invalid_config_revision", "config_revision é inválido.")
	}
	if revision < 1 {
		return nil, contract.Unprocessable("configuration_required", "O preview exige uma revisão de configuração aprovada.")
	}
	if !ttlOK {
		return nil, contract.BadRequest("invalid_ttl", "ttl_seconds deve estar entre 300 e 7200.")
	}
	if ttl < contract.MinTTLSeconds || ttl > contract.MaxTTLSeconds {
		return nil, contract.BadRequest("invalid_ttl", "ttl_seconds deve estar entre 300 e 7200.")
	}

	rawApplications, ok := object["applications"].([]any)
	if !ok || len(rawApplications) < 1 || len(rawApplications) > contract.MaxServices {
		return nil, contract.Unprocessable("invalid_applications", "applications deve conter entre 1 e 16 serviços.")
	}
	applications := make([]Application, 0, len(rawApplications))
	names := map[string]struct{}{}
	for index, raw := range rawApplications {
		item, ok := raw.(map[string]any)
		if !ok {
			return nil, contract.NewError("invalid_application", "Cada aplicação deve ser um objeto.", 422, map[string]any{"index": index})
		}
		name := stringField(item, "service")
		image := stringField(item, "image_id")
		digest := strings.ToLower(stringField(item, "application_digest"))
		port, portOK := intField(item, "port")
		health := stringFieldDefault(item, "healthcheck", "/")
		if _, duplicate := names[name]; !contract.ServiceName.MatchString(name) || duplicate {
			return nil, contract.NewError("invalid_service_name", "Nome de serviço inválido ou duplicado.", 422, map[string]any{"index": index})
		}
		names[name] = struct{}{}
		if !contract.ImageID.MatchString(image) {
			return nil, contract.NewError("invalid_image_id", "O preview aceita somente imageId sha256.", 422, map[string]any{"service": name})
		}
		if !contract.SHA256.MatchString(digest) {
			return nil, contract.NewError("invalid_application_digest", "application_digest é inválido.", 422, map[string]any{"service": name})
		}
		if !portOK || port < 1024 || port > 65535 {
			return nil, contract.NewError("invalid_container_port", "A porta interna deve estar entre 1024 e 65535.", 422, map[string]any{"service": name})
		}
		if !strings.HasPrefix(health, "/") || strings.Contains(health, "..") || len(health) > 256 {
			return nil, contract.NewError("invalid_healthcheck", "healthcheck deve ser um caminho HTTP relativo.", 422, map[string]any{"service": name})
		}
		applications = append(applications, Application{
			Service:           name,
			ImageID:           image,
			ApplicationDigest: digest,
			Port:              port,
			Healthcheck:       health,
		})
	}

	rawRoutes, ok := object["routes"].([]any)
	if !ok || len(rawRoutes) == 0 {
		return nil, contract.Unprocessable("routes_required", "O preview exige ao menos uma rota.")
	}
	routes := make([]state.Route, 0, len(rawRoutes))
	prefixes := map[string]struct{}{}
	for index, raw := range rawRoutes {
		item, ok := raw.(map[string]any)
		if !ok {
			return nil, contract.NewError("invalid_route", "Cada rota deve ser um objeto.", 422, map[string]any{"index": index})
		}
		prefix := strings.TrimSpace(stringField(item, "pathPrefix"))
		service := strings.TrimSpace(stringField(item, "service"))
		strip := truthy(item["stripPrefix"])
		if !strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "//") || strings.Contains(prefix, "..") || len(prefix) > 128 {
			return nil, contract.NewError("invalid_route_prefix", "A rota deve começar com / e não pode conter .. ou //.", 422, map[string]any{"index": index})
		}
		if len(prefix) > 1 {
			prefix = strings.TrimRight(prefix, "/")
		}
		if _, ok := names[service]; !ok {
			return nil, contract.NewError("route_service_not_found", "A rota aponta para serviço inexistente.", 422, map[string]any{"index": index, "service": service})
		}
		if _, duplicate := prefixes[prefix]; duplicate {
			return nil, contract.Unprocessable("duplicate_route", "Rotas duplicadas não são permitidas.")
		}
		prefixes[prefix] = struct{}{}
		routes = append(routes, state.Route{PathPrefix: prefix, Service: service, StripPrefix: strip})
	}
	if _, ok := prefixes["/"]; !ok {
		return nil, contract.Unprocessable("root_route_required", "Uma rota raiz / é obrigatória.")
	}
	sort.SliceStable(routes, func(i, j int) bool {
		return len(routes[i].PathPrefix) > len(routes[j].PathPrefix)
	})

	return &Request{
		PreviewID:      previewID,
		ProjectSlug:    slug,
		BuildJobID:     jobID,
		PlanDigest:     planDigest,
		ConfigRevision: revision,
		ArchiveSHA256:  archive,
		Applications:   applications,
		Routes:         routes,
		TTLSeconds:     ttl,
	}, nil
}

func stringField(object map[string]any, key string) string {
	value, _ := object[key].(string)
	return value
}

func stringFieldDefault(object map[string]any, key, fallback string) string {
	value, ok := object[key].(string)
	if !ok || value == "" {
		return fallback
	}
	return value
}

// intField accepts JSON integers and numeric strings, matching the reference
// executor's int(value or 0) coercion for the shapes brokers actually send.
func intField(object map[string]any, key string) (int, bool) {
	value, ok := object[key]
	if !ok || value == nil {
		return 0, false
	}
	switch typed := value.(type) {
	case json.Number:
		n, err := typed.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case string:
		typed = strings.TrimSpace(typed)
		if typed == "" {
			return 0, false
		}
		n, err := json.Number(typed).Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case float64:
		// CONTRACT §9.7: fractional numbers are rejected instead of being
		// truncated the way Python int() would. JSON decoding goes through
		// json.Number, so this guards programmatic callers only.
		if typed != math.Trunc(typed) {
			return 0, false
		}
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	default:
		return 0, false
	}
}

func truthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case json.Number:
		return typed.String() != "0"
	case float64:
		return typed != 0
	default:
		return false
	}
}
