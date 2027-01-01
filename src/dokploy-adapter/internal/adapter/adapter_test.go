package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"cloudiff/dokploy-adapter/internal/dokploy"
	"cloudiff/dokploy-adapter/internal/mapping"
)

type fakeAPI struct {
	projects   []dokploy.Project
	envs       map[string][]dokploy.Environment
	apps       map[string][]dokploy.Application
	creates    []string
	rollbacks  []string
	deletes    []string
	projSeq    int
	envSeq     int
	appSeq     int
}

func newFake() *fakeAPI {
	return &fakeAPI{envs: map[string][]dokploy.Environment{}, apps: map[string][]dokploy.Application{}}
}

func (f *fakeAPI) ProjectAll(context.Context) ([]dokploy.Project, error) { return f.projects, nil }
func (f *fakeAPI) ProjectCreate(_ context.Context, name, _ string) (dokploy.Project, error) {
	f.creates = append(f.creates, "project:"+name)
	f.projSeq++
	p := dokploy.Project{ID: "prj_" + string(rune('0'+f.projSeq)), Name: name}
	f.projects = append(f.projects, p)
	return p, nil
}
func (f *fakeAPI) EnvironmentByProject(_ context.Context, projectID string) ([]dokploy.Environment, error) {
	return f.envs[projectID], nil
}
func (f *fakeAPI) EnvironmentCreate(_ context.Context, projectID, name string) (dokploy.Environment, error) {
	f.creates = append(f.creates, "env:"+projectID+"/"+name)
	f.envSeq++
	e := dokploy.Environment{ID: "env_" + string(rune('0'+f.envSeq)), Name: name, ProjectID: projectID}
	f.envs[projectID] = append(f.envs[projectID], e)
	return e, nil
}
func (f *fakeAPI) ApplicationsByEnvironment(_ context.Context, environmentID string) ([]dokploy.Application, error) {
	return f.apps[environmentID], nil
}
func (f *fakeAPI) ApplicationCreate(_ context.Context, environmentID, name string, labels map[string]string) (dokploy.Application, error) {
	f.creates = append(f.creates, "app:"+environmentID+"/"+name)
	f.appSeq++
	a := dokploy.Application{ID: "app_" + string(rune('0'+f.appSeq)), Name: name, AppName: name, EnvironmentID: environmentID}
	f.apps[environmentID] = append(f.apps[environmentID], a)
	return a, nil
}
func (f *fakeAPI) Rollback(_ context.Context, applicationID, versionLabel string) (json.RawMessage, error) {
	f.rollbacks = append(f.rollbacks, applicationID+"@"+versionLabel)
	return json.RawMessage(`{"ok":true}`), nil
}
func (f *fakeAPI) ApplicationDelete(_ context.Context, applicationID string) (json.RawMessage, error) {
	f.deletes = append(f.deletes, applicationID)
	return json.RawMessage(`{"ok":true}`), nil
}

func TestEnsureIsIdempotentAndPersistsPlacement(t *testing.T) {
	api := newFake()
	store := &Store{Path: filepath.Join(t.TempDir(), "placements.json")}
	ad := &Adapter{API: api, Store: store, Now: func() time.Time { return time.Unix(0, 0) }}
	desc, _ := mapping.Build("demo", "W", 1)
	first, err := ad.Ensure(context.Background(), desc)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := ad.Ensure(context.Background(), desc); err != nil {
		t.Fatal(err)
	} else if second.DokployApplicationID != first.DokployApplicationID {
		t.Fatalf("second ensure drifted: %+v vs %+v", second, first)
	}
	if len(api.creates) != 3 {
		t.Fatalf("expected exactly 3 creates, got %v", api.creates)
	}
	if first.Provider != "dokploy" || first.DokployProjectID == "" || first.DokployEnvironmentID == "" || first.DokployApplicationID == "" {
		t.Fatalf("placement incomplete: %+v", first)
	}
	loaded, err := store.Get(Key(desc))
	if err != nil || loaded.DokployApplicationID != first.DokployApplicationID {
		t.Fatalf("store roundtrip failed: %+v err=%v", loaded, err)
	}
	// H stage reuses the same project but creates h env/app
	h, _ := mapping.Build("demo", "H", 1)
	ph, err := ad.Ensure(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	if ph.DokployProjectID != first.DokployProjectID || ph.DokployEnvironmentID == first.DokployEnvironmentID {
		t.Fatalf("expected shared project + new environment: %+v", ph)
	}
}

func TestRollbackAndPreviewDeleteGuards(t *testing.T) {
	api := newFake()
	ad := &Adapter{API: api}
	desc, _ := mapping.Build("demo", "P", 2)
	placement, err := ad.Ensure(context.Background(), desc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ad.Rollback(context.Background(), placement, "v1"); err != nil {
		t.Fatal(err)
	}
	if len(api.rollbacks) != 1 || api.rollbacks[0] != placement.DokployApplicationID+"@v1" {
		t.Fatalf("rollbacks = %v", api.rollbacks)
	}
	if _, err := ad.DeletePreview(context.Background(), placement); err == nil {
		t.Fatal("non-preview placement deletion must be refused")
	}
	prevDesc, _ := mapping.Preview("demo", "feat/x")
	prev, err := ad.Ensure(context.Background(), prevDesc)
	if err != nil {
		t.Fatal(err)
	}
	if !prev.IsPreview || prev.EnvironmentName != "preview" {
		t.Fatalf("preview placement = %+v", prev)
	}
	if _, err := ad.DeletePreview(context.Background(), prev); err != nil {
		t.Fatal(err)
	}
	if len(api.deletes) != 1 {
		t.Fatalf("deletes = %v", api.deletes)
	}
	if _, err := ad.Rollback(context.Background(), Placement{Provider: "komodo"}, "v1"); err == nil {
		t.Fatal("non-dokploy placement must be refused")
	}
}

func TestEnsureRejectsWrongProvider(t *testing.T) {
	ad := &Adapter{API: newFake()}
	_, err := ad.Ensure(context.Background(), mapping.Descriptor{Provider: "komodo", ProjectName: "x", EnvironmentName: "w", AppName: "y"})
	if err == nil || err.Error() != "descriptor_provider_must_be_dokploy" {
		t.Fatalf("err = %v", err)
	}
	if _, err := (&Adapter{}).Ensure(context.Background(), mapping.Descriptor{Provider: "dokploy"}); err == nil || errors.Is(err, nil) {
		t.Fatal("expected api not configured")
	}
}
