package state

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPostgresProjectBaseStateAndSnapshotTransaction(t *testing.T) {
	ctx := context.Background()
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		if strings.Contains(query, "from cloudiff_executor.project_base_state") {
			return psBaseStateCols, [][]driver.Value{{
				"demo", int64(7), "cloudif-p7-base-editor", int64(2), "img", "sha256:abc",
				"node22", "8.3", "t2", "ops",
			}}, nil
		}
		if strings.Contains(query, "from cloudiff_executor.project_base_revisions") {
			return psBaseRevisionCols, [][]driver.Value{{
				"demo", int64(3), "cloudif/project-7:base-r3", "sha256:def",
				"node22", "8.3", "t3", "publication",
			}}, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "insert into cloudiff_executor.project_base_revisions"):
			if len(args) != 8 {
				return nil, fmt.Errorf("revision args = %d", len(args))
			}
			return rowsResult(1), nil
		case strings.Contains(query, "insert into cloudiff_executor.project_base_state"):
			if len(args) != 10 {
				return nil, fmt.Errorf("base state args = %d", len(args))
			}
			return rowsResult(1), nil
		case strings.Contains(query, "delete from cloudiff_executor.project_base_revisions"),
			strings.Contains(query, "delete from cloudiff_executor.project_base_state"):
			return rowsResult(1), nil
		default:
			return nil, fmt.Errorf("unexpected exec %s", query)
		}
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	st, err := p.GetProjectBaseState(ctx, "demo")
	if err != nil || st.CurrentRevision != 2 || st.CurrentImageID != "sha256:abc" || st.UpdatedAt != "t2" {
		t.Fatalf("get base state = %+v err=%v", st, err)
	}
	if len(fake.queries) != 1 || !strings.Contains(fake.queries[0], "where project=$1") || fake.args[0][0].Value != "demo" {
		t.Fatalf("get query = %v args=%v", fake.queries, fake.args)
	}

	st.UpdatedAt = "t3"
	st.CurrentRevision = 3
	if err := p.UpsertProjectBaseState(ctx, st); err != nil {
		t.Fatalf("upsert base state: %v", err)
	}
	if len(fake.execs) != 1 || !strings.Contains(fake.execs[0], "on conflict (project) do update") {
		t.Fatalf("upsert exec = %v", fake.execs)
	}
	if got := fake.execArgs[0][3].Value; got != int64(3) {
		t.Fatalf("upsert revision arg = %v", got)
	}

	rev := ProjectBaseRevision{
		Project: "demo", Revision: 3, Image: "cloudif/project-7:base-r3", ImageID: "sha256:def",
		RuntimeTemplate: "node22", PHPVersion: "8.3", CreatedAt: "t3", CreatedBy: "publication",
	}
	if err := p.SaveProjectBaseSnapshot(ctx, rev, st); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 {
		t.Fatalf("snapshot tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}
	if len(fake.execs) != 3 {
		t.Fatalf("snapshot execs = %d", len(fake.execs))
	}
	if !strings.Contains(fake.execs[1], "insert into cloudiff_executor.project_base_revisions") ||
		!strings.Contains(fake.execs[2], "insert into cloudiff_executor.project_base_state") {
		t.Fatalf("snapshot exec order = %v", fake.execs)
	}
	if fake.execArgs[1][1].Value != int64(3) || fake.execArgs[1][6].Value != "t3" {
		t.Fatalf("snapshot revision args = %v", fake.execArgs[1])
	}

	if err := p.InsertProjectBaseRevision(ctx, rev); err != nil {
		t.Fatalf("insert revision: %v", err)
	}
	if len(fake.execs) != 4 {
		t.Fatalf("insert revision execs = %d", len(fake.execs))
	}
	gotRev, err := p.GetProjectBaseRevision(ctx, "demo", 3)
	if err != nil || gotRev.ImageID != "sha256:def" || gotRev.CreatedBy != "publication" {
		t.Fatalf("get revision = %+v err=%v", gotRev, err)
	}
	revs, err := p.ListProjectBaseRevisions(ctx, "demo", 10)
	if err != nil || len(revs) != 1 || revs[0].Revision != 3 {
		t.Fatalf("list revisions = %+v err=%v", revs, err)
	}
	if a := fake.args[len(fake.args)-1]; len(a) != 2 || a[0].Value != "demo" || a[1].Value != int64(10) {
		t.Fatalf("list revisions args = %v", a)
	}

	if err := p.DeleteProjectBase(ctx, "demo"); err != nil {
		t.Fatalf("delete project base: %v", err)
	}
	if fake.begins != 2 || fake.commits != 2 || fake.rollbacks != 0 {
		t.Fatalf("delete tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}
	if len(fake.execs) != 6 ||
		!strings.Contains(fake.execs[4], "delete from cloudiff_executor.project_base_revisions where project=$1") ||
		!strings.Contains(fake.execs[5], "delete from cloudiff_executor.project_base_state where project=$1") {
		t.Fatalf("delete execs = %v", fake.execs)
	}

	// Validation failures never open a transaction.
	if err := p.SaveProjectBaseSnapshot(ctx,
		ProjectBaseRevision{Project: "demo", Revision: 0},
		ProjectBaseState{Project: "demo"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid snapshot err = %v", err)
	}
	if fake.begins != 2 {
		t.Fatalf("validation opened tx: begins=%d", fake.begins)
	}
}

func TestPostgresEnsureProjectBaseState(t *testing.T) {
	ctx := context.Background()
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		if strings.Contains(query, "from cloudiff_executor.project_base_state") {
			return psBaseStateCols, [][]driver.Value{{
				"demo", int64(7), "ws-old", int64(0), "", "", "node22", "8.3", "t0", "portal",
			}}, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	affected := int64(1)
	exec := func(query string, _ []driver.NamedValue) (driver.Result, error) {
		if !strings.Contains(query, "on conflict (project) do nothing") {
			return nil, fmt.Errorf("unexpected exec %s", query)
		}
		return rowsResult(affected), nil
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	out, created, err := p.EnsureProjectBaseState(ctx, ProjectBaseState{Project: "demo", PublicNumber: 99, WorkspaceContainer: "ws-new"})
	if err != nil || !created || out.PublicNumber != 99 || out.WorkspaceContainer != "ws-new" {
		t.Fatalf("ensure create = %+v created=%v err=%v", out, created, err)
	}
	if len(fake.queries) != 0 {
		t.Fatalf("ensure create ran a query: %v", fake.queries)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 {
		t.Fatalf("ensure create tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}

	affected = 0
	out, created, err = p.EnsureProjectBaseState(ctx, ProjectBaseState{Project: "demo", PublicNumber: 99, WorkspaceContainer: "ws-new"})
	if err != nil || created || out.PublicNumber != 7 || out.WorkspaceContainer != "ws-old" {
		t.Fatalf("ensure existing = %+v created=%v err=%v", out, created, err)
	}
	if len(fake.queries) != 1 || !strings.Contains(fake.queries[0], "where project=$1") {
		t.Fatalf("ensure existing queries = %v", fake.queries)
	}
	if fake.begins != 2 || fake.commits != 2 || fake.rollbacks != 0 {
		t.Fatalf("ensure existing tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}
}

func TestPostgresSaveProjectBaseSnapshotRollsBack(t *testing.T) {
	ctx := context.Background()
	execCalls := 0
	exec := func(query string, _ []driver.NamedValue) (driver.Result, error) {
		execCalls++
		if strings.Contains(query, "project_base_revisions") {
			return rowsResult(1), nil
		}
		return nil, errors.New("boom")
	}
	respond := func(string, []driver.NamedValue) ([]string, [][]driver.Value, error) {
		return nil, nil, errors.New("no query expected")
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	err := p.SaveProjectBaseSnapshot(ctx,
		ProjectBaseRevision{Project: "demo", Revision: 1},
		ProjectBaseState{Project: "demo"})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("snapshot err = %v", err)
	}
	if execCalls != 2 {
		t.Fatalf("exec calls = %d", execCalls)
	}
	if fake.begins != 1 || fake.commits != 0 || fake.rollbacks != 1 {
		t.Fatalf("rollback tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}
}

func TestPostgresSaveProjectBaseSnapshotCommitError(t *testing.T) {
	ctx := context.Background()
	exec := func(string, []driver.NamedValue) (driver.Result, error) { return rowsResult(1), nil }
	respond := func(string, []driver.NamedValue) ([]string, [][]driver.Value, error) {
		return nil, nil, errors.New("no query expected")
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	fake.commitErr = errors.New("commit failed")
	p := NewPostgresWithDB(db)

	err := p.SaveProjectBaseSnapshot(ctx,
		ProjectBaseRevision{Project: "demo", Revision: 1},
		ProjectBaseState{Project: "demo"})
	if err == nil || !strings.Contains(err.Error(), "commit failed") {
		t.Fatalf("snapshot err = %v", err)
	}
	if fake.commits != 1 || fake.rollbacks != 0 {
		t.Fatalf("commit tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}
}

func TestPostgresRuntimeNotFound(t *testing.T) {
	ctx := context.Background()
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "project_base_state"):
			return psBaseStateCols, nil, nil
		case strings.Contains(query, "project_base_revisions"):
			return psBaseRevisionCols, nil, nil
		case strings.Contains(query, "project_preview_state"):
			return psPreviewCols, nil, nil
		case strings.Contains(query, "publication_runtimes"):
			return psRuntimeCols, nil, nil
		case strings.Contains(query, "stage_production_releases"):
			return psReleaseCols, nil, nil
		case strings.Contains(query, "project_member_terminals"):
			return psTerminalCols, nil, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	exec := func(query string, _ []driver.NamedValue) (driver.Result, error) {
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	db, _ := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	if _, err := p.GetProjectBaseState(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("base state err = %v", err)
	}
	if _, err := p.GetProjectBaseRevision(ctx, "x", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revision err = %v", err)
	}
	if _, err := p.GetProjectPreviewState(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("preview err = %v", err)
	}
	if _, err := p.GetPublicationRuntime(ctx, "x", 1, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("runtime err = %v", err)
	}
	if _, err := p.LatestActivePublicationRuntime(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("latest runtime err = %v", err)
	}
	if _, err := p.GetStageProductionRelease(ctx, "x", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("release err = %v", err)
	}
	if _, err := p.LatestActiveProductionRelease(ctx, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("latest release err = %v", err)
	}

	if rows, err := p.ListProjectBaseRevisions(ctx, "x", 10); err != nil || len(rows) != 0 {
		t.Fatalf("revisions = %+v err=%v", rows, err)
	}
	if rows, err := p.ListProjectPreviewStates(ctx, ""); err != nil || len(rows) != 0 {
		t.Fatalf("previews = %+v err=%v", rows, err)
	}
	if rows, err := p.ListPublicationRuntimes(ctx, "x"); err != nil || len(rows) != 0 {
		t.Fatalf("runtimes = %+v err=%v", rows, err)
	}
	if rows, err := p.ListStageProductionReleases(ctx, "x"); err != nil || len(rows) != 0 {
		t.Fatalf("releases = %+v err=%v", rows, err)
	}
	if rows, err := p.ListProjectMemberTerminals(ctx, "x"); err != nil || len(rows) != 0 {
		t.Fatalf("terminals = %+v err=%v", rows, err)
	}
}

func TestPostgresProjectPreviewState(t *testing.T) {
	ctx := context.Background()
	affected := int64(1)
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "where status=$1"):
			return psPreviewCols, [][]driver.Value{previewRow("demo", "online")}, nil
		case strings.Contains(query, "where project=$1"):
			return psPreviewCols, [][]driver.Value{previewRow("demo", "online")}, nil
		case strings.Contains(query, "from cloudiff_executor.project_preview_state"):
			return psPreviewCols, [][]driver.Value{
				previewRow("demo", "online"),
				previewRow("other", "unhealthy"),
			}, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "insert into cloudiff_executor.project_preview_state"):
			if len(args) != 19 {
				return nil, fmt.Errorf("preview args = %d", len(args))
			}
			if !strings.Contains(query, "on conflict (project) do update") {
				return nil, fmt.Errorf("missing preview conflict clause")
			}
			return rowsResult(1), nil
		case strings.Contains(query, "update cloudiff_executor.project_preview_state"):
			if len(args) != 10 {
				return nil, fmt.Errorf("preview update args = %d", len(args))
			}
			if !strings.Contains(query, "git_branch=case when") {
				return nil, fmt.Errorf("missing branch preservation clause")
			}
			return rowsResult(affected), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	st, err := p.GetProjectPreviewState(ctx, "demo")
	if err != nil || st.StackID != "st1" || st.GitBranch != "main" || st.EnvironmentRevision != 2 {
		t.Fatalf("get preview = %+v err=%v", st, err)
	}

	if err := p.UpsertProjectPreviewState(ctx, ProjectPreviewState{Project: "demo", UpdatedAt: "t"}); err != nil {
		t.Fatalf("upsert preview: %v", err)
	}
	a := fake.execArgs[0]
	if a[2].Value != int64(1) || a[6].Value != "{}" || a[9].Value != "unknown" || a[14].Value != "t" {
		t.Fatalf("preview upsert defaults args = %v", a)
	}

	if err := p.UpdateProjectPreviewState(ctx, ProjectPreviewUpdate{
		Project: "demo", Status: "online", GitSyncStatus: "synced", GitSyncMessage: "ok",
		GitHead: "abc", EnvironmentRevision: 2, EnvironmentDigest: "d2", UpdatedBy: "portal",
	}); err != nil {
		t.Fatalf("update preview: %v", err)
	}
	u := fake.execArgs[1]
	if u[0].Value != "demo" || u[5].Value != "" || u[9].Value != "portal" {
		t.Fatalf("preview update args = %v", u)
	}
	if ts, ok := u[8].Value.(string); !ok || ts == "" {
		t.Fatalf("preview update timestamp = %v", u[8].Value)
	}

	affected = 0
	if err := p.UpdateProjectPreviewState(ctx, ProjectPreviewUpdate{Project: "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing preview err = %v", err)
	}
	affected = 1

	one, err := p.ListProjectPreviewStates(ctx, "online")
	if err != nil || len(one) != 1 || one[0].Project != "demo" {
		t.Fatalf("list preview online = %+v err=%v", one, err)
	}
	lastArgs := fake.args[len(fake.args)-1]
	if len(lastArgs) != 1 || lastArgs[0].Value != "online" {
		t.Fatalf("list preview status args = %v", lastArgs)
	}
	all, err := p.ListProjectPreviewStates(ctx, "")
	if err != nil || len(all) != 2 || all[0].Project != "demo" || all[1].Project != "other" {
		t.Fatalf("list preview all = %+v err=%v", all, err)
	}
	if lastArgs := fake.args[len(fake.args)-1]; len(lastArgs) != 0 {
		t.Fatalf("list preview all args = %v", lastArgs)
	}
}

func TestPostgresPublicationRuntimes(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "order by deploy_number desc limit 1"):
			return psRuntimeCols, [][]driver.Value{runtimeRow("demo", 1, 5, "ready", 1, created, at)}, nil
		case strings.Contains(query, "order by deploy_number, public_number"):
			return psRuntimeCols, [][]driver.Value{
				runtimeRow("demo", 1, 4, "failed", 1, created, at),
				runtimeRow("demo", 1, 5, "ready", 1, created, at),
			}, nil
		case strings.Contains(query, "from cloudiff_executor.publication_runtimes"):
			return psRuntimeCols, [][]driver.Value{runtimeRow("demo", 1, 4, "failed", 1, created, at)}, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	affectedTarget := int64(1)
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "insert into cloudiff_executor.publication_runtimes"):
			if len(args) != 12 {
				return nil, fmt.Errorf("runtime args = %d", len(args))
			}
			if !strings.Contains(query, "on conflict (project, public_number, deploy_number) do update") {
				return nil, fmt.Errorf("missing runtime conflict clause")
			}
			return rowsResult(1), nil
		case strings.Contains(query, "set is_active=0"):
			return rowsResult(2), nil
		case strings.Contains(query, "set is_active=1"):
			return rowsResult(affectedTarget), nil
		case strings.Contains(query, "delete from cloudiff_executor.publication_runtimes"):
			return rowsResult(1), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	got, err := p.GetPublicationRuntime(ctx, "demo", 1, 4)
	if err != nil || got.DeployNumber != 4 || got.IsActive != 1 || !got.CreatedAt.Equal(created) {
		t.Fatalf("get runtime = %+v err=%v", got, err)
	}

	rt := PublicationRuntime{
		Project: "demo", PublicNumber: 1, DeployNumber: 4, StackID: "s1",
		StackName: "cloudif-p1-d4", Container: "c", Image: "img", ImageID: "id",
		Status: "failed", IsActive: 5, CreatedAt: created,
	}
	if err := p.UpsertPublicationRuntime(ctx, rt); err != nil {
		t.Fatalf("upsert runtime: %v", err)
	}
	if len(fake.execs) != 1 || !strings.Contains(fake.execs[0], "on conflict (project, public_number, deploy_number) do update") {
		t.Fatalf("upsert runtime exec = %v", fake.execs)
	}
	if a := fake.execArgs[0]; a[9].Value != int64(1) || a[10].Value != created || a[11].Value != created {
		t.Fatalf("upsert runtime args = %v", a)
	}

	list, err := p.ListPublicationRuntimes(ctx, "demo")
	if err != nil || len(list) != 2 || list[0].DeployNumber != 4 || list[1].DeployNumber != 5 {
		t.Fatalf("list runtimes = %+v err=%v", list, err)
	}
	if !strings.Contains(fake.queries[len(fake.queries)-1], "order by deploy_number, public_number") {
		t.Fatalf("list runtime query = %v", fake.queries)
	}

	latest, err := p.LatestActivePublicationRuntime(ctx, "demo")
	if err != nil || latest.DeployNumber != 5 {
		t.Fatalf("latest runtime = %+v err=%v", latest, err)
	}
	if q := fake.queries[len(fake.queries)-1]; !strings.Contains(q, "is_active=1 and status='ready'") ||
		!strings.Contains(q, "order by deploy_number desc limit 1") {
		t.Fatalf("latest runtime query = %v", q)
	}

	before := len(fake.execs)
	if err := p.ActivatePublicationRuntime(ctx, "demo", 1, 4, at); err != nil {
		t.Fatalf("activate runtime: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 {
		t.Fatalf("activate tx begins=%d commits=%d rollbacks=%d", fake.begins, fake.commits, fake.rollbacks)
	}
	if len(fake.execs) != before+2 {
		t.Fatalf("activate execs = %v", fake.execs[before:])
	}
	if !strings.Contains(fake.execs[before], "set is_active=0, updated_at=$2 where project=$1") ||
		!strings.Contains(fake.execs[before+1], "where project=$1 and public_number=$2 and deploy_number=$3") {
		t.Fatalf("activate queries = %v", fake.execs[before:])
	}
	if a := fake.execArgs[before+1]; a[0].Value != "demo" || a[1].Value != int64(1) || a[2].Value != int64(4) || a[3].Value != at {
		t.Fatalf("activate args = %v", a)
	}

	if err := p.DeletePublicationRuntime(ctx, "demo", 1, 5); err != nil {
		t.Fatalf("delete runtime: %v", err)
	}
	if q := fake.execs[len(fake.execs)-1]; !strings.Contains(q, "delete from cloudiff_executor.publication_runtimes") {
		t.Fatalf("delete runtime query = %v", q)
	}

	// Missing target must roll back the deactivation.
	affectedTarget = 0
	before = len(fake.execs)
	if err := p.ActivatePublicationRuntime(ctx, "demo", 9, 9, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activate missing err = %v", err)
	}
	if len(fake.execs) != before+2 || fake.begins != 2 || fake.commits != 1 || fake.rollbacks != 1 {
		t.Fatalf("activate missing state execs=%d begins=%d commits=%d rollbacks=%d",
			len(fake.execs), fake.begins, fake.commits, fake.rollbacks)
	}
}

func TestPostgresStageProductionReleaseReadsAndUpsert(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	updated := created.Add(time.Hour)
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "order by publication_number desc limit 1"):
			return psReleaseCols, [][]driver.Value{releaseRow("demo", 1, 2, int64(10), nil, 1, created, updated)}, nil
		case strings.Contains(query, "order by publication_number desc"):
			return psReleaseCols, [][]driver.Value{
				releaseRow("demo", 1, 2, int64(10), nil, 1, created, updated),
				releaseRow("demo", 1, 1, nil, nil, 0, created, updated),
			}, nil
		case strings.Contains(query, "from cloudiff_executor.stage_production_releases"):
			return psReleaseCols, [][]driver.Value{releaseRow("demo", 1, 2, int64(10), int64(7), 1, created, updated)}, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "insert into cloudiff_executor.stage_production_releases") {
			if len(args) != 15 {
				return nil, fmt.Errorf("release args = %d", len(args))
			}
			if !strings.Contains(query, "on conflict (project, publication_number) do update") {
				return nil, fmt.Errorf("missing release conflict clause")
			}
			return rowsResult(1), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	got, err := p.GetStageProductionRelease(ctx, "demo", 2)
	if err != nil || got.CandidateNumber == nil || *got.CandidateNumber != 10 ||
		got.DeployNumber == nil || *got.DeployNumber != 7 {
		t.Fatalf("get release = %+v err=%v", got, err)
	}

	list, err := p.ListStageProductionReleases(ctx, "demo")
	if err != nil || len(list) != 2 || list[0].PublicationNumber != 2 || list[1].PublicationNumber != 1 {
		t.Fatalf("list releases = %+v err=%v", list, err)
	}
	if list[0].CandidateNumber == nil || *list[0].CandidateNumber != 10 || list[0].DeployNumber != nil {
		t.Fatalf("nullable release fields = %+v", list[0])
	}
	if !strings.Contains(fake.queries[len(fake.queries)-1], "order by publication_number desc") {
		t.Fatalf("list release query = %v", fake.queries)
	}

	latest, err := p.LatestActiveProductionRelease(ctx, "demo")
	if err != nil || latest.PublicationNumber != 2 || latest.DeployNumber != nil {
		t.Fatalf("latest active release = %+v err=%v", latest, err)
	}
	if q := fake.queries[len(fake.queries)-1]; !strings.Contains(q, "is_active=1 and status='ready'") ||
		!strings.Contains(q, "order by publication_number desc limit 1") {
		t.Fatalf("latest release query = %v", q)
	}

	rel := StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 3,
		Image: "img3", ImageID: "id3", Container: "c3", Status: "ready", IsActive: 0,
		CreatedAt: created,
	}
	if err := p.UpsertStageProductionRelease(ctx, rel); err != nil {
		t.Fatalf("upsert release: %v", err)
	}
	a := fake.execArgs[0]
	if a[3].Value != nil || a[4].Value != nil || a[9].Value != int64(0) ||
		a[10].Value != int64(0) || a[11].Value != "" || a[12].Value != "" ||
		a[13].Value != created || a[14].Value != created {
		t.Fatalf("upsert release args = %v", a)
	}
}

func TestPostgresStageReleaseActivationTransactions(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	targetAffected := int64(1)
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "insert into cloudiff_executor.stage_production_releases"):
			if len(args) != 15 {
				return nil, fmt.Errorf("release args = %d", len(args))
			}
			return rowsResult(1), nil
		case strings.Contains(query, "stage_production_releases set is_active=1"):
			return rowsResult(targetAffected), nil
		case strings.Contains(query, "stage_production_releases set is_active=0"):
			return rowsResult(2), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	respond := func(string, []driver.NamedValue) ([]string, [][]driver.Value, error) {
		return nil, nil, errors.New("no query expected")
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	if err := p.ActivateStageProductionRelease(ctx, "demo", 2, at); err != nil {
		t.Fatalf("activate release: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 || len(fake.execs) != 2 {
		t.Fatalf("activate tx begins=%d commits=%d rollbacks=%d execs=%d",
			fake.begins, fake.commits, fake.rollbacks, len(fake.execs))
	}
	if !strings.Contains(fake.execs[0], "set is_active=0, updated_at=$2 where project=$1") ||
		!strings.Contains(fake.execs[1], "set is_active=1, updated_at=$3") {
		t.Fatalf("activate queries = %v", fake.execs)
	}
	if a := fake.execArgs[1]; a[0].Value != "demo" || a[1].Value != int64(2) || a[2].Value != at {
		t.Fatalf("activate args = %v", a)
	}

	targetAffected = 0
	if err := p.ActivateStageProductionRelease(ctx, "demo", 9, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activate missing err = %v", err)
	}
	if fake.begins != 2 || fake.commits != 1 || fake.rollbacks != 1 {
		t.Fatalf("activate missing tx begins=%d commits=%d rollbacks=%d",
			fake.begins, fake.commits, fake.rollbacks)
	}

	targetAffected = 1
	rel := StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 3,
		Image: "img3", ImageID: "id3", Container: "c3", Status: "ready", IsActive: 0,
		CreatedAt: created,
	}
	if err := p.UpsertActiveStageProductionRelease(ctx, rel); err != nil {
		t.Fatalf("upsert active release: %v", err)
	}
	if fake.begins != 3 || fake.commits != 2 || fake.rollbacks != 1 || len(fake.execs) != 6 {
		t.Fatalf("upsert active tx begins=%d commits=%d rollbacks=%d execs=%d",
			fake.begins, fake.commits, fake.rollbacks, len(fake.execs))
	}
	if !strings.Contains(fake.execs[4], "set is_active=0") ||
		!strings.Contains(fake.execs[5], "insert into cloudiff_executor.stage_production_releases") {
		t.Fatalf("upsert active queries = %v", fake.execs[4:])
	}
	if a := fake.execArgs[5]; a[9].Value != int64(1) || a[14].Value != created {
		t.Fatalf("upsert active args = %v", a)
	}
}

func TestPostgresDeactivateProductionRelease(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	releaseAffected := int64(1)
	exec := func(query string, _ []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "stage_production_releases set is_active=0"):
			return rowsResult(releaseAffected), nil
		case strings.Contains(query, "publication_runtimes set is_active=0"):
			return rowsResult(1), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	respond := func(string, []driver.NamedValue) ([]string, [][]driver.Value, error) {
		return nil, nil, errors.New("no query expected")
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	releaseAffected = 0
	if err := p.DeactivateProductionRelease(ctx, "demo", 1, 3, 4, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deactivate missing err = %v", err)
	}
	if len(fake.execs) != 1 || fake.begins != 1 || fake.commits != 0 || fake.rollbacks != 1 {
		t.Fatalf("deactivate missing execs=%d begins=%d commits=%d rollbacks=%d",
			len(fake.execs), fake.begins, fake.commits, fake.rollbacks)
	}

	releaseAffected = 1
	if err := p.DeactivateProductionRelease(ctx, "demo", 1, 3, 4, at); err != nil {
		t.Fatalf("deactivate release: %v", err)
	}
	if len(fake.execs) != 3 || fake.begins != 2 || fake.commits != 1 || fake.rollbacks != 1 {
		t.Fatalf("deactivate tx execs=%d begins=%d commits=%d rollbacks=%d",
			len(fake.execs), fake.begins, fake.commits, fake.rollbacks)
	}
	if !strings.Contains(fake.execs[1], "where project=$1 and public_number=$2 and publication_number=$3") ||
		!strings.Contains(fake.execs[2], "where project=$1 and public_number=$2 and deploy_number=$3") {
		t.Fatalf("deactivate queries = %v", fake.execs[1:])
	}
	if a := fake.execArgs[1]; a[0].Value != "demo" || a[1].Value != int64(1) || a[2].Value != int64(3) || a[3].Value != at {
		t.Fatalf("deactivate release args = %v", a)
	}
	if a := fake.execArgs[2]; a[0].Value != "demo" || a[1].Value != int64(1) || a[2].Value != int64(4) || a[3].Value != at {
		t.Fatalf("deactivate runtime args = %v", a)
	}

	// deployNumber == 0 leaves publication_runtimes untouched.
	if err := p.DeactivateProductionRelease(ctx, "demo", 1, 3, 0, at); err != nil {
		t.Fatalf("deactivate release without deploy: %v", err)
	}
	if len(fake.execs) != 4 || fake.begins != 3 || fake.commits != 2 {
		t.Fatalf("deactivate no-deploy execs=%d begins=%d commits=%d",
			len(fake.execs), fake.begins, fake.commits)
	}
}

func TestPostgresProjectMemberTerminals(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	respond := func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		if strings.Contains(query, "from cloudiff_executor.project_member_terminals") {
			return psTerminalCols, [][]driver.Value{
				{"demo", "ana", "s1", "cloudif-demo-ana", `{"type":"Stack"}`, at},
				{"demo", "bruno", "s2", "cloudif-demo-bruno", "{}", at},
			}, nil
		}
		return nil, nil, fmt.Errorf("unexpected query %s", query)
	}
	failInsert := false
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "insert into cloudiff_executor.project_member_terminals"):
			if len(args) != 6 {
				return nil, fmt.Errorf("terminal args = %d", len(args))
			}
			if failInsert {
				return nil, errors.New("insert failed")
			}
			return rowsResult(1), nil
		case strings.Contains(query, "delete from cloudiff_executor.project_member_terminals where project=$1 and username=$2 and stack_id=$3"):
			return rowsResult(1), nil
		case strings.Contains(query, "delete from cloudiff_executor.project_member_terminals where project=$1 and username=$2"):
			return rowsResult(1), nil
		case strings.Contains(query, "delete from cloudiff_executor.project_member_terminals where project=$1 and stack_id=$2"):
			return rowsResult(1), nil
		case strings.Contains(query, "delete from cloudiff_executor.project_member_terminals where project=$1"):
			return rowsResult(1), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	list, err := p.ListProjectMemberTerminals(ctx, "demo")
	if err != nil || len(list) != 2 || list[0].Username != "ana" || list[0].Terminal != "cloudif-demo-ana" ||
		list[0].TargetJSON != `{"type":"Stack"}` || list[1].Username != "bruno" {
		t.Fatalf("list terminals = %+v err=%v", list, err)
	}
	if !strings.Contains(fake.queries[0], "order by username, stack_id") {
		t.Fatalf("list terminals query = %v", fake.queries)
	}

	if err := p.UpsertProjectMemberTerminal(ctx, ProjectMemberTerminal{
		Project: "demo", Username: "carla", StackID: "s9", Terminal: "cloudif-demo-carla", TargetJSON: `{"type":"Stack","params":{"stack":"s9","service":"web"}}`,
	}); err != nil {
		t.Fatalf("upsert terminal: %v", err)
	}
	if len(fake.execs) != 1 || !strings.Contains(fake.execs[0], "on conflict (project, username, stack_id) do update") ||
		!strings.Contains(fake.execs[0], "terminal=excluded.terminal, target_json=excluded.target_json") {
		t.Fatalf("upsert terminal execs = %v", fake.execs)
	}
	if len(fake.execArgs[0]) != 6 || fake.execArgs[0][3].Value != "cloudif-demo-carla" ||
		fake.execArgs[0][4].Value != `{"type":"Stack","params":{"stack":"s9","service":"web"}}` {
		t.Fatalf("upsert terminal args = %v", fake.execArgs[0])
	}
	if ts, ok := fake.execArgs[0][5].Value.(time.Time); !ok || ts.IsZero() {
		t.Fatalf("upsert terminal timestamp = %v", fake.execArgs[0][5].Value)
	}
	if err := p.DeleteProjectMemberTerminal(ctx, "demo", "carla"); err != nil {
		t.Fatalf("delete terminal: %v", err)
	}
	if err := p.DeleteProjectMemberTerminalRow(ctx, "demo", "carla", "s9"); err != nil {
		t.Fatalf("delete terminal row: %v", err)
	}
	if err := p.DeleteProjectMemberTerminalsForStack(ctx, "demo", "s9"); err != nil {
		t.Fatalf("delete terminals for stack: %v", err)
	}
	if len(fake.execs) != 4 {
		t.Fatalf("terminal cleanup execs = %d", len(fake.execs))
	}

	// Duplicate (username, stack_id) pairs fail before any DB call.
	if err := p.ReplaceProjectMemberTerminals(ctx, "demo", []ProjectMemberTerminal{
		{Username: "x"}, {Username: "x"},
	}, at); !errors.Is(err, ErrConflict) {
		t.Fatalf("replace duplicate err = %v", err)
	}
	if fake.begins != 0 || len(fake.execs) != 4 {
		t.Fatalf("duplicate replace touched DB: begins=%d execs=%d", fake.begins, len(fake.execs))
	}

	// Same username on different stacks is allowed by the 0004 primary key.
	if err := p.ReplaceProjectMemberTerminals(ctx, "demo", []ProjectMemberTerminal{
		{Username: "carla", StackID: "s9", Terminal: "cloudif-demo-carla", TargetJSON: `{"stack":"s9"}`},
		{Username: "carla", StackID: "s10", Terminal: "cloudif-demo-carla", TargetJSON: `{"stack":"s10"}`},
	}, at); err != nil {
		t.Fatalf("replace terminals: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 || len(fake.execs) != 7 {
		t.Fatalf("replace tx begins=%d commits=%d rollbacks=%d execs=%d",
			fake.begins, fake.commits, fake.rollbacks, len(fake.execs))
	}
	if !strings.Contains(fake.execs[4], "delete from cloudiff_executor.project_member_terminals where project=$1") ||
		!strings.Contains(fake.execs[5], "insert into cloudiff_executor.project_member_terminals") ||
		!strings.Contains(fake.execs[6], "insert into cloudiff_executor.project_member_terminals") {
		t.Fatalf("replace execs = %v", fake.execs[4:])
	}
	if a := fake.execArgs[5]; a[0].Value != "demo" || a[1].Value != "carla" || a[2].Value != "s9" ||
		a[3].Value != "cloudif-demo-carla" || a[4].Value != `{"stack":"s9"}` || a[5].Value != at {
		t.Fatalf("replace insert args = %v", a)
	}
	if a := fake.execArgs[6]; a[1].Value != "carla" || a[2].Value != "s10" {
		t.Fatalf("replace second insert args = %v", a)
	}

	// A failed insert rolls the whole replacement back.
	failInsert = true
	if err := p.ReplaceProjectMemberTerminals(ctx, "demo", []ProjectMemberTerminal{
		{Username: "erin", StackID: "s11"},
	}, at); err == nil {
		t.Fatal("expected replace insert failure")
	}
	if fake.begins != 2 || fake.commits != 1 || fake.rollbacks != 1 {
		t.Fatalf("replace rollback tx begins=%d commits=%d rollbacks=%d",
			fake.begins, fake.commits, fake.rollbacks)
	}
}

func TestPostgresApplyProductionReleaseActivation(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	at := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	exec := func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "insert into cloudiff_executor.stage_production_releases"):
			if len(args) != 15 {
				return nil, fmt.Errorf("release args = %d", len(args))
			}
			if !strings.Contains(query, "environment_revision=excluded.environment_revision") ||
				!strings.Contains(query, "environment_digest=excluded.environment_digest") {
				return nil, fmt.Errorf("missing environment columns in %s", query)
			}
			return rowsResult(1), nil
		case strings.Contains(query, "stage_production_releases set is_active=0"):
			return rowsResult(2), nil
		case strings.Contains(query, "publication_runtimes") && strings.Contains(query, "is_active=case when deploy_number=$2"):
			return rowsResult(2), nil
		case strings.Contains(query, "integrations set public_number=$2, active_deploy=$3"):
			return rowsResult(1), nil
		}
		return nil, fmt.Errorf("unexpected exec %s", query)
	}
	respond := func(string, []driver.NamedValue) ([]string, [][]driver.Value, error) {
		return nil, nil, errors.New("no query expected")
	}
	db, fake := newRuntimeFakeDB(t, respond, exec)
	p := NewPostgresWithDB(db)

	cand, dep := 10, 5
	rel := StageProductionRelease{
		Project: "demo", PublicNumber: 1, PublicationNumber: 3, CandidateNumber: &cand, DeployNumber: &dep,
		Image: "img3", ImageID: "id3", Container: "c3", Status: "ready", IsActive: 0,
		EnvironmentRevision: 4, EnvironmentDigest: "digest-4", CreatedBy: "ana",
		CreatedAt: created, UpdatedAt: at,
	}
	if err := p.ApplyProductionReleaseActivation(ctx, rel, "2026-01-02T10:00:00-0300"); err != nil {
		t.Fatalf("apply activation: %v", err)
	}
	if fake.begins != 1 || fake.commits != 1 || fake.rollbacks != 0 || len(fake.execs) != 4 {
		t.Fatalf("apply tx begins=%d commits=%d rollbacks=%d execs=%d",
			fake.begins, fake.commits, fake.rollbacks, len(fake.execs))
	}
	if !strings.Contains(fake.execs[0], "stage_production_releases set is_active=0") ||
		!strings.Contains(fake.execs[1], "insert into cloudiff_executor.stage_production_releases") ||
		!strings.Contains(fake.execs[2], "publication_runtimes") || !strings.Contains(fake.execs[2], "is_active=case when deploy_number=$2") ||
		!strings.Contains(fake.execs[3], "integrations set public_number=$2, active_deploy=$3") {
		t.Fatalf("apply execs = %v", fake.execs)
	}
	if a := fake.execArgs[2]; a[0].Value != "demo" || a[1].Value != int64(5) || a[2].Value != at {
		t.Fatalf("runtime switch args = %v", a)
	}
	if a := fake.execArgs[3]; a[0].Value != "demo" || a[1].Value != int64(1) || a[2].Value != int64(5) ||
		a[3].Value != "2026-01-02T10:00:00-0300" {
		t.Fatalf("integration args = %v", a)
	}
	if a := fake.execArgs[1]; a[9].Value != int64(1) || a[10].Value != int64(4) ||
		a[11].Value != "digest-4" || a[12].Value != "ana" || a[14].Value != at {
		t.Fatalf("release args = %v", a)
	}
}
