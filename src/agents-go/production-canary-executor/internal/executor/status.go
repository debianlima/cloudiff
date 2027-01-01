package executor

import (
	"context"
	"sort"

	"cloudiff.local/production-canary-executor/internal/state"
)

// StatusCurrent is the active release as returned by /v1/status. It mirrors
// `dict(sqlite3.Row)`: every column, with result_json still a JSON *string*.
type StatusCurrent struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	BodySHA256        string `json:"body_sha256"`
	ResultJSON        string `json:"result_json"`
}

// StatusHistoryEntry is one row of the last-10 history. It excludes result_json,
// exactly like the Python SELECT list.
type StatusHistoryEntry struct {
	ID                int64  `json:"id"`
	ExecutionID       string `json:"execution_id"`
	ImageID           string `json:"image_id"`
	ContainerName     string `json:"container_name"`
	Status            string `json:"status"`
	CreatedAt         int64  `json:"created_at"`
	PreviousReleaseID *int64 `json:"previous_release_id"`
	BodySHA256        string `json:"body_sha256"`
}

// StatusResponse is the body of GET /v1/status.
type StatusResponse struct {
	OK              bool                 `json:"ok"`
	ProjectSlug     string               `json:"project_slug"`
	Current         *StatusCurrent       `json:"current"`
	History         []StatusHistoryEntry `json:"history"`
	NetworkInternal bool                 `json:"network_internal"`
	PublicTraffic   bool                 `json:"public_traffic"`
	SecretsExposed  bool                 `json:"secrets_exposed"`
}

// Status implements GET /v1/status.
func (s *Service) Status(ctx context.Context) (*StatusResponse, error) {
	snap, err := s.deps.Store.Load(ctx)
	if err != nil {
		return nil, storeError(err)
	}
	resp := &StatusResponse{
		OK:              true,
		ProjectSlug:     s.cfg.Slug,
		History:         []StatusHistoryEntry{},
		NetworkInternal: true,
		PublicTraffic:   false,
		SecretsExposed:  false,
	}
	if cur := snap.Current(); cur != nil {
		resp.Current = &StatusCurrent{
			ID:                cur.ID,
			ExecutionID:       cur.ExecutionID,
			ImageID:           cur.ImageID,
			ContainerName:     cur.ContainerName,
			Status:            cur.Status,
			CreatedAt:         cur.CreatedAt,
			PreviousReleaseID: cur.PreviousReleaseID,
			BodySHA256:        cur.BodySHA256,
			ResultJSON:        cur.ResultJSON,
		}
	}

	// Python: order by id desc limit 10.
	ordered := make([]state.Release, len(snap.Releases))
	copy(ordered, snap.Releases)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID > ordered[j].ID })
	for i, rel := range ordered {
		if i >= 10 {
			break
		}
		resp.History = append(resp.History, StatusHistoryEntry{
			ID:                rel.ID,
			ExecutionID:       rel.ExecutionID,
			ImageID:           rel.ImageID,
			ContainerName:     rel.ContainerName,
			Status:            rel.Status,
			CreatedAt:         rel.CreatedAt,
			PreviousReleaseID: rel.PreviousReleaseID,
			BodySHA256:        rel.BodySHA256,
		})
	}
	return resp, nil
}
