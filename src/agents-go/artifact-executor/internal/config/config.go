// Package config loads the executor configuration from the environment. It
// contains no secrets and never writes them anywhere.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cloudiff/artifact-executor/internal/artifact"
)

var pinnedImageRe = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)

const defaultSitesJSON = `{
  "atalhos-cloudif-iff1860746": "/etc/komodo/stacks/cloudif-atalhos-cloudif-iff1860746/site",
  "primeiros-passos-cloudif-iff1860746": "/etc/komodo/stacks/cloudif-primeiros-passos-cloudif-iff1860746/site",
  "validacao-botao-cloudif-iff1860746": "/etc/komodo/stacks/cloudif-validacao-botao-cloudif-iff1860746/site"
}`

// DefaultStateRoot is the directory that holds the Go evidence files. It is
// shared with cmd/state-migrate so the migration always targets the same path
// the server reads at start-up.
const DefaultStateRoot = "/var/lib/cloudif/artifact-executor"

// Load resolves the configuration, applying the documented defaults. Invalid
// numeric values are rejected instead of silently falling back to a default,
// so a typo cannot start production on an unintended port or timeout.
func Load() (artifact.Options, error) {
	port, err := envInt("CLOUDIF_ARTIFACT_EXECUTOR_PORT", 18216)
	if err != nil {
		return artifact.Options{}, err
	}
	fetchAttempts, err := envInt("CLOUDIF_ARTIFACT_EXECUTOR_FETCH_ATTEMPTS", 2)
	if err != nil {
		return artifact.Options{}, err
	}
	maxBodyBytes, err := envInt("CLOUDIF_ARTIFACT_EXECUTOR_MAX_BODY_BYTES", 1024*1024)
	if err != nil {
		return artifact.Options{}, err
	}
	maxConcurrent, err := envInt("CLOUDIF_ARTIFACT_EXECUTOR_MAX_CONCURRENT_BUILDS", 0)
	if err != nil {
		return artifact.Options{}, err
	}
	requestTimeout, err := envInt("CLOUDIF_ARTIFACT_EXECUTOR_REQUEST_TIMEOUT_SECONDS", 1800)
	if err != nil {
		return artifact.Options{}, err
	}
	shutdownTimeout, err := envInt("CLOUDIF_ARTIFACT_EXECUTOR_SHUTDOWN_TIMEOUT_SECONDS", 30)
	if err != nil {
		return artifact.Options{}, err
	}
	options := artifact.Options{
		Bind:                envString("CLOUDIF_ARTIFACT_EXECUTOR_BIND", "10.62.91.2"),
		Port:                port,
		Token:               strings.TrimSpace(os.Getenv("CLOUDIF_ARTIFACT_EXECUTOR_TOKEN")),
		ClassicToken:        strings.TrimSpace(os.Getenv("CLOUDIFF_ARTIFACT_CLASSIC_TOKEN")),
		StaticPolicyBase:    envString("CLOUDIF_STATIC_BASE_IMAGE", artifact.StaticPolicyBase),
		Node24Builder:       envString("CLOUDIF_NODE24_BUILDER_IMAGE", ""),
		Node24Runtime:       envString("CLOUDIF_NODE24_RUNTIME_IMAGE", ""),
		SyftImage:           strings.TrimSpace(os.Getenv("SYFT_IMAGE")),
		TrivyImage:          strings.TrimSpace(os.Getenv("TRIVY_IMAGE")),
		ScanEnvFile:         envString("CLOUDIF_SCANNER_ENV", "/srv/cloudif/scanners/images.env"),
		TrivyCache:          envString("CLOUDIF_TRIVY_CACHE", "/srv/cloudif/scanners/trivy-cache"),
		ArtifactRoot:        envString("CLOUDIF_ARTIFACT_ROOT", "/srv/cloudif/artifacts"),
		MultiserviceRoot:    envString("CLOUDIF_MULTISERVICE_ARTIFACT_ROOT", "/srv/cloudif/artifacts/multiservice"),
		StateRoot:           envString("CLOUDIF_ARTIFACT_EXECUTOR_STATE", DefaultStateRoot),
		ToolchainCatalog:    envString("CLOUDIF_TOOLCHAIN_CATALOG", "/etc/cloudif/toolchain-catalog-v2.json"),
		SigningKey:          envString("CLOUDIF_ARTIFACT_SIGNING_KEY", "/etc/cloudif/artifact-signing.key"),
		SigningPublicKey:    envString("CLOUDIF_ARTIFACT_SIGNING_PUBLIC_KEY", "/etc/cloudif/artifact-signing.pub"),
		ForjaURL:            envString("CLOUDIF_FORJA_LOCAL_URL", "http://127.0.0.1:18095"),
		ForjaToken:          strings.TrimSpace(os.Getenv("FORJA_AGENT_TOKEN")),
		TagPrefix:           envString("CLOUDIF_ARTIFACT_EXECUTOR_TAG_PREFIX", "cloudif-static"),
		MaxServices:         16,
		MaxHooks:            32,
		MaxArchiveBytes:     64 * 1024 * 1024,
		MaxUnpackedBytes:    256 * 1024 * 1024,
		MaxFiles:            25000,
		FetchAttempts:       fetchAttempts,
		MaxBodyBytes:        int64(maxBodyBytes),
		MaxConcurrentBuilds: maxConcurrent,
		RequestTimeout:      time.Duration(requestTimeout) * time.Second,
		ShutdownTimeout:     time.Duration(shutdownTimeout) * time.Second,
	}
	sitesJSON := envString("CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON", defaultSitesJSON)
	sites := map[string]string{}
	if err := json.Unmarshal([]byte(sitesJSON), &sites); err != nil {
		return artifact.Options{}, fmt.Errorf("CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON inválido: %w", err)
	}
	for slug, path := range sites {
		if slug == "" || path == "" {
			return artifact.Options{}, fmt.Errorf("CLOUDIF_ARTIFACT_EXECUTOR_SITES_JSON inválido: slug/caminho vazio")
		}
	}
	options.Sites = sites
	if options.Port < 1 || options.Port > 65535 {
		return artifact.Options{}, fmt.Errorf("porta inválida: %d", options.Port)
	}
	if options.SyftImage == "" || options.TrivyImage == "" {
		return artifact.Options{}, fmt.Errorf("SYFT_IMAGE e TRIVY_IMAGE são obrigatórios (o original Python falha no import sem eles)")
	}
	if !pinnedImageRe.MatchString(options.SyftImage) || !pinnedImageRe.MatchString(options.TrivyImage) {
		return artifact.Options{}, fmt.Errorf("SYFT_IMAGE e TRIVY_IMAGE devem estar fixadas por @sha256:<64 hex>")
	}
	if options.RequestTimeout <= 0 {
		return artifact.Options{}, fmt.Errorf("timeout de requisição inválido")
	}
	if options.ShutdownTimeout <= 0 {
		return artifact.Options{}, fmt.Errorf("timeout de shutdown inválido")
	}
	if options.MaxBodyBytes <= 0 {
		return artifact.Options{}, fmt.Errorf("limite de corpo inválido")
	}
	if options.MaxConcurrentBuilds < 0 {
		return artifact.Options{}, fmt.Errorf("limite de concorrência inválido")
	}
	if options.FetchAttempts < 1 {
		return artifact.Options{}, fmt.Errorf("tentativas de fetch inválidas")
	}
	return options, nil
}

func envString(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

func envInt(name string, fallback int) (int, error) {
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("%s inválido: %q não é inteiro", name, strings.TrimSpace(value))
	}
	return parsed, nil
}
