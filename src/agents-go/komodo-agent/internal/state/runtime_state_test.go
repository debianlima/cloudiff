package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func newRuntimeFakeDB(t *testing.T, respond func(string, []driver.NamedValue) ([]string, [][]driver.Value, error), exec func(string, []driver.NamedValue) (driver.Result, error)) (*sql.DB, *fakeDriver) {
	t.Helper()
	db, fake := newFakeDB(t, respond)
	fake.exec = exec
	return db, fake
}

var (
	psBaseStateCols = []string{"project", "public_number", "workspace_container", "current_revision",
		"current_image", "current_image_id", "runtime_template", "php_version", "updated_at", "updated_by"}
	psBaseRevisionCols = []string{"project", "revision", "image", "image_id",
		"runtime_template", "php_version", "created_at", "created_by"}
	psPreviewCols = []string{"project", "public_number", "generation", "container", "source_image",
		"source_image_id", "startup_json", "workspace_path", "status", "git_sync_status",
		"git_sync_message", "git_head", "environment_revision", "environment_digest",
		"updated_at", "updated_by", "stack_id", "stack_name", "git_branch"}
	psRuntimeCols = []string{"project", "public_number", "deploy_number", "stack_id", "stack_name",
		"container", "image", "image_id", "status", "is_active", "created_at", "updated_at"}
	psReleaseCols = []string{"project", "public_number", "publication_number", "candidate_number",
		"deploy_number", "image", "image_id", "container", "status", "is_active",
		"environment_revision", "environment_digest", "created_by", "created_at", "updated_at"}
	psTerminalCols = []string{"project", "username", "stack_id", "terminal", "target_json", "updated_at"}
)

func previewRow(project, status string) []driver.Value {
	return []driver.Value{project, int64(7), int64(1), "cloudif-p7-preview-web", "src", "id",
		"{}", "/ws", status, "synced", "ok", "abc", int64(2), "d2", "t", "portal",
		"st1", "cloudif-p7-preview", "main"}
}

func runtimeRow(project string, publicNumber, deployNumber int, status string, active int, created, updated time.Time) []driver.Value {
	return []driver.Value{project, int64(publicNumber), int64(deployNumber), "st", "cloudif-p1-d1",
		"cloudif-p1-d1-web", "img", "id", status, int64(active), created, updated}
}

func releaseRow(project string, publicNumber, publicationNumber int, candidate, deploy any, active int, created, updated time.Time) []driver.Value {
	return []driver.Value{project, int64(publicNumber), int64(publicationNumber), candidate, deploy,
		fmt.Sprintf("img%d", publicationNumber), fmt.Sprintf("id%d", publicationNumber),
		fmt.Sprintf("c%d", publicationNumber), "ready", int64(active), int64(0), "", "", created, updated}
}

// ---------------------------------------------------------------------------
// Memory
// ---------------------------------------------------------------------------

func TestMemoryProjectBaseStateLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	if _, err := m.GetProjectBaseState(ctx, "demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing base state err = %v", err)
	}
	if _, err := m.GetProjectBaseRevision(ctx, "demo", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing revision err = %v", err)
	}
	if err := m.UpsertProjectBaseState(ctx, ProjectBaseState{Project: " "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty project err = %v", err)
	}
	if err := m.SaveProjectBaseSnapshot(ctx,
		ProjectBaseRevision{Project: "demo", Revision: 0},
		ProjectBaseState{Project: "demo"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("revision 0 err = %v", err)
	}
	if err := m.SaveProjectBaseSnapshot(ctx,
		ProjectBaseRevision{Project: "other", Revision: 1},
		ProjectBaseState{Project: "demo"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("project mismatch err = %v", err)
	}

	ensure := ProjectBaseState{
		Project: "demo", PublicNumber: 7, WorkspaceContainer: "cloudif-p7-base-editor",
		RuntimeTemplate: "node22", PHPVersion: "8.3", UpdatedAt: "t0", UpdatedBy: "portal",
	}
	created, ok, err := m.EnsureProjectBaseState(ctx, ensure)
	if err != nil || !ok || created.PublicNumber != 7 {
		t.Fatalf("ensure create = %+v ok=%v err=%v", created, ok, err)
	}
	existing, ok, err := m.EnsureProjectBaseState(ctx, ProjectBaseState{
		Project: "demo", PublicNumber: 99, WorkspaceContainer: "other",
	})
	if err != nil || ok || existing.PublicNumber != 7 || existing.WorkspaceContainer != "cloudif-p7-base-editor" {
		t.Fatalf("ensure existing = %+v ok=%v err=%v", existing, ok, err)
	}

	st := existing
	st.CurrentRevision = 1
	st.CurrentImage = "cloudif/project-7:base-r1"
	st.CurrentImageID = "sha256:1"
	st.UpdatedAt = "t1"
	if err := m.UpsertProjectBaseState(ctx, st); err != nil {
		t.Fatalf("upsert base state: %v", err)
	}
	got, err := m.GetProjectBaseState(ctx, "demo")
	if err != nil || got.CurrentRevision != 1 || got.CurrentImageID != "sha256:1" {
		t.Fatalf("get base state = %+v err=%v", got, err)
	}

	rev1 := ProjectBaseRevision{
		Project: "demo", Revision: 1, Image: "cloudif/project-7:base-r1", ImageID: "sha256:1",
		RuntimeTemplate: "node22", PHPVersion: "8.3", CreatedAt: "t1", CreatedBy: "publication",
	}
	if err := m.InsertProjectBaseRevision(ctx, rev1); err != nil {
		t.Fatalf("insert revision: %v", err)
	}
	if err := m.InsertProjectBaseRevision(ctx, rev1); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate revision err = %v", err)
	}
	gotRev, err := m.GetProjectBaseRevision(ctx, "demo", 1)
	if err != nil || gotRev.Image != rev1.Image || gotRev.CreatedBy != "publication" {
		t.Fatalf("get revision = %+v err=%v", gotRev, err)
	}

	rev2 := rev1
	rev2.Revision = 2
	rev2.Image = "cloudif/project-7:base-r2"
	rev2.ImageID = "sha256:2"
	rev2.CreatedAt = "t2"
	st2 := got
	st2.CurrentRevision = 2
	st2.CurrentImage = rev2.Image
	st2.CurrentImageID = rev2.ImageID
	st2.UpdatedAt = "t2"
	if err := m.SaveProjectBaseSnapshot(ctx, rev2, st2); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}

	revs, err := m.ListProjectBaseRevisions(ctx, "demo", 10)
	if err != nil || len(revs) != 2 || revs[0].Revision != 2 || revs[1].Revision != 1 {
		t.Fatalf("list revisions = %+v err=%v", revs, err)
	}
	limited, err := m.ListProjectBaseRevisions(ctx, "demo", 1)
	if err != nil || len(limited) != 1 || limited[0].Revision != 2 {
		t.Fatalf("limited revisions = %+v err=%v", limited, err)
	}

	// A failed snapshot must not touch the base state (atomic rollback).
	badState := st2
	badState.CurrentRevision = 99
	if err := m.SaveProjectBaseSnapshot(ctx, rev2, badState); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate snapshot err = %v", err)
	}
	afterFailure, err := m.GetProjectBaseState(ctx, "demo")
	if err != nil || afterFailure.CurrentRevision != 2 {
		t.Fatalf("state after failed snapshot = %+v err=%v", afterFailure, err)
	}

	if err := m.DeleteProjectBase(ctx, "demo"); err != nil {
		t.Fatalf("delete base: %v", err)
	}
	if _, err := m.GetProjectBaseState(ctx, "demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("state after delete err = %v", err)
	}
	if _, err := m.GetProjectBaseRevision(ctx, "demo", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revision after delete err = %v", err)
	}
	if revs, err := m.ListProjectBaseRevisions(ctx, "demo", 10); err != nil || len(revs) != 0 {
		t.Fatalf("list after delete = %+v err=%v", revs, err)
	}
}

func TestMemoryProjectPreviewStateLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	if _, err := m.GetProjectPreviewState(ctx, "demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing preview err = %v", err)
	}
	if err := m.UpsertProjectPreviewState(ctx, ProjectPreviewState{Project: ""}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty project err = %v", err)
	}
	if err := m.UpsertProjectPreviewState(ctx, ProjectPreviewState{Project: "demo"}); err != nil {
		t.Fatalf("upsert preview: %v", err)
	}
	got, err := m.GetProjectPreviewState(ctx, "demo")
	if err != nil || got.Generation != 1 || got.StartupJSON != "{}" || got.GitSyncStatus != "unknown" {
		t.Fatalf("defaults not applied: %+v err=%v", got, err)
	}

	full := ProjectPreviewState{
		Project: "demo", PublicNumber: 7, Generation: 1, Container: "cloudif-p7-preview-web",
		SourceImage: "src", SourceImageID: "id", StartupJSON: `{"cmd":["node"]}`,
		WorkspacePath: "/etc/komodo/stacks/cloudif-demo", Status: "online",
		GitSyncStatus: "synced", GitSyncMessage: "ok", GitHead: "abc",
		EnvironmentRevision: 2, EnvironmentDigest: "d2", UpdatedAt: "t0", UpdatedBy: "portal",
		StackID: "st1", StackName: "cloudif-p7-preview", GitBranch: "main",
	}
	if err := m.UpsertProjectPreviewState(ctx, full); err != nil {
		t.Fatalf("upsert full preview: %v", err)
	}
	if err := m.UpdateProjectPreviewState(ctx, ProjectPreviewUpdate{
		Project: "demo", Status: "online", GitSyncStatus: "synced", GitSyncMessage: "ok",
		GitHead: "def", EnvironmentRevision: 3, EnvironmentDigest: "d3", UpdatedBy: "portal",
	}); err != nil {
		t.Fatalf("update preview: %v", err)
	}
	got, err = m.GetProjectPreviewState(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "online" || got.EnvironmentRevision != 3 || got.EnvironmentDigest != "d3" ||
		got.GitHead != "def" || got.GitBranch != "main" || got.Container != full.Container ||
		got.UpdatedAt == "" {
		t.Fatalf("partial update result = %+v", got)
	}
	if err := m.UpdateProjectPreviewState(ctx, ProjectPreviewUpdate{
		Project: "demo", Status: "unhealthy", GitBranch: "feature/x", UpdatedAt: "t9", UpdatedBy: "sync",
	}); err != nil {
		t.Fatalf("update branch: %v", err)
	}
	got, _ = m.GetProjectPreviewState(ctx, "demo")
	if got.GitBranch != "feature/x" || got.UpdatedAt != "t9" || got.UpdatedBy != "sync" {
		t.Fatalf("branch update result = %+v", got)
	}
	if err := m.UpdateProjectPreviewState(ctx, ProjectPreviewUpdate{Project: "nope"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing err = %v", err)
	}

	other := full
	other.Project = "other"
	other.Status = "online"
	if err := m.UpsertProjectPreviewState(ctx, other); err != nil {
		t.Fatal(err)
	}
	all, err := m.ListProjectPreviewStates(ctx, "")
	if err != nil || len(all) != 2 || all[0].Project != "demo" || all[1].Project != "other" {
		t.Fatalf("list all = %+v err=%v", all, err)
	}
	healthy, err := m.ListProjectPreviewStates(ctx, "online")
	if err != nil || len(healthy) != 1 || healthy[0].Project != "other" {
		t.Fatalf("list online = %+v err=%v", healthy, err)
	}
	if none, err := m.ListProjectPreviewStates(ctx, "missing"); err != nil || len(none) != 0 {
		t.Fatalf("list missing = %+v err=%v", none, err)
	}
}

func TestMemoryPublicationRuntimeLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

	if _, err := m.GetPublicationRuntime(ctx, "demo", 1, 4); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing runtime err = %v", err)
	}
	rt1 := PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 4, StackID: "s1",
		StackName: "cloudif-p1-d4", Container: "cloudif-p1-d4-web", Image: "img",
		ImageID: "id", Status: "ready", IsActive: 5, CreatedAt: created,
	}
	if err := m.UpsertPublicationRuntime(ctx, rt1); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetPublicationRuntime(ctx, "demo", 1, 4)
	if err != nil || got.IsActive != 1 || !got.UpdatedAt.Equal(created) || !got.CreatedAt.Equal(created) {
		t.Fatalf("upserted runtime = %+v err=%v", got, err)
	}
	// ON CONFLICT refresh keeps is_active and created_at.
	conflict := rt1
	conflict.Status = "failed"
	conflict.Image = "img2"
	conflict.IsActive = 0
	conflict.CreatedAt = created.Add(24 * time.Hour)
	conflict.UpdatedAt = at
	if err := m.UpsertPublicationRuntime(ctx, conflict); err != nil {
		t.Fatal(err)
	}
	got, _ = m.GetPublicationRuntime(ctx, "demo", 1, 4)
	if got.IsActive != 1 || !got.CreatedAt.Equal(created) || got.Status != "failed" ||
		got.Image != "img2" || !got.UpdatedAt.Equal(at) {
		t.Fatalf("runtime after conflict = %+v", got)
	}
	// Restore ready status; the conflict path must keep is_active=1.
	readyAgain := conflict
	readyAgain.Status = "ready"
	readyAgain.UpdatedAt = created
	if err := m.UpsertPublicationRuntime(ctx, readyAgain); err != nil {
		t.Fatal(err)
	}

	rt2 := PublicationRuntime{Project: "demo", PublicNumber: 1, DeployNumber: 5, Status: "ready", IsActive: 1, CreatedAt: created}
	rt3 := PublicationRuntime{Project: "demo", PublicNumber: 2, DeployNumber: 6, Status: "failed", IsActive: 0, CreatedAt: created}
	if err := m.UpsertPublicationRuntime(ctx, rt2); err != nil {
		t.Fatal(err)
	}
	if err := m.UpsertPublicationRuntime(ctx, rt3); err != nil {
		t.Fatal(err)
	}
	list, err := m.ListPublicationRuntimes(ctx, "demo")
	if err != nil || len(list) != 3 || list[0].DeployNumber != 4 || list[1].DeployNumber != 5 || list[2].DeployNumber != 6 {
		t.Fatalf("list runtimes = %+v err=%v", list, err)
	}

	// rt1 is active (ready) and rt2 is active (ready): highest deploy wins.
	latest, err := m.LatestActivePublicationRuntime(ctx, "demo")
	if err != nil || latest.DeployNumber != 5 {
		t.Fatalf("latest active = %+v err=%v", latest, err)
	}
	if err := m.ActivatePublicationRuntime(ctx, "demo", 1, 4, at); err != nil {
		t.Fatalf("activate runtime: %v", err)
	}
	latest, err = m.LatestActivePublicationRuntime(ctx, "demo")
	if err != nil || latest.DeployNumber != 4 || latest.IsActive != 1 || !latest.UpdatedAt.Equal(at) {
		t.Fatalf("latest after activate = %+v err=%v", latest, err)
	}
	rt2After, _ := m.GetPublicationRuntime(ctx, "demo", 1, 5)
	if rt2After.IsActive != 0 {
		t.Fatalf("rt2 still active: %+v", rt2After)
	}
	if err := m.ActivatePublicationRuntime(ctx, "demo", 9, 9, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activate missing err = %v", err)
	}
	latestAgain, _ := m.LatestActivePublicationRuntime(ctx, "demo")
	if latestAgain.DeployNumber != 4 {
		t.Fatalf("failed activation changed rows: %+v", latestAgain)
	}

	if err := m.DeletePublicationRuntime(ctx, "demo", 1, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetPublicationRuntime(ctx, "demo", 1, 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted runtime err = %v", err)
	}
}

func TestMemoryStageProductionReleaseLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	cand := 10
	dep := 4

	if _, err := m.GetStageProductionRelease(ctx, "demo", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing release err = %v", err)
	}
	rel1 := StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 1, CandidateNumber: &cand, DeployNumber: &dep,
		Image: "img1", ImageID: "id1", Container: "c1", Status: "ready", IsActive: 1, CreatedAt: created,
	}
	if err := m.UpsertStageProductionRelease(ctx, rel1); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetStageProductionRelease(ctx, "demo", 1)
	if err != nil || got.CandidateNumber == nil || *got.CandidateNumber != 10 ||
		got.DeployNumber == nil || *got.DeployNumber != 4 || !got.UpdatedAt.Equal(created) {
		t.Fatalf("upserted release = %+v err=%v", got, err)
	}

	rel2 := StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 2,
		Image: "img2", ImageID: "id2", Container: "c2", Status: "ready", IsActive: 0, CreatedAt: created,
	}
	if err := m.UpsertStageProductionRelease(ctx, rel2); err != nil {
		t.Fatal(err)
	}
	got2, _ := m.GetStageProductionRelease(ctx, "demo", 2)
	if got2.CandidateNumber != nil || got2.DeployNumber != nil {
		t.Fatalf("nullable fields = %+v", got2)
	}

	// Conflict preserves created_at, updates mutable fields including is_active.
	update := rel1
	update.CreatedAt = created.Add(48 * time.Hour)
	update.Image = "img1b"
	update.IsActive = 0
	if err := m.UpsertStageProductionRelease(ctx, update); err != nil {
		t.Fatal(err)
	}
	got, _ = m.GetStageProductionRelease(ctx, "demo", 1)
	if !got.CreatedAt.Equal(created) || got.Image != "img1b" || got.IsActive != 0 {
		t.Fatalf("release after conflict = %+v", got)
	}
	update.IsActive = 1
	if err := m.UpsertStageProductionRelease(ctx, update); err != nil {
		t.Fatal(err)
	}

	latest, err := m.LatestActiveProductionRelease(ctx, "demo")
	if err != nil || latest.PublicationNumber != 1 {
		t.Fatalf("latest active = %+v err=%v", latest, err)
	}
	if err := m.ActivateStageProductionRelease(ctx, "demo", 2, at); err != nil {
		t.Fatalf("activate release: %v", err)
	}
	latest, err = m.LatestActiveProductionRelease(ctx, "demo")
	if err != nil || latest.PublicationNumber != 2 || latest.IsActive != 1 || !latest.UpdatedAt.Equal(at) {
		t.Fatalf("latest after activate = %+v err=%v", latest, err)
	}
	if rel1After, _ := m.GetStageProductionRelease(ctx, "demo", 1); rel1After.IsActive != 0 {
		t.Fatalf("rel1 still active: %+v", rel1After)
	}
	if err := m.ActivateStageProductionRelease(ctx, "demo", 99, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activate missing err = %v", err)
	}
	still, _ := m.GetStageProductionRelease(ctx, "demo", 2)
	if still.IsActive != 1 {
		t.Fatalf("failed activation changed rows: %+v", still)
	}

	// UpsertActive deactivates others and forces is_active=1.
	rel3 := StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 3,
		Image: "img3", ImageID: "id3", Container: "c3", Status: "ready", IsActive: 0,
		CreatedAt: created.Add(time.Minute),
	}
	if err := m.UpsertActiveStageProductionRelease(ctx, rel3); err != nil {
		t.Fatal(err)
	}
	list, err := m.ListStageProductionReleases(ctx, "demo")
	if err != nil || len(list) != 3 || list[0].PublicationNumber != 3 || list[1].PublicationNumber != 2 || list[2].PublicationNumber != 1 {
		t.Fatalf("list releases = %+v err=%v", list, err)
	}
	if list[0].IsActive != 1 || list[1].IsActive != 0 || list[2].IsActive != 0 {
		t.Fatalf("active flags after upsert active: %+v", list)
	}

	// DeactivateProductionRelease deactivates release + runtime atomically.
	rt := PublicationRuntime{Project: "demo", PublicNumber: 1, DeployNumber: 4, Status: "ready", IsActive: 1, CreatedAt: created}
	if err := m.UpsertPublicationRuntime(ctx, rt); err != nil {
		t.Fatal(err)
	}
	if err := m.DeactivateProductionRelease(ctx, "demo", 9, 3, 4, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deactivate wrong public number err = %v", err)
	}
	if rel3After, _ := m.GetStageProductionRelease(ctx, "demo", 3); rel3After.IsActive != 1 {
		t.Fatalf("failed deactivate changed release: %+v", rel3After)
	}
	if err := m.DeactivateProductionRelease(ctx, "demo", 1, 3, 4, at); err != nil {
		t.Fatalf("deactivate release: %v", err)
	}
	rel3After, _ := m.GetStageProductionRelease(ctx, "demo", 3)
	rtAfter, _ := m.GetPublicationRuntime(ctx, "demo", 1, 4)
	if rel3After.IsActive != 0 || !rel3After.UpdatedAt.Equal(at) || rtAfter.IsActive != 0 || !rtAfter.UpdatedAt.Equal(at) {
		t.Fatalf("deactivate result release=%+v runtime=%+v", rel3After, rtAfter)
	}
}

func TestMemoryProjectMemberTerminalsLifecycle(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

	if list, err := m.ListProjectMemberTerminals(ctx, "demo"); err != nil || len(list) != 0 {
		t.Fatalf("empty list = %+v err=%v", list, err)
	}
	if err := m.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{Project: "", Username: "ana"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty project err = %v", err)
	}
	if err := m.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{Project: "demo", Username: " "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty username err = %v", err)
	}
	if err := m.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{Project: "demo", Username: "bruno", StackID: "s2", UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := m.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{Project: "demo", Username: "ana", StackID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := m.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{Project: "demo", Username: "ana", StackID: "s3", UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	list, err := m.ListProjectMemberTerminals(ctx, "demo")
	if err != nil || len(list) != 3 || list[0].Username != "ana" || list[0].StackID != "s1" ||
		list[1].Username != "ana" || list[1].StackID != "s3" || list[2].Username != "bruno" || !list[2].UpdatedAt.Equal(at) {
		t.Fatalf("list terminals = %+v err=%v", list, err)
	}
	if list[1].TargetJSON != "{}" {
		t.Fatalf("default target_json = %q, want {}", list[1].TargetJSON)
	}
	if err := m.DeleteProjectMemberTerminalRow(ctx, "demo", "ana", "s1"); err != nil {
		t.Fatal(err)
	}
	if list, _ := m.ListProjectMemberTerminals(ctx, "demo"); len(list) != 2 || list[0].Username != "ana" || list[0].StackID != "s3" {
		t.Fatalf("after delete row = %+v", list)
	}
	if err := m.DeleteProjectMemberTerminal(ctx, "demo", "ana"); err != nil {
		t.Fatal(err)
	}
	if list, _ := m.ListProjectMemberTerminals(ctx, "demo"); len(list) != 1 || list[0].Username != "bruno" {
		t.Fatalf("after delete = %+v", list)
	}
	if err := m.DeleteProjectMemberTerminalsForStack(ctx, "demo", "s2"); err != nil {
		t.Fatal(err)
	}
	if list, _ := m.ListProjectMemberTerminals(ctx, "demo"); len(list) != 0 {
		t.Fatalf("after delete stack = %+v", list)
	}
}

func TestMemoryProjectMemberTerminalsReplace(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

	if err := m.ReplaceProjectMemberTerminals(ctx, "demo", []ProjectMemberTerminal{
		{Username: "carla", StackID: "s9"},
		{Username: "diego", StackID: "s10", UpdatedAt: at.Add(time.Hour)},
	}, at); err != nil {
		t.Fatal(err)
	}
	list, err := m.ListProjectMemberTerminals(ctx, "demo")
	if err != nil || len(list) != 2 || list[0].Username != "carla" || list[0].Project != "demo" ||
		!list[0].UpdatedAt.Equal(at) || list[1].Username != "diego" || !list[1].UpdatedAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("replace list = %+v err=%v", list, err)
	}

	// Duplicate usernames fail before any mutation.
	if err := m.ReplaceProjectMemberTerminals(ctx, "demo", []ProjectMemberTerminal{
		{Username: "x"}, {Username: "x"},
	}, at); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate username err = %v", err)
	}
	if err := m.ReplaceProjectMemberTerminals(ctx, "demo", []ProjectMemberTerminal{
		{Project: "other", Username: "y"},
	}, at); !errors.Is(err, ErrInvalid) {
		t.Fatalf("mismatched project err = %v", err)
	}
	if list, _ := m.ListProjectMemberTerminals(ctx, "demo"); len(list) != 2 || list[0].Username != "carla" {
		t.Fatalf("invalid replace changed rows: %+v", list)
	}

	if err := m.ReplaceProjectMemberTerminals(ctx, "demo", nil, at); err != nil {
		t.Fatal(err)
	}
	if list, _ := m.ListProjectMemberTerminals(ctx, "demo"); len(list) != 0 {
		t.Fatalf("empty replace left rows: %+v", list)
	}
	if err := m.DeleteProjectMemberTerminal(ctx, "demo", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("delete empty username err = %v", err)
	}
	if err := m.DeleteProjectMemberTerminalsForStack(ctx, "demo", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("delete empty stack err = %v", err)
	}
}

func TestJSONLRuntimeStateUnsupported(t *testing.T) {
	j, err := OpenJSONL(filepath.Join(tempDir(t), "audit.jsonl"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := []struct {
		name string
		fn   func() error
	}{
		{"GetProjectBaseState", func() error { _, err := j.GetProjectBaseState(ctx, "demo"); return err }},
		{"EnsureProjectBaseState", func() error {
			_, _, err := j.EnsureProjectBaseState(ctx, ProjectBaseState{Project: "demo"})
			return err
		}},
		{"UpsertProjectBaseState", func() error { return j.UpsertProjectBaseState(ctx, ProjectBaseState{Project: "demo"}) }},
		{"SaveProjectBaseSnapshot", func() error {
			return j.SaveProjectBaseSnapshot(ctx, ProjectBaseRevision{Project: "demo", Revision: 1}, ProjectBaseState{Project: "demo"})
		}},
		{"DeleteProjectBase", func() error { return j.DeleteProjectBase(ctx, "demo") }},
		{"GetProjectBaseRevision", func() error { _, err := j.GetProjectBaseRevision(ctx, "demo", 1); return err }},
		{"ListProjectBaseRevisions", func() error { _, err := j.ListProjectBaseRevisions(ctx, "demo", 10); return err }},
		{"InsertProjectBaseRevision", func() error {
			return j.InsertProjectBaseRevision(ctx, ProjectBaseRevision{Project: "demo", Revision: 1})
		}},
		{"GetProjectPreviewState", func() error { _, err := j.GetProjectPreviewState(ctx, "demo"); return err }},
		{"UpsertProjectPreviewState", func() error { return j.UpsertProjectPreviewState(ctx, ProjectPreviewState{Project: "demo"}) }},
		{"UpdateProjectPreviewState", func() error {
			return j.UpdateProjectPreviewState(ctx, ProjectPreviewUpdate{Project: "demo"})
		}},
		{"ListProjectPreviewStates", func() error { _, err := j.ListProjectPreviewStates(ctx, ""); return err }},
		{"GetPublicationRuntime", func() error { _, err := j.GetPublicationRuntime(ctx, "demo", 1, 1); return err }},
		{"UpsertPublicationRuntime", func() error { return j.UpsertPublicationRuntime(ctx, PublicationRuntime{Project: "demo"}) }},
		{"ListPublicationRuntimes", func() error { _, err := j.ListPublicationRuntimes(ctx, "demo"); return err }},
		{"LatestActivePublicationRuntime", func() error { _, err := j.LatestActivePublicationRuntime(ctx, "demo"); return err }},
		{"ActivatePublicationRuntime", func() error { return j.ActivatePublicationRuntime(ctx, "demo", 1, 1, at) }},
		{"DeletePublicationRuntime", func() error { return j.DeletePublicationRuntime(ctx, "demo", 1, 1) }},
		{"GetStageProductionRelease", func() error { _, err := j.GetStageProductionRelease(ctx, "demo", 1); return err }},
		{"UpsertStageProductionRelease", func() error {
			return j.UpsertStageProductionRelease(ctx, StageProductionRelease{Project: "demo"})
		}},
		{"ListStageProductionReleases", func() error { _, err := j.ListStageProductionReleases(ctx, "demo"); return err }},
		{"LatestActiveProductionRelease", func() error { _, err := j.LatestActiveProductionRelease(ctx, "demo"); return err }},
		{"ActivateStageProductionRelease", func() error { return j.ActivateStageProductionRelease(ctx, "demo", 1, at) }},
		{"UpsertActiveStageProductionRelease", func() error {
			return j.UpsertActiveStageProductionRelease(ctx, StageProductionRelease{Project: "demo"})
		}},
		{"DeactivateProductionRelease", func() error {
			return j.DeactivateProductionRelease(ctx, "demo", 1, 1, 1, at)
		}},
		{"ListProjectMemberTerminals", func() error { _, err := j.ListProjectMemberTerminals(ctx, "demo"); return err }},
		{"UpsertProjectMemberTerminal", func() error {
			return j.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{Project: "demo", Username: "ana"})
		}},
		{"DeleteProjectMemberTerminal", func() error { return j.DeleteProjectMemberTerminal(ctx, "demo", "ana") }},
		{"DeleteProjectMemberTerminalRow", func() error {
			return j.DeleteProjectMemberTerminalRow(ctx, "demo", "ana", "st")
		}},
		{"DeleteProjectMemberTerminalsForStack", func() error {
			return j.DeleteProjectMemberTerminalsForStack(ctx, "demo", "st")
		}},
		{"ReplaceProjectMemberTerminals", func() error { return j.ReplaceProjectMemberTerminals(ctx, "demo", nil, at) }},
	}
	for _, tc := range calls {
		if err := tc.fn(); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s err = %v, want ErrUnsupported", tc.name, err)
		}
	}
	if j.Authoritative() {
		t.Fatal("jsonl must not be authoritative")
	}
}

func TestClassifyRuntimeErrors(t *testing.T) {
	cases := map[error]string{
		ErrConflict:    "conflict",
		ErrInvalid:     "invalid_argument",
		ErrUnsupported: "unsupported",
	}
	for err, want := range cases {
		if got := Classify(err); got != want {
			t.Errorf("Classify(%v) = %q, want %q", err, got, want)
		}
	}
}
