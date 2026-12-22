package contract

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Limits and patterns copied verbatim from the reference implementation.
const (
	MaxBodyBytes = 2 * 1024 * 1024
	MaxServices  = 16
)

var (
	DeploymentPattern     = regexp.MustCompile(`^dep_[a-f0-9]{24}$`)
	BuildPattern          = regexp.MustCompile(`^build_[a-f0-9]{24}$`)
	SlugPattern           = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	ServicePattern        = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	ImagePattern          = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	SHA256Pattern         = regexp.MustCompile(`^[a-f0-9]{64}$`)
	EnvNamePattern        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	RuntimeEnvNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)
	ComposeSnapshotPat    = regexp.MustCompile(`^snap_[a-f0-9]{24}$`)
	CommitPattern         = regexp.MustCompile(`^[a-f0-9]{40,64}$`)
	DatabaseNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	DatabaseUserPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,62}$`)
	BackendPattern        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,126}$`)
)

// Environments accepted by the executor.
var Environments = map[string]bool{"homologation": true, "production": true}

// MongoVariableKeys is the exact binding set required for a managed MongoDB.
var MongoVariableKeys = map[string]bool{
	"host": true, "port": true, "database": true, "username": true, "password": true,
}

// Application is one service image in a classic deployment.
type Application struct {
	Service           string
	ImageID           string
	ApplicationDigest string
	Port              int
	Healthcheck       string
}

// Route is a publication route.
type Route struct {
	// The JSON names are the wire contract: the reference serialises routes as
	// camelCase, and both the deploy response and the stored services/routes
	// blobs are read back with those keys (publication bridges included).
	PathPrefix  string `json:"pathPrefix"`
	Service     string `json:"service"`
	StripPrefix bool   `json:"stripPrefix"`
}

// Dependency is an approved managed dependency (only mongodb today).
type Dependency struct {
	Kind        string
	Name        string
	Service     string
	Database    string
	Username    string
	VariableMap map[string]string
	Persistent  bool
}

// Request is the normalised deployment payload.
type Request struct {
	DeploymentID         string
	ProjectSlug          string
	Environment          string
	BuildJobID           string
	DeploymentPlanDigest string
	BuildPlanDigest      string
	ConfigRevision       int
	ConfigDigest         string
	ToolchainDigest      string
	ArchiveSHA256        string
	VariablesDigest      string
	Applications         []Application
	Routes               []Route
	Dependencies         []Dependency
	Variables            map[string]map[string]string
}

var normalizeRequired = []string{
	"deployment_id", "project_slug", "environment", "build_job_id",
	"deployment_plan_digest", "build_plan_digest", "config_revision",
	"config_digest", "toolchain_digest", "archive_sha256", "applications",
	"routes", "variables", "variables_digest",
}

// NormalizePayload mirrors normalize_payload(): presence checks, identity
// regexes, per-application rules, route normalisation, variables digest and
// managed dependencies.
func NormalizePayload(payload map[string]any) (Request, error) {
	var request Request
	if payload == nil {
		return request, BadRequest("invalid_request", "A solicitação deve ser um objeto.", nil)
	}
	missing := make([]string, 0)
	for _, key := range normalizeRequired {
		if _, ok := payload[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return request, BadRequest("required_field_missing", "Campos obrigatórios estão ausentes.", map[string]any{"missing": missing})
	}

	request.DeploymentID = PyStr(payload["deployment_id"])
	request.ProjectSlug = PyStr(payload["project_slug"])
	request.Environment = PyStr(payload["environment"])
	request.BuildJobID = PyStr(payload["build_job_id"])
	request.DeploymentPlanDigest = strings.ToLower(PyStr(payload["deployment_plan_digest"]))
	request.BuildPlanDigest = strings.ToLower(PyStr(payload["build_plan_digest"]))
	revision, _ := AsInt(payload["config_revision"])
	request.ConfigRevision = revision
	request.ConfigDigest = strings.ToLower(PyStr(payload["config_digest"]))
	request.ToolchainDigest = strings.ToLower(PyStr(payload["toolchain_digest"]))
	request.ArchiveSHA256 = strings.ToLower(PyStr(payload["archive_sha256"]))
	request.VariablesDigest = strings.ToLower(PyStr(payload["variables_digest"]))

	if !DeploymentPattern.MatchString(request.DeploymentID) {
		return request, BadRequest("invalid_deployment_id", "deployment_id é inválido.", nil)
	}
	if !SlugPattern.MatchString(request.ProjectSlug) {
		return request, BadRequest("invalid_project_slug", "project_slug é inválido.", nil)
	}
	if !Environments[request.Environment] {
		return request, BadRequest("invalid_environment", "environment deve ser homologation ou production.", nil)
	}
	if !BuildPattern.MatchString(request.BuildJobID) {
		return request, BadRequest("invalid_build_job_id", "build_job_id é inválido.", nil)
	}
	digests := []struct {
		name  string
		value string
	}{
		{"deployment_plan_digest", request.DeploymentPlanDigest},
		{"build_plan_digest", request.BuildPlanDigest},
		{"config_digest", request.ConfigDigest},
		{"toolchain_digest", request.ToolchainDigest},
		{"archive_sha256", request.ArchiveSHA256},
		{"variables_digest", request.VariablesDigest},
	}
	for _, digest := range digests {
		if !SHA256Pattern.MatchString(digest.value) {
			return request, BadRequest("invalid_digest", digest.name+" é inválido.", nil)
		}
	}
	if request.ConfigRevision < 1 {
		return request, Unprocessable("configuration_required", "O deploy exige uma revisão aprovada.", nil)
	}

	applications, ok := payload["applications"].([]any)
	if !ok || len(applications) < 1 || len(applications) > MaxServices {
		return request, Unprocessable("invalid_applications", "applications deve conter entre 1 e 16 serviços.", nil)
	}
	names := map[string]bool{}
	for index, raw := range applications {
		item, ok := raw.(map[string]any)
		if !ok {
			return request, Unprocessable("invalid_application", "Cada aplicação deve ser um objeto.", map[string]any{"index": index})
		}
		app := Application{
			Service:           PyStr(item["service"]),
			ImageID:           PyStr(item["image_id"]),
			ApplicationDigest: strings.ToLower(PyStr(item["application_digest"])),
			Healthcheck:       PyStrDefault(item["healthcheck"], "/"),
		}
		port, _ := AsInt(item["port"])
		app.Port = port
		if !ServicePattern.MatchString(app.Service) || names[app.Service] {
			return request, Unprocessable("invalid_service_name", "Nome de serviço inválido ou duplicado.", map[string]any{"index": index})
		}
		names[app.Service] = true
		if !ImagePattern.MatchString(app.ImageID) {
			return request, Unprocessable("invalid_image_id", "O deploy aceita somente imageId sha256.", map[string]any{"service": app.Service})
		}
		if !SHA256Pattern.MatchString(app.ApplicationDigest) {
			return request, Unprocessable("invalid_application_digest", "application_digest é inválido.", map[string]any{"service": app.Service})
		}
		if app.Port < 1024 || app.Port > 65535 {
			return request, Unprocessable("invalid_container_port", "A porta interna deve estar entre 1024 e 65535.", map[string]any{"service": app.Service})
		}
		if !strings.HasPrefix(app.Healthcheck, "/") || strings.Contains(app.Healthcheck, "..") || len(app.Healthcheck) > 256 {
			return request, Unprocessable("invalid_healthcheck", "healthcheck deve ser um caminho HTTP relativo.", map[string]any{"service": app.Service})
		}
		request.Applications = append(request.Applications, app)
	}

	routes, ok := payload["routes"].([]any)
	if !ok || len(routes) == 0 {
		return request, Unprocessable("routes_required", "O deploy exige ao menos uma rota.", nil)
	}
	normalizedRoutes := make([]Route, 0, len(routes))
	for index, raw := range routes {
		route, err := NormalizeRoute(raw, index, names)
		if err != nil {
			return request, err
		}
		normalizedRoutes = append(normalizedRoutes, route)
	}
	prefixes := make([]string, 0, len(normalizedRoutes))
	seenPrefixes := map[string]bool{}
	for _, route := range normalizedRoutes {
		prefixes = append(prefixes, route.PathPrefix)
		seenPrefixes[route.PathPrefix] = true
	}
	if len(prefixes) != len(seenPrefixes) || !seenPrefixes["/"] {
		return request, Unprocessable("invalid_routes", "Rotas duplicadas ou sem rota raiz.", nil)
	}
	sort.SliceStable(normalizedRoutes, func(i, j int) bool {
		return len(normalizedRoutes[i].PathPrefix) > len(normalizedRoutes[j].PathPrefix)
	})
	request.Routes = normalizedRoutes

	rawVariables, ok := payload["variables"].(map[string]any)
	if !ok {
		return request, Unprocessable("invalid_variables", "variables deve ser um objeto por serviço.", nil)
	}
	calculated, err := SHA256Hex(rawVariables)
	if err != nil {
		return request, InternalFailure()
	}
	if !hmac.Equal([]byte(calculated), []byte(request.VariablesDigest)) {
		return request, Conflict("variables_digest_mismatch", "As variáveis mudaram após a aprovação.", nil)
	}
	variables, err := NormalizeVariables(rawVariables, names)
	if err != nil {
		return request, err
	}
	request.Variables = variables
	dependencies, err := NormalizeDependencies(payload["dependencies"], names, variables)
	if err != nil {
		return request, err
	}
	request.Dependencies = dependencies
	return request, nil
}

// NormalizeRoute mirrors normalize_route().
func NormalizeRoute(raw any, index int, services map[string]bool) (Route, error) {
	item, ok := raw.(map[string]any)
	if !ok {
		return Route{}, Unprocessable("invalid_route", "Cada rota deve ser um objeto.", map[string]any{"index": index})
	}
	prefix := strings.TrimSpace(PyStr(item["pathPrefix"]))
	service := strings.TrimSpace(PyStr(item["service"]))
	strip, _ := item["stripPrefix"].(bool)
	if !strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "..") || strings.Contains(prefix, "//") || len(prefix) > 128 {
		return Route{}, Unprocessable("invalid_route_prefix", "A rota deve começar com / e não pode conter .. ou //.", map[string]any{"index": index})
	}
	if len(prefix) > 1 {
		prefix = strings.TrimRight(prefix, "/")
	}
	if !services[service] {
		return Route{}, Unprocessable("route_service_not_found", "A rota aponta para serviço inexistente.", map[string]any{"index": index, "service": service})
	}
	return Route{PathPrefix: prefix, Service: service, StripPrefix: strip}, nil
}

// NormalizeVariables mirrors normalize_variables(): the empty key "" carries
// globals, service entries override them, and each service keeps at most 128
// effective variables.
func NormalizeVariables(raw map[string]any, services map[string]bool) (map[string]map[string]string, error) {
	result := map[string]map[string]string{}
	global := map[string]string{}
	for rawService, rawValues := range raw {
		service := rawService
		values, ok := rawValues.(map[string]any)
		if (service != "" && !services[service]) || !ok {
			return nil, Unprocessable("invalid_service_variables", "Variáveis apontam para serviço inexistente.", map[string]any{"service": service})
		}
		if len(values) > 128 {
			return nil, Unprocessable("variable_limit_exceeded", "Cada escopo aceita até 128 variáveis.", nil)
		}
		normalized := map[string]string{}
		for name, item := range values {
			if !EnvNamePattern.MatchString(name) {
				return nil, Unprocessable("invalid_variable_name", "Nome de variável inválido.", map[string]any{"service": service, "name": name})
			}
			text := PyStr(item)
			if len(text) > 16384 || strings.ContainsRune(text, 0) || strings.ContainsAny(text, "\n\r") {
				return nil, Unprocessable("invalid_variable_value", "Valor de variável incompatível.", map[string]any{"service": service, "name": name})
			}
			normalized[name] = text
		}
		if service == "" {
			global = normalized
		} else {
			result[service] = normalized
		}
	}
	for service := range services {
		merged := map[string]string{}
		for key, value := range global {
			merged[key] = value
		}
		for key, value := range result[service] {
			merged[key] = value
		}
		if len(merged) > 128 {
			return nil, Unprocessable("variable_limit_exceeded", "Cada serviço aceita até 128 variáveis efetivas.", map[string]any{"service": service})
		}
		result[service] = merged
	}
	return result, nil
}

// NormalizeDependencies mirrors normalize_dependencies().
func NormalizeDependencies(raw any, services map[string]bool, variables map[string]map[string]string) ([]Dependency, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok || len(items) > 8 {
		return nil, Unprocessable("invalid_dependencies", "dependencies deve conter até oito dependências.", nil)
	}
	required := []string{"kind", "name", "service", "database", "username", "variableMap", "persistent"}
	requiredSet := map[string]bool{}
	for _, key := range required {
		requiredSet[key] = true
	}
	result := []Dependency{}
	names := map[string]bool{}
	for index, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			return nil, Unprocessable("invalid_dependency", "Dependência gerenciada inválida.", map[string]any{"index": index})
		}
		if len(item) != len(requiredSet) {
			return nil, Unprocessable("invalid_dependency", "Dependência gerenciada contém campos ausentes ou não reconhecidos.", map[string]any{"index": index})
		}
		for key := range item {
			if !requiredSet[key] {
				return nil, Unprocessable("invalid_dependency", "Dependência gerenciada contém campos ausentes ou não reconhecidos.", map[string]any{"index": index})
			}
		}
		kind := PyStr(item["kind"])
		name := PyStr(item["name"])
		service := PyStr(item["service"])
		database := PyStr(item["database"])
		username := PyStr(item["username"])
		persistent, _ := item["persistent"].(bool)
		if kind != "mongodb" {
			return nil, Unprocessable("dependency_kind_not_approved", "Somente dependências homologadas podem entrar no deploy.", map[string]any{"kind": kind})
		}
		if !persistent {
			return nil, Conflict("dependency_must_be_persistent", "Dependência de homologação/publicação deve ser persistente.", map[string]any{"name": name})
		}
		if !ServicePattern.MatchString(name) || services[name] || names[name] {
			return nil, Unprocessable("invalid_dependency_name", "Nome de dependência inválido ou colide com serviço.", map[string]any{"name": name})
		}
		if !services[service] {
			return nil, Unprocessable("dependency_service_not_found", "A dependência aponta para serviço inexistente.", map[string]any{"service": service})
		}
		if !DatabaseNamePattern.MatchString(database) {
			return nil, Unprocessable("invalid_dependency_database", "Nome de banco gerenciado inválido.", nil)
		}
		if !DatabaseUserPattern.MatchString(username) {
			return nil, Unprocessable("invalid_dependency_username", "Usuário de banco gerenciado inválido.", nil)
		}
		mapping, ok := item["variableMap"].(map[string]any)
		if !ok || len(mapping) != len(MongoVariableKeys) {
			return nil, Unprocessable("invalid_dependency_variable_map", "O binding MongoDB exige host, port, database, username e password.", nil)
		}
		normalizedMap := map[string]string{}
		seen := map[string]bool{}
		for role, rawValue := range mapping {
			if !MongoVariableKeys[role] {
				return nil, Unprocessable("invalid_dependency_variable_map", "O binding MongoDB exige host, port, database, username e password.", nil)
			}
			variable := PyStr(rawValue)
			if !EnvNamePattern.MatchString(variable) || seen[variable] {
				return nil, Unprocessable("invalid_dependency_variable_name", "Bindings MongoDB possuem nomes inválidos ou duplicados.", nil)
			}
			seen[variable] = true
			normalizedMap[role] = variable
		}
		if len(normalizedMap) != 5 {
			return nil, Unprocessable("invalid_dependency_variable_map", "O binding MongoDB exige host, port, database, username e password.", nil)
		}
		target := variables[service]
		passwordName := normalizedMap["password"]
		if strings.TrimSpace(target[passwordName]) == "" {
			return nil, Conflict("dependency_password_missing", "A senha da dependência deve vir de secretRef resolvida.", map[string]any{"name": name, "variable": passwordName})
		}
		collisions := make([]string, 0)
		for _, role := range []string{"host", "port", "database", "username"} {
			if _, exists := target[normalizedMap[role]]; exists {
				collisions = append(collisions, normalizedMap[role])
			}
		}
		if len(collisions) > 0 {
			sort.Strings(collisions)
			return nil, Conflict("dependency_variable_collision", "Bindings gerados da dependência colidem com variáveis aprovadas.", map[string]any{"name": name, "variables": collisions})
		}
		names[name] = true
		result = append(result, Dependency{
			Kind: "mongodb", Name: name, Service: service, Database: database,
			Username: username, VariableMap: normalizedMap, Persistent: true,
		})
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// PyStr reproduces Python's `str(value or ”)` for JSON scalars.
func PyStr(value any) string {
	if value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case json.Number:
		return string(typed)
	case float64:
		return formatFloat(typed)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		return fmt.Sprint(typed)
	}
}

// PyStrDefault is PyStr with a fallback for nil/empty values.
func PyStrDefault(value any, fallback string) string {
	if value == nil {
		return fallback
	}
	if text := PyStr(value); text != "" {
		return text
	}
	return fallback
}

// AsInt reproduces Python's int(value or 0) for the scalar shapes seen on the
// wire (JSON number or decimal string). ok is false when the value cannot be
// interpreted; callers treat that as zero like the reference implementation.
func AsInt(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number:
		parsed, err := strconv.ParseInt(string(typed), 10, 64)
		if err != nil {
			asFloat, ferr := strconv.ParseFloat(string(typed), 64)
			if ferr != nil {
				return 0, false
			}
			return int(asFloat), true
		}
		return int(parsed), true
	case float64:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, false
		}
		parsed, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	case bool:
		if typed {
			return 1, true
		}
		return 0, true
	default:
		return 0, false
	}
}

// AsBool mirrors Python truthiness for the shapes used by the payload.
func AsBool(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case json.Number:
		return typed != "0"
	case float64:
		return typed != 0
	default:
		return true
	}
}

// DigestOf is a convenience wrapper that returns "" when canonical encoding
// fails; callers only hash structures they built themselves.
func DigestOf(value any) string {
	digest, err := SHA256Hex(value)
	if err != nil {
		return ""
	}
	return digest
}

// DigestMatches compares a lowercase hex digest with constant time semantics.
func DigestMatches(expected, actual string) bool {
	return hmac.Equal([]byte(strings.ToLower(expected)), []byte(strings.ToLower(actual)))
}

// HexDigest is exposed for tests that build fixture digests.
func HexDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
