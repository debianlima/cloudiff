// Package adapter reconciles CloudIFF descriptors into Dokploy (idempotent)
// and persists the external IDs as placements (provider=dokploy, no secrets).
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"cloudiff/dokploy-adapter/internal/dokploy"
	"cloudiff/dokploy-adapter/internal/mapping"
)

type API interface {
	ProjectAll(ctx context.Context) ([]dokploy.Project, error)
	ProjectCreate(ctx context.Context, name, description string) (dokploy.Project, error)
	EnvironmentByProject(ctx context.Context, projectID string) ([]dokploy.Environment, error)
	EnvironmentCreate(ctx context.Context, projectID, name string) (dokploy.Environment, error)
	ApplicationsByEnvironment(ctx context.Context, environmentID string) ([]dokploy.Application, error)
	ApplicationCreate(ctx context.Context, environmentID, name string, labels map[string]string) (dokploy.Application, error)
	Rollback(ctx context.Context, applicationID, versionLabel string) (json.RawMessage, error)
	ApplicationDelete(ctx context.Context, applicationID string) (json.RawMessage, error)
}

type Placement struct {
	Key                    string `json:"key"`
	Provider               string `json:"provider"`
	ProjectSlug            string `json:"projectSlug"`
	Stage                  string `json:"stage"`
	Slot                   int    `json:"slot"`
	ProjectName            string `json:"projectName"`
	EnvironmentName        string `json:"environmentName"`
	AppName                string `json:"appName"`
	DokployProjectID       string `json:"dokployProjectId"`
	DokployEnvironmentID   string `json:"dokployEnvironmentId"`
	DokployApplicationID   string `json:"dokployApplicationId"`
	IsPreview              bool   `json:"isPreview,omitempty"`
	UpdatedAt              string `json:"updatedAt"`
}

func Key(desc mapping.Descriptor) string {
	return desc.ProjectName + "/" + desc.EnvironmentName + "/" + desc.AppName
}

type Store struct {
	Path string
}

func (s *Store) Load() (map[string]Placement, error) {
	out := map[string]Placement{}
	if s == nil || s.Path == "" {
		return out, nil
	}
	raw, err := os.ReadFile(s.Path)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		// tolerate the {"placements": {...}} shape too
		var wrapped struct {
			Placements map[string]Placement `json:"placements"`
		}
		if err2 := json.Unmarshal(raw, &wrapped); err2 != nil || wrapped.Placements == nil {
			return nil, errors.New("placement_store_invalid")
		}
		out = wrapped.Placements
	}
	return out, nil
}

func (s *Store) Save(items map[string]Placement) error {
	if s == nil || s.Path == "" {
		return errors.New("placement_store_not_configured")
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ordered := map[string]Placement{}
	for _, k := range keys {
		item := items[k]
		if item.Provider == "" {
			item.Provider = "dokploy"
		}
		ordered[k] = item
	}
	payload, err := json.MarshalIndent(map[string]any{"provider": "dokploy", "placements": ordered}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

func (s *Store) Put(p Placement) error {
	items, err := s.Load()
	if err != nil {
		return err
	}
	items[p.Key] = p
	return s.Save(items)
}

func (s *Store) Get(key string) (Placement, error) {
	items, err := s.Load()
	if err != nil {
		return Placement{}, err
	}
	p, ok := items[key]
	if !ok {
		return Placement{}, errors.New("placement_not_found")
	}
	return p, nil
}

type Adapter struct {
	API   API
	Store *Store
	Now   func() time.Time
}

func (a *Adapter) now() string {
	t := time.Now().UTC()
	if a.Now != nil {
		t = a.Now().UTC()
	}
	return t.Format(time.RFC3339)
}

// Ensure creates project/environment/application only when absent and returns
// the placement with external IDs. Calling it twice must not create duplicates.
func (a *Adapter) Ensure(ctx context.Context, desc mapping.Descriptor) (Placement, error) {
	if a == nil || a.API == nil {
		return Placement{}, errors.New("dokploy_api_not_configured")
	}
	if desc.Provider != "dokploy" {
		return Placement{}, errors.New("descriptor_provider_must_be_dokploy")
	}
	project, err := a.ensureProject(ctx, desc.ProjectName)
	if err != nil {
		return Placement{}, err
	}
	env, err := a.ensureEnvironment(ctx, project.ID, desc.EnvironmentName)
	if err != nil {
		return Placement{}, err
	}
	app, err := a.ensureApplication(ctx, env.ID, desc)
	if err != nil {
		return Placement{}, err
	}
	placement := Placement{
		Key:                  Key(desc),
		Provider:             "dokploy",
		ProjectSlug:          desc.ProjectSlug,
		Stage:                desc.Stage,
		Slot:                 desc.Slot,
		ProjectName:          desc.ProjectName,
		EnvironmentName:      desc.EnvironmentName,
		AppName:              desc.AppName,
		DokployProjectID:     project.ID,
		DokployEnvironmentID: env.ID,
		DokployApplicationID: app.ID,
		IsPreview:            desc.IsPreview,
		UpdatedAt:            a.now(),
	}
	if a.Store != nil {
		if err := a.Store.Put(placement); err != nil {
			return Placement{}, err
		}
	}
	return placement, nil
}

func (a *Adapter) ensureProject(ctx context.Context, name string) (dokploy.Project, error) {
	projects, err := a.API.ProjectAll(ctx)
	if err != nil {
		return dokploy.Project{}, err
	}
	for _, p := range projects {
		if p.Name == name && p.ID != "" {
			return p, nil
		}
	}
	return a.API.ProjectCreate(ctx, name, "CloudIFF project managed by dokploy-adapter")
}

func (a *Adapter) ensureEnvironment(ctx context.Context, projectID, name string) (dokploy.Environment, error) {
	envs, err := a.API.EnvironmentByProject(ctx, projectID)
	if err != nil {
		return dokploy.Environment{}, err
	}
	for _, e := range envs {
		if e.Name == name && e.ID != "" {
			return e, nil
		}
	}
	return a.API.EnvironmentCreate(ctx, projectID, name)
}

func (a *Adapter) ensureApplication(ctx context.Context, envID string, desc mapping.Descriptor) (dokploy.Application, error) {
	apps, err := a.API.ApplicationsByEnvironment(ctx, envID)
	if err != nil {
		return dokploy.Application{}, err
	}
	for _, app := range apps {
		if (app.Name == desc.AppName || app.AppName == desc.AppName) && app.ID != "" {
			return app, nil
		}
	}
	return a.API.ApplicationCreate(ctx, envID, desc.AppName, desc.Labels)
}

// Rollback points the Dokploy application at a previous version (no rebuild).
func (a *Adapter) Rollback(ctx context.Context, placement Placement, versionLabel string) (json.RawMessage, error) {
	if placement.Provider != "dokploy" {
		return nil, errors.New("placement_provider_must_be_dokploy")
	}
	if placement.DokployApplicationID == "" {
		return nil, errors.New("placement_missing_dokploy_application_id")
	}
	if versionLabel == "" {
		return nil, errors.New("version_label_required")
	}
	return a.API.Rollback(ctx, placement.DokployApplicationID, versionLabel)
}

// DeletePreview removes an application created for a CloudIFF branch preview.
// Non-preview placements are refused so production stages are never deleted.
func (a *Adapter) DeletePreview(ctx context.Context, placement Placement) (json.RawMessage, error) {
	if !placement.IsPreview {
		return nil, errors.New("refusing_to_delete_non_preview_placement")
	}
	if placement.DokployApplicationID == "" {
		return nil, errors.New("placement_missing_dokploy_application_id")
	}
	return a.API.ApplicationDelete(ctx, placement.DokployApplicationID)
}

func (p Placement) Summary() string {
	return fmt.Sprintf("%s (%s/%s/%s)", p.AppName, p.DokployProjectID, p.DokployEnvironmentID, p.DokployApplicationID)
}
