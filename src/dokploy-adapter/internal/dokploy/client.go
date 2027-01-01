// Package dokploy is a thin, pinned-version HTTP client for the Dokploy
// OpenAPI surface. All operation names live here so a version bump is a
// single-file change validated against the pinned openapi.json.
package dokploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// ClientHeader identifies this adapter to the Dokploy API.
	ClientHeader = "X-CloudIFF-Dokploy-Pin"
	MaxResponseBytes = 4 << 20
)

type Config struct {
	BaseURL string
	APIKey  string
	// Version pins the Dokploy release (semver). "latest" is rejected on purpose.
	Version string
}

type Client struct {
	BaseURL string
	APIKey  string
	Version string
	HTTP    *http.Client
}

func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("dokploy_base_url_required")
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("dokploy_api_key_required")
	}
	version := strings.TrimSpace(cfg.Version)
	if version == "" || strings.EqualFold(version, "latest") {
		return nil, errors.New("dokploy_version_must_be_pinned")
	}
	return &Client{
		BaseURL: base, APIKey: cfg.APIKey, Version: version,
		HTTP: &http.Client{Timeout: 60 * time.Second},
	}, nil
}

type Project struct {
	ID   string `json:"projectId"`
	Name string `json:"name"`
}

type Environment struct {
	ID        string `json:"environmentId"`
	Name      string `json:"name"`
	ProjectID string `json:"projectId"`
}

type Application struct {
	ID            string `json:"applicationId"`
	Name          string `json:"name"`
	AppName       string `json:"appName"`
	EnvironmentID string `json:"environmentId"`
}

// Call invokes POST {base}/api/{procedure} with a JSON body.
func (c *Client) Call(ctx context.Context, procedure string, input any) (json.RawMessage, error) {
	if strings.TrimSpace(procedure) == "" {
		return nil, errors.New("procedure_required")
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/api/%s", c.BaseURL, procedure)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", c.APIKey)
	req.Header.Set(ClientHeader, c.Version)
	req.Header.Set("User-Agent", "cloudiff-dokploy-adapter/1.0")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dokploy_unreachable: %T", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("dokploy_http_%d", resp.StatusCode)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(body) {
		return nil, errors.New("dokploy_invalid_json")
	}
	return json.RawMessage(body), nil
}

// --- flexible response decoding -------------------------------------------

func decodeMap(raw json.RawMessage) (map[string]any, error) {
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("dokploy_unexpected_response")
	}
	return out, nil
}

func idFrom(raw json.RawMessage, keys ...string) (string, error) {
	m, err := decodeMap(raw)
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		if v, ok := m[key].(string); ok && v != "" {
			return v, nil
		}
		if nested, ok := m[key].(map[string]any); ok {
			for _, nk := range []string{"id", "projectId", "environmentId", "applicationId"} {
				if v, ok := nested[nk].(string); ok && v != "" {
					return v, nil
				}
			}
		}
	}
	// last resort: a single nested object carrying the id under a common name
	for _, container := range []string{"project", "environment", "application", "data"} {
		if nested, ok := m[container].(map[string]any); ok {
			for _, nk := range []string{"id", "projectId", "environmentId", "applicationId"} {
				if v, ok := nested[nk].(string); ok && v != "" {
					return v, nil
				}
			}
		}
	}
	return "", errors.New("dokploy_id_not_found_in_response")
}

func listFrom(raw json.RawMessage, keys ...string) ([]map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var items []map[string]any
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, errors.New("dokploy_unexpected_list")
		}
		return items, nil
	}
	m, err := decodeMap(raw)
	if err != nil {
		return nil, err
	}
	for _, key := range append(keys, "items", "data") {
		if arr, ok := m[key].([]any); ok {
			out := make([]map[string]any, 0, len(arr))
			for _, item := range arr {
				if obj, ok := item.(map[string]any); ok {
					out = append(out, obj)
				}
			}
			return out, nil
		}
	}
	return nil, errors.New("dokploy_list_not_found_in_response")
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// --- operations (single place to adjust on pinned-version bumps) ----------

func (c *Client) ProjectAll(ctx context.Context) ([]Project, error) {
	raw, err := c.Call(ctx, "project.all", map[string]any{})
	if err != nil {
		return nil, err
	}
	items, err := listFrom(raw, "projects")
	if err != nil {
		return nil, err
	}
	out := make([]Project, 0, len(items))
	for _, item := range items {
		out = append(out, Project{ID: strField(item, "projectId", "id"), Name: strField(item, "name")})
	}
	return out, nil
}

func (c *Client) ProjectCreate(ctx context.Context, name, description string) (Project, error) {
	raw, err := c.Call(ctx, "project.create", map[string]any{"name": name, "description": description})
	if err != nil {
		return Project{}, err
	}
	id, err := idFrom(raw, "projectId", "project")
	if err != nil {
		return Project{}, err
	}
	return Project{ID: id, Name: name}, nil
}

func (c *Client) EnvironmentByProject(ctx context.Context, projectID string) ([]Environment, error) {
	raw, err := c.Call(ctx, "environment.byProjectId", map[string]any{"projectId": projectID})
	if err != nil {
		return nil, err
	}
	items, err := listFrom(raw, "environments")
	if err != nil {
		return nil, err
	}
	out := make([]Environment, 0, len(items))
	for _, item := range items {
		out = append(out, Environment{
			ID:        strField(item, "environmentId", "id"),
			Name:      strField(item, "name"),
			ProjectID: strField(item, "projectId"),
		})
	}
	return out, nil
}

func (c *Client) EnvironmentCreate(ctx context.Context, projectID, name string) (Environment, error) {
	raw, err := c.Call(ctx, "environment.create", map[string]any{"projectId": projectID, "name": name})
	if err != nil {
		return Environment{}, err
	}
	id, err := idFrom(raw, "environmentId", "environment")
	if err != nil {
		return Environment{}, err
	}
	return Environment{ID: id, Name: name, ProjectID: projectID}, nil
}

func (c *Client) ApplicationsByEnvironment(ctx context.Context, environmentID string) ([]Application, error) {
	raw, err := c.Call(ctx, "application.byEnvironmentId", map[string]any{"environmentId": environmentID})
	if err != nil {
		return nil, err
	}
	items, err := listFrom(raw, "applications")
	if err != nil {
		return nil, err
	}
	out := make([]Application, 0, len(items))
	for _, item := range items {
		out = append(out, Application{
			ID:            strField(item, "applicationId", "id"),
			Name:          strField(item, "name"),
			AppName:       strField(item, "appName"),
			EnvironmentID: strField(item, "environmentId"),
		})
	}
	return out, nil
}

func (c *Client) ApplicationCreate(ctx context.Context, environmentID, name string, labels map[string]string) (Application, error) {
	input := map[string]any{"environmentId": environmentID, "name": name}
	if len(labels) > 0 {
		input["labels"] = labels
	}
	raw, err := c.Call(ctx, "application.create", input)
	if err != nil {
		return Application{}, err
	}
	id, err := idFrom(raw, "applicationId", "application")
	if err != nil {
		return Application{}, err
	}
	return Application{ID: id, Name: name, AppName: name, EnvironmentID: environmentID}, nil
}

func (c *Client) Rollback(ctx context.Context, applicationID, versionLabel string) (json.RawMessage, error) {
	return c.Call(ctx, "application.rollback", map[string]any{
		"applicationId": applicationID,
		"version":       versionLabel,
	})
}

func (c *Client) Redeploy(ctx context.Context, applicationID string) (json.RawMessage, error) {
	return c.Call(ctx, "application.redeploy", map[string]any{"applicationId": applicationID})
}

func (c *Client) ApplicationDelete(ctx context.Context, applicationID string) (json.RawMessage, error) {
	return c.Call(ctx, "application.delete", map[string]any{"applicationId": applicationID})
}
