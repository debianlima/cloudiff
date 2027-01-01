package agent

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"cloudiff.local/agents/forja-agent/internal/forgejo"
	"cloudiff.local/agents/forja-agent/internal/gitcli"
	"cloudiff.local/agents/forja-agent/internal/identity"
	"cloudiff.local/agents/forja-agent/internal/komodo"
)

// fakeForgejo implements every Forgejo interface. Each method has an optional
// function override; the default mirrors a healthy but empty Forgejo.
type fakeForgejo struct {
	versionFn            func(context.Context) (map[string]any, int, error)
	orgExistsFn          func(context.Context, string) (bool, int, error)
	createOrgFn          func(context.Context, string) (int, error)
	userExistsFn         func(context.Context, string) (forgejo.User, int, error)
	repoFn               func(context.Context, string, string) (forgejo.Repo, int, error)
	createUserRepoFn     func(context.Context, string, forgejo.CreateRepoInput) (forgejo.Repo, int, error)
	createOrgRepoFn      func(context.Context, string, forgejo.CreateRepoInput) (forgejo.Repo, int, error)
	createOwnRepoFn      func(context.Context, forgejo.CreateRepoInput) (forgejo.Repo, int, error)
	renameRepoFn         func(context.Context, string, string, string) (int, error)
	updateDefaultFn      func(context.Context, string, string, string) (int, error)
	deleteRepoFn         func(context.Context, string, string) (int, error)
	listHooksFn          func(context.Context, string, string) ([]forgejo.Hook, int, error)
	createHookFn         func(context.Context, string, string, forgejo.HookInput) (forgejo.Hook, int, error)
	updateHookFn         func(context.Context, string, string, int64, forgejo.HookInput) (forgejo.Hook, int, error)
	commitExistsFn       func(context.Context, string, string, string) (int, error)
	dirFn                func(context.Context, string, string, string, string) ([]forgejo.ContentEntry, int, error)
	releaseByTagFn       func(context.Context, string, string, string) (forgejo.Release, int, error)
	createReleaseFn      func(context.Context, string, string, forgejo.ReleaseInput) (forgejo.Release, int, error)
	updateReleaseFn      func(context.Context, string, string, int64, forgejo.ReleaseUpdate) (forgejo.Release, int, error)
	listPullsFn          func(context.Context, string, string, string, int) ([]forgejo.Pull, int, error)
	pullFn               func(context.Context, string, string, int) (forgejo.Pull, int, error)
	createPullFn         func(context.Context, string, string, string, string, string, string, bool) (forgejo.Pull, int, error)
	updatePullFn         func(context.Context, string, string, int, map[string]any) (forgejo.Pull, int, error)
	mergePullFn          func(context.Context, string, string, int, map[string]any) (int, error)
	mergeStatusFn        func(context.Context, string, string, int) (int, error)
	branchFn             func(context.Context, string, string, string) (int, error)
	createBranchFn       func(context.Context, string, string, string, string) (int, error)
	deleteBranchFn       func(context.Context, string, string, string) (int, error)
	collaboratorFn       func(context.Context, string, string, string) (int, error)
	addCollaboratorFn    func(context.Context, string, string, string, string) (int, error)
	removeCollaboratorFn func(context.Context, string, string, string) (int, error)
	searchUsersFn        func(context.Context, string, int) ([]forgejo.User, int, error)
	fileFn               func(context.Context, string, string, string, string) (forgejo.File, int, error)
	createFileFn         func(context.Context, string, string, string, string, []byte, string) (map[string]any, int, error)
	putFileBytesFn       func(context.Context, string, string, string, string, []byte, string, string) (map[string]any, int, error)
	deleteFileFn         func(context.Context, string, string, string, string, string, string) (map[string]any, int, error)
	archiveFn            func(context.Context, string, string, string) (*http.Response, error)
}

func (f *fakeForgejo) Version(ctx context.Context) (map[string]any, int, error) {
	if f.versionFn != nil {
		return f.versionFn(ctx)
	}
	return map[string]any{"version": "15.0.0"}, 200, nil
}

func (f *fakeForgejo) OrgExists(ctx context.Context, owner string) (bool, int, error) {
	if f.orgExistsFn != nil {
		return f.orgExistsFn(ctx, owner)
	}
	return false, 404, nil
}

func (f *fakeForgejo) CreateOrg(ctx context.Context, owner string) (int, error) {
	if f.createOrgFn != nil {
		return f.createOrgFn(ctx, owner)
	}
	return 201, nil
}

func (f *fakeForgejo) UserExists(ctx context.Context, login string) (forgejo.User, int, error) {
	if f.userExistsFn != nil {
		return f.userExistsFn(ctx, login)
	}
	return forgejo.User{Login: login}, 200, nil
}

func (f *fakeForgejo) Repo(ctx context.Context, owner, repo string) (forgejo.Repo, int, error) {
	if f.repoFn != nil {
		return f.repoFn(ctx, owner, repo)
	}
	return forgejo.Repo{}, 404, nil
}

func (f *fakeForgejo) CreateUserRepo(ctx context.Context, owner string, in forgejo.CreateRepoInput) (forgejo.Repo, int, error) {
	if f.createUserRepoFn != nil {
		return f.createUserRepoFn(ctx, owner, in)
	}
	return forgejo.Repo{Name: in.Name, FullName: owner + "/" + in.Name, HTMLURL: "https://git/" + owner + "/" + in.Name}, 201, nil
}

func (f *fakeForgejo) CreateOrgRepo(ctx context.Context, owner string, in forgejo.CreateRepoInput) (forgejo.Repo, int, error) {
	if f.createOrgRepoFn != nil {
		return f.createOrgRepoFn(ctx, owner, in)
	}
	return forgejo.Repo{Name: in.Name, FullName: owner + "/" + in.Name}, 201, nil
}

func (f *fakeForgejo) CreateOwnRepo(ctx context.Context, in forgejo.CreateRepoInput) (forgejo.Repo, int, error) {
	if f.createOwnRepoFn != nil {
		return f.createOwnRepoFn(ctx, in)
	}
	return forgejo.Repo{Name: in.Name, FullName: in.Name}, 201, nil
}

func (f *fakeForgejo) RenameRepo(ctx context.Context, owner, repo, newName string) (int, error) {
	if f.renameRepoFn != nil {
		return f.renameRepoFn(ctx, owner, repo, newName)
	}
	return 200, nil
}

func (f *fakeForgejo) UpdateDefaultBranch(ctx context.Context, owner, repo, branch string) (int, error) {
	if f.updateDefaultFn != nil {
		return f.updateDefaultFn(ctx, owner, repo, branch)
	}
	return 200, nil
}

func (f *fakeForgejo) DeleteRepo(ctx context.Context, owner, repo string) (int, error) {
	if f.deleteRepoFn != nil {
		return f.deleteRepoFn(ctx, owner, repo)
	}
	return 204, nil
}

func (f *fakeForgejo) ListHooks(ctx context.Context, owner, repo string) ([]forgejo.Hook, int, error) {
	if f.listHooksFn != nil {
		return f.listHooksFn(ctx, owner, repo)
	}
	return nil, 200, nil
}

func (f *fakeForgejo) CreateHook(ctx context.Context, owner, repo string, in forgejo.HookInput) (forgejo.Hook, int, error) {
	if f.createHookFn != nil {
		return f.createHookFn(ctx, owner, repo, in)
	}
	return forgejo.Hook{ID: 11, Type: in.Type, Config: in.Config}, 201, nil
}

func (f *fakeForgejo) UpdateHook(ctx context.Context, owner, repo string, id int64, in forgejo.HookInput) (forgejo.Hook, int, error) {
	if f.updateHookFn != nil {
		return f.updateHookFn(ctx, owner, repo, id, in)
	}
	return forgejo.Hook{ID: id, Type: in.Type, Config: in.Config}, 200, nil
}

func (f *fakeForgejo) CommitExists(ctx context.Context, owner, repo, ref string) (int, error) {
	if f.commitExistsFn != nil {
		return f.commitExistsFn(ctx, owner, repo, ref)
	}
	return 200, nil
}

func (f *fakeForgejo) Dir(ctx context.Context, owner, repo, path, ref string) ([]forgejo.ContentEntry, int, error) {
	if f.dirFn != nil {
		return f.dirFn(ctx, owner, repo, path, ref)
	}
	return nil, 404, nil
}

func (f *fakeForgejo) ReleaseByTag(ctx context.Context, owner, repo, tag string) (forgejo.Release, int, error) {
	if f.releaseByTagFn != nil {
		return f.releaseByTagFn(ctx, owner, repo, tag)
	}
	return forgejo.Release{}, 404, nil
}

func (f *fakeForgejo) CreateRelease(ctx context.Context, owner, repo string, in forgejo.ReleaseInput) (forgejo.Release, int, error) {
	if f.createReleaseFn != nil {
		return f.createReleaseFn(ctx, owner, repo, in)
	}
	return forgejo.Release{ID: 7, TagName: in.TagName, HTMLURL: "https://git/releases/7", Draft: true}, 201, nil
}

func (f *fakeForgejo) UpdateRelease(ctx context.Context, owner, repo string, id int64, in forgejo.ReleaseUpdate) (forgejo.Release, int, error) {
	if f.updateReleaseFn != nil {
		return f.updateReleaseFn(ctx, owner, repo, id, in)
	}
	return forgejo.Release{ID: id, TagName: in.TagName, HTMLURL: "https://git/releases/" + in.TagName}, 200, nil
}

func (f *fakeForgejo) ListPulls(ctx context.Context, owner, repo, state string, limit int) ([]forgejo.Pull, int, error) {
	if f.listPullsFn != nil {
		return f.listPullsFn(ctx, owner, repo, state, limit)
	}
	return nil, 200, nil
}

func (f *fakeForgejo) Pull(ctx context.Context, owner, repo string, number int) (forgejo.Pull, int, error) {
	if f.pullFn != nil {
		return f.pullFn(ctx, owner, repo, number)
	}
	return forgejo.Pull{}, 404, nil
}

func (f *fakeForgejo) CreatePull(ctx context.Context, owner, repo, base, head, title, body string, draft bool) (forgejo.Pull, int, error) {
	if f.createPullFn != nil {
		return f.createPullFn(ctx, owner, repo, base, head, title, body, draft)
	}
	return forgejo.Pull{Number: 1, Title: title, Draft: true, State: "open"}, 201, nil
}

func (f *fakeForgejo) UpdatePull(ctx context.Context, owner, repo string, number int, payload map[string]any) (forgejo.Pull, int, error) {
	if f.updatePullFn != nil {
		return f.updatePullFn(ctx, owner, repo, number, payload)
	}
	pull := forgejo.Pull{Number: number, State: "open"}
	if state, ok := payload["state"].(string); ok {
		pull.State = state
	}
	if title, ok := payload["title"].(string); ok {
		pull.Title = title
	}
	return pull, 200, nil
}

func (f *fakeForgejo) MergePull(ctx context.Context, owner, repo string, number int, payload map[string]any) (int, error) {
	if f.mergePullFn != nil {
		return f.mergePullFn(ctx, owner, repo, number, payload)
	}
	return 200, nil
}

func (f *fakeForgejo) MergeStatus(ctx context.Context, owner, repo string, number int) (int, error) {
	if f.mergeStatusFn != nil {
		return f.mergeStatusFn(ctx, owner, repo, number)
	}
	return 204, nil
}

func (f *fakeForgejo) Branch(ctx context.Context, owner, repo, branch string) (int, error) {
	if f.branchFn != nil {
		return f.branchFn(ctx, owner, repo, branch)
	}
	return 404, nil
}

func (f *fakeForgejo) CreateBranch(ctx context.Context, owner, repo, newName, oldName string) (int, error) {
	if f.createBranchFn != nil {
		return f.createBranchFn(ctx, owner, repo, newName, oldName)
	}
	return 201, nil
}

func (f *fakeForgejo) DeleteBranch(ctx context.Context, owner, repo, branch string) (int, error) {
	if f.deleteBranchFn != nil {
		return f.deleteBranchFn(ctx, owner, repo, branch)
	}
	return 204, nil
}

func (f *fakeForgejo) Collaborator(ctx context.Context, owner, repo, login string) (int, error) {
	if f.collaboratorFn != nil {
		return f.collaboratorFn(ctx, owner, repo, login)
	}
	return 404, nil
}

func (f *fakeForgejo) AddCollaborator(ctx context.Context, owner, repo, login, permission string) (int, error) {
	if f.addCollaboratorFn != nil {
		return f.addCollaboratorFn(ctx, owner, repo, login, permission)
	}
	return 204, nil
}

func (f *fakeForgejo) RemoveCollaborator(ctx context.Context, owner, repo, login string) (int, error) {
	if f.removeCollaboratorFn != nil {
		return f.removeCollaboratorFn(ctx, owner, repo, login)
	}
	return 204, nil
}

func (f *fakeForgejo) SearchUsers(ctx context.Context, query string, limit int) ([]forgejo.User, int, error) {
	if f.searchUsersFn != nil {
		return f.searchUsersFn(ctx, query, limit)
	}
	return nil, 200, nil
}

func (f *fakeForgejo) File(ctx context.Context, owner, repo, path, ref string) (forgejo.File, int, error) {
	if f.fileFn != nil {
		return f.fileFn(ctx, owner, repo, path, ref)
	}
	return forgejo.File{}, 404, nil
}

func (f *fakeForgejo) PutFile(ctx context.Context, owner, repo, path, branch, content, message, sha string) (map[string]any, int, error) {
	return f.PutFileBytes(ctx, owner, repo, path, branch, []byte(content), message, sha)
}

func (f *fakeForgejo) CreateFile(ctx context.Context, owner, repo, path, branch string, content []byte, message string) (map[string]any, int, error) {
	if f.createFileFn != nil {
		return f.createFileFn(ctx, owner, repo, path, branch, content, message)
	}
	return map[string]any{"commit": map[string]any{"sha": "c0ffee"}}, 201, nil
}

func (f *fakeForgejo) PutFileBytes(ctx context.Context, owner, repo, path, branch string, content []byte, message, sha string) (map[string]any, int, error) {
	if f.putFileBytesFn != nil {
		return f.putFileBytesFn(ctx, owner, repo, path, branch, content, message, sha)
	}
	return map[string]any{"commit": map[string]any{"sha": "c0ffee"}}, 201, nil
}

func (f *fakeForgejo) DeleteFile(ctx context.Context, owner, repo, path, branch, message, sha string) (map[string]any, int, error) {
	if f.deleteFileFn != nil {
		return f.deleteFileFn(ctx, owner, repo, path, branch, message, sha)
	}
	return map[string]any{"commit": map[string]any{"sha": "dead"}}, 200, nil
}

func (f *fakeForgejo) Archive(ctx context.Context, owner, repo, ref string) (*http.Response, error) {
	if f.archiveFn != nil {
		return f.archiveFn(ctx, owner, repo, ref)
	}
	return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
}

type fakeKomodo struct {
	healthFn  func(context.Context) (komodo.Result, error)
	webhookFn func(context.Context, map[string]any) (komodo.Result, error)
	callFn    func(context.Context, string, map[string]any) (komodo.Result, error)
	triggerFn func(context.Context, string, map[string]any) (komodo.Result, error)
}

func (f *fakeKomodo) Health(ctx context.Context) (komodo.Result, error) {
	if f.healthFn != nil {
		return f.healthFn(ctx)
	}
	return komodo.Result{OK: true, Status: 200, Path: "/health", Data: map[string]any{"status": "ok"}}, nil
}

func (f *fakeKomodo) CreateWebhook(ctx context.Context, payload map[string]any) (komodo.Result, error) {
	if f.webhookFn != nil {
		return f.webhookFn(ctx, payload)
	}
	return komodo.Result{OK: false, Status: 404}, nil
}

func (f *fakeKomodo) Configured() bool { return true }

func (f *fakeKomodo) Call(ctx context.Context, path string, payload map[string]any) (komodo.Result, error) {
	if f.callFn != nil {
		return f.callFn(ctx, path, payload)
	}
	return komodo.Result{OK: false, Status: 503}, nil
}

func (f *fakeKomodo) Trigger(ctx context.Context, url string, payload map[string]any) (komodo.Result, error) {
	if f.triggerFn != nil {
		return f.triggerFn(ctx, url, payload)
	}
	return komodo.Result{OK: true, Status: 200}, nil
}

func (f *fakeKomodo) AgentConfigured() bool { return true }

type fakeDirectory struct {
	lookupFn func(context.Context, string, string) (identity.Result, error)
}

func (f *fakeDirectory) Lookup(ctx context.Context, query, kind string) (identity.Result, error) {
	if f.lookupFn != nil {
		return f.lookupFn(ctx, query, kind)
	}
	return identity.Result{OK: true, Query: query, Type: kind, Items: []identity.Item{}}, nil
}

type fakeProvisioner struct {
	calls int
	err   error
}

func (f *fakeProvisioner) CreateUser(ctx context.Context, username, email, fullName string) error {
	f.calls++
	return f.err
}

// fakeGit records every git invocation and answers through runFn. The default
// answers success with empty output, which is enough for tests that do not
// exercise the bundle import.
type fakeGit struct {
	available bool
	calls     []string
	envs      [][]string
	runFn     func(workdir string, args []string) gitcli.Result
}

func (f *fakeGit) Available() bool { return f.available }

func (f *fakeGit) Run(ctx context.Context, workdir string, env []string, timeout time.Duration, args ...string) gitcli.Result {
	f.calls = append(f.calls, strings.Join(args, " "))
	f.envs = append(f.envs, env)
	if f.runFn != nil {
		return f.runFn(workdir, args)
	}
	return gitcli.Result{Code: 0, Stdout: ""}
}

// called reports whether any invocation started with prefix.
func (f *fakeGit) called(prefix string) bool {
	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}
	return false
}
