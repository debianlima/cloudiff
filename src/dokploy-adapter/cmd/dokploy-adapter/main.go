// Command dokploy-adapter maps CloudIFF W/H/P (and branch previews) into a
// pinned Dokploy instance. The Dokploy API key is read from OpenBao (never
// from flags or files) and never printed.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"cloudiff/dokploy-adapter/internal/adapter"
	"cloudiff/dokploy-adapter/internal/dokploy"
	"cloudiff/dokploy-adapter/internal/mapping"
	"cloudiff/dokploy-adapter/internal/openbao"
)

func emit(v any) int {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return 0
}

func fail(code, message string) int {
	_ = emit(map[string]any{"ok": false, "code": code, "message": message})
	return 1
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func buildClient(ctx context.Context, baseURL, version, openbaoPath, field string) (*dokploy.Client, error) {
	if strings.TrimSpace(version) == "" {
		version = os.Getenv("DOKPLOY_VERSION")
	}
	version = strings.TrimSpace(version)
	if version == "" || strings.EqualFold(version, "latest") {
		return nil, errors.New("dokploy_version_must_be_pinned")
	}
	apiKey := strings.TrimSpace(os.Getenv("DOKPLOY_API_KEY"))
	if apiKey == "" {
		bao := openbao.FromEnv()
		if !bao.Configured() {
			return nil, errors.New("openbao_not_configured_and_no_dokploy_api_key")
		}
		if strings.TrimSpace(openbaoPath) == "" {
			openbaoPath = envOr("CLOUDIF_OPENBAO_DOKPLOY_PATH", "credentials/dokploy/api")
		}
		if strings.TrimSpace(field) == "" {
			field = "api_key"
		}
		key, err := bao.APIKey(ctx, openbaoPath, field)
		if err != nil {
			return nil, err
		}
		apiKey = key
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = os.Getenv("DOKPLOY_URL")
	}
	return dokploy.New(dokploy.Config{BaseURL: baseURL, APIKey: apiKey, Version: version})
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: dokploy-adapter <map|ensure|preview|rollback|delete-preview|check-config> [flags]")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := os.Args[1]
	args := os.Args[2:]
	switch cmd {
	case "map":
		fs := flag.NewFlagSet("map", flag.ExitOnError)
		project := fs.String("project", "", "CloudIFF project slug")
		stage := fs.String("stage", "W", "W|H|P")
		slot := fs.Int("slot", 1, "slot number")
		branch := fs.String("branch", "", "branch (preview descriptor instead of W/H/P)")
		_ = fs.Parse(args)
		var desc mapping.Descriptor
		var err error
		if strings.TrimSpace(*branch) != "" {
			desc, err = mapping.Preview(*project, *branch)
		} else {
			desc, err = mapping.Build(*project, *stage, *slot)
		}
		if err != nil {
			os.Exit(fail("invalid_mapping", err.Error()))
		}
		os.Exit(emit(desc))

	case "preview":
		fs := flag.NewFlagSet("preview", flag.ExitOnError)
		project := fs.String("project", "", "CloudIFF project slug")
		branch := fs.String("branch", "", "branch name")
		baseURL := fs.String("url", "", "Dokploy base URL")
		version := fs.String("version", "", "pinned Dokploy version")
		placements := fs.String("placements", "", "placement store JSON path")
		openbaoPath := fs.String("openbao-path", "", "OpenBao KV path for the Dokploy API key")
		_ = fs.Parse(args)
		desc, err := mapping.Preview(*project, *branch)
		if err != nil {
			os.Exit(fail("invalid_mapping", err.Error()))
		}
		client, err := buildClient(ctx, *baseURL, *version, *openbaoPath, "")
		if err != nil {
			os.Exit(fail("config_error", err.Error()))
		}
		ad := &adapter.Adapter{API: client, Store: &adapter.Store{Path: *placements}}
		placement, err := ad.Ensure(ctx, desc)
		if err != nil {
			os.Exit(fail("dokploy_error", err.Error()))
		}
		os.Exit(emit(map[string]any{"ok": true, "descriptor": desc, "placement": placement}))

	case "ensure":
		fs := flag.NewFlagSet("ensure", flag.ExitOnError)
		project := fs.String("project", "", "CloudIFF project slug")
		stage := fs.String("stage", "W", "W|H|P")
		slot := fs.Int("slot", 1, "slot number")
		baseURL := fs.String("url", "", "Dokploy base URL")
		version := fs.String("version", "", "pinned Dokploy version")
		placements := fs.String("placements", "", "placement store JSON path")
		openbaoPath := fs.String("openbao-path", "", "OpenBao KV path for the Dokploy API key")
		_ = fs.Parse(args)
		desc, err := mapping.Build(*project, *stage, *slot)
		if err != nil {
			os.Exit(fail("invalid_mapping", err.Error()))
		}
		client, err := buildClient(ctx, *baseURL, *version, *openbaoPath, "")
		if err != nil {
			os.Exit(fail("config_error", err.Error()))
		}
		ad := &adapter.Adapter{API: client, Store: &adapter.Store{Path: *placements}}
		placement, err := ad.Ensure(ctx, desc)
		if err != nil {
			os.Exit(fail("dokploy_error", err.Error()))
		}
		os.Exit(emit(map[string]any{"ok": true, "descriptor": desc, "placement": placement}))

	case "rollback":
		fs := flag.NewFlagSet("rollback", flag.ExitOnError)
		placements := fs.String("placements", "", "placement store JSON path")
		key := fs.String("key", "", "placement key (defaults to project/stage/slot)")
		project := fs.String("project", "", "CloudIFF project slug")
		stage := fs.String("stage", "H", "W|H|P")
		slot := fs.Int("slot", 1, "slot number")
		versionLabel := fs.String("version", "", "CloudIFF version label (vN)")
		baseURL := fs.String("url", "", "Dokploy base URL")
		version := fs.String("dokploy-version", "", "pinned Dokploy version")
		openbaoPath := fs.String("openbao-path", "", "OpenBao KV path for the Dokploy API key")
		_ = fs.Parse(args)
		if *placements == "" {
			os.Exit(fail("placement_store_required", "--placements é obrigatório"))
		}
		store := &adapter.Store{Path: *placements}
		placementKey := *key
		if placementKey == "" {
			desc, err := mapping.Build(*project, *stage, *slot)
			if err != nil {
				os.Exit(fail("invalid_mapping", err.Error()))
			}
			placementKey = adapter.Key(desc)
		}
		placement, err := store.Get(placementKey)
		if err != nil {
			os.Exit(fail("placement_not_found", err.Error()))
		}
		client, err := buildClient(ctx, *baseURL, *version, *openbaoPath, "")
		if err != nil {
			os.Exit(fail("config_error", err.Error()))
		}
		ad := &adapter.Adapter{API: client, Store: store}
		out, err := ad.Rollback(ctx, placement, *versionLabel)
		if err != nil {
			os.Exit(fail("rollback_failed", err.Error()))
		}
		os.Exit(emit(map[string]any{"ok": true, "placement": placement, "result": json.RawMessage(out)}))

	case "delete-preview":
		fs := flag.NewFlagSet("delete-preview", flag.ExitOnError)
		placements := fs.String("placements", "", "placement store JSON path")
		key := fs.String("key", "", "placement key")
		baseURL := fs.String("url", "", "Dokploy base URL")
		version := fs.String("version", "", "pinned Dokploy version")
		openbaoPath := fs.String("openbao-path", "", "OpenBao KV path for the Dokploy API key")
		_ = fs.Parse(args)
		store := &adapter.Store{Path: *placements}
		placement, err := store.Get(*key)
		if err != nil {
			os.Exit(fail("placement_not_found", err.Error()))
		}
		client, err := buildClient(ctx, *baseURL, *version, *openbaoPath, "")
		if err != nil {
			os.Exit(fail("config_error", err.Error()))
		}
		ad := &adapter.Adapter{API: client, Store: store}
		out, err := ad.DeletePreview(ctx, placement)
		if err != nil {
			os.Exit(fail("delete_failed", err.Error()))
		}
		os.Exit(emit(map[string]any{"ok": true, "placement": placement, "result": json.RawMessage(out)}))

	case "check-config":
		fs := flag.NewFlagSet("check-config", flag.ExitOnError)
		version := fs.String("version", "", "pinned Dokploy version")
		openbaoPath := fs.String("openbao-path", "", "OpenBao KV path for the Dokploy API key")
		_ = fs.Parse(args)
		if strings.TrimSpace(*version) == "" {
			*version = os.Getenv("DOKPLOY_VERSION")
		}
		if strings.TrimSpace(*version) == "" || strings.EqualFold(strings.TrimSpace(*version), "latest") {
			os.Exit(fail("dokploy_version_must_be_pinned", "defina DOKPLOY_VERSION com versão fixa"))
		}
		bao := openbao.FromEnv()
		out := map[string]any{
			"ok": true, "dokploy_version": strings.TrimSpace(*version),
			"dokploy_url_set": strings.TrimSpace(os.Getenv("DOKPLOY_URL")) != "",
			"openbao_configured": bao.Configured(),
			"api_key_in_env": strings.TrimSpace(os.Getenv("DOKPLOY_API_KEY")) != "",
		}
		if bao.Configured() {
			path := *openbaoPath
			if path == "" {
				path = envOr("CLOUDIF_OPENBAO_DOKPLOY_PATH", "credentials/dokploy/api")
			}
			key, err := bao.APIKey(ctx, path, "api_key")
			out["openbao_key_present"] = err == nil && key != ""
			if err != nil {
				out["openbao_key_error"] = err.Error()
			}
		}
		os.Exit(emit(out))
	}
	os.Exit(fail("unknown_command", "comando desconhecido: "+cmd))
}
