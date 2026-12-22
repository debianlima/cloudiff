package forgejo

import (
	"context"
	"net/http"
)

// RepoAPI is the repository/organisation surface used by the ensure flow.
type RepoAPI interface {
	Version(ctx context.Context) (map[string]any, int, error)
	OrgExists(ctx context.Context, owner string) (bool, int, error)
	CreateOrg(ctx context.Context, owner string) (int, error)
	UserExists(ctx context.Context, login string) (User, int, error)
	Repo(ctx context.Context, owner, repo string) (Repo, int, error)
	CreateUserRepo(ctx context.Context, owner string, in CreateRepoInput) (Repo, int, error)
	CreateOrgRepo(ctx context.Context, owner string, in CreateRepoInput) (Repo, int, error)
	CreateOwnRepo(ctx context.Context, in CreateRepoInput) (Repo, int, error)
	RenameRepo(ctx context.Context, owner, repo, newName string) (int, error)
	UpdateDefaultBranch(ctx context.Context, owner, repo, branch string) (int, error)
	DeleteRepo(ctx context.Context, owner, repo string) (int, error)
	ListHooks(ctx context.Context, owner, repo string) ([]Hook, int, error)
	CreateHook(ctx context.Context, owner, repo string, in HookInput) (Hook, int, error)
	UpdateHook(ctx context.Context, owner, repo string, id int64, in HookInput) (Hook, int, error)
}

// ReleaseAPI is the release/migration surface.
type ReleaseAPI interface {
	CommitExists(ctx context.Context, owner, repo, ref string) (int, error)
	Dir(ctx context.Context, owner, repo, path, ref string) ([]ContentEntry, int, error)
	ReleaseByTag(ctx context.Context, owner, repo, tag string) (Release, int, error)
	CreateRelease(ctx context.Context, owner, repo string, in ReleaseInput) (Release, int, error)
	UpdateRelease(ctx context.Context, owner, repo string, id int64, in ReleaseUpdate) (Release, int, error)
}

// PullAPI is the proposal (pull request) surface.
type PullAPI interface {
	ListPulls(ctx context.Context, owner, repo, state string, limit int) ([]Pull, int, error)
	Pull(ctx context.Context, owner, repo string, number int) (Pull, int, error)
	CreatePull(ctx context.Context, owner, repo, base, head, title, body string, draft bool) (Pull, int, error)
	UpdatePull(ctx context.Context, owner, repo string, number int, payload map[string]any) (Pull, int, error)
	MergePull(ctx context.Context, owner, repo string, number int, payload map[string]any) (int, error)
	MergeStatus(ctx context.Context, owner, repo string, number int) (int, error)
	Branch(ctx context.Context, owner, repo, branch string) (int, error)
	CreateBranch(ctx context.Context, owner, repo, newName, oldName string) (int, error)
	DeleteBranch(ctx context.Context, owner, repo, branch string) (int, error)
}

// FileAPI is the contents surface.
type FileAPI interface {
	File(ctx context.Context, owner, repo, path, ref string) (File, int, error)
	CreateFile(ctx context.Context, owner, repo, path, branch string, content []byte, message string) (map[string]any, int, error)
	PutFile(ctx context.Context, owner, repo, path, branch, content, message, sha string) (map[string]any, int, error)
	PutFileBytes(ctx context.Context, owner, repo, path, branch string, content []byte, message, sha string) (map[string]any, int, error)
	DeleteFile(ctx context.Context, owner, repo, path, branch, message, sha string) (map[string]any, int, error)
}

// CollabAPI is the identity/membership surface.
type CollabAPI interface {
	Collaborator(ctx context.Context, owner, repo, login string) (int, error)
	AddCollaborator(ctx context.Context, owner, repo, login, permission string) (int, error)
	RemoveCollaborator(ctx context.Context, owner, repo, login string) (int, error)
	SearchUsers(ctx context.Context, query string, limit int) ([]User, int, error)
}

// ArchiveAPI streams repository tarballs.
type ArchiveAPI interface {
	Archive(ctx context.Context, owner, repo, ref string) (*http.Response, error)
}

var (
	_ RepoAPI    = (*Client)(nil)
	_ ReleaseAPI = (*Client)(nil)
	_ PullAPI    = (*Client)(nil)
	_ FileAPI    = (*Client)(nil)
	_ CollabAPI  = (*Client)(nil)
	_ ArchiveAPI = (*Client)(nil)
)
