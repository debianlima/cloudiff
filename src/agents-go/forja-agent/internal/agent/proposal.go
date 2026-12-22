package agent

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"cloudiff.local/agents/forja-agent/internal/domain"
	"cloudiff.local/agents/forja-agent/internal/forgejo"
)

// ProposalList answers GET /project/proposals.
func (s *Service) ProposalList(ctx context.Context, query url.Values) (int, any) {
	if !onlyKeys(query, "slug", "state", "limit") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_query"}
	}
	slug := strings.TrimSpace(query.Get("slug"))
	state := strings.TrimSpace(query.Get("state"))
	if state == "" {
		state = "open"
	}
	limitRaw := strings.TrimSpace(query.Get("limit"))
	if limitRaw == "" {
		limitRaw = "20"
	}
	if !domain.ValidSlug(slug) || (state != "open" && state != "closed" && state != "all") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_query"}
	}
	limit, err := strconv.Atoi(limitRaw)
	if err != nil || limit < 1 || limit > 50 {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_query"}
	}
	doc, exists, loadErr := s.store.Load(slug)
	if loadErr != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", loadErr)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	owner, repo, repoErr := s.proposalRepo(doc, slug)
	if repoErr != nil {
		return http.StatusConflict, map[string]any{"ok": false, "error": "invalid_repo_mapping"}
	}
	pulls, status, err := s.pulls.ListPulls(ctx, owner, repo, state, limit)
	if err != nil || status != http.StatusOK {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "forgejo_unavailable", "upstream_status": status,
		}
	}
	rows := make([]any, 0, limit)
	for index, pull := range pulls {
		if index >= limit {
			break
		}
		rows = append(rows, proposalPublic(pull))
	}
	return http.StatusOK, map[string]any{
		"ok": true, "project_slug": slug, "repo": owner + "/" + repo, "state": state,
		"count": len(rows), "proposals": rows, "read_only": true,
	}
}

// ProposalGet answers GET /project/proposal.
func (s *Service) ProposalGet(ctx context.Context, query url.Values) (int, any) {
	if !onlyKeys(query, "slug", "number") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_query"}
	}
	slug := strings.TrimSpace(query.Get("slug"))
	number, ok := domain.ParseApprovalNumber(strings.TrimSpace(query.Get("number")))
	if !domain.ValidSlug(slug) || !ok {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_query"}
	}
	owner, repo, pull, status, errCode := s.proposalDetail(ctx, slug, number)
	if errCode != "" {
		return status, map[string]any{"ok": false, "error": errCode}
	}
	return http.StatusOK, map[string]any{
		"ok": true, "project_slug": slug, "repo": owner + "/" + repo,
		"proposal": proposalPublic(pull), "read_only": true,
	}
}

// ProposalReadyForReview answers POST /project/proposal/ready-for-review.
func (s *Service) ProposalReadyForReview(ctx context.Context, payload map[string]any) (int, any) {
	if !domain.ExactKeys(payload, "project_slug", "number", "requested_by", "trace_id") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	slug := strings.TrimSpace(str(payload["project_slug"]))
	requestedBy := strings.TrimSpace(str(payload["requested_by"]))
	trace := strings.TrimSpace(str(payload["trace_id"]))
	number, ok := domain.ParseApprovalNumber(payload["number"])
	if !domain.ValidSlug(slug) || requestedBy == "" || trace == "" || !ok {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	owner, repo, pull, status, errCode := s.proposalDetail(ctx, slug, number)
	if errCode != "" {
		return status, map[string]any{"ok": false, "error": errCode}
	}
	controlled, head, base := controlledPR(pull)
	if !controlled {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
	}
	if pull.Merged {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_already_merged"}
	}
	if pull.State != "open" {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_open"}
	}
	if !pull.Draft {
		return http.StatusOK, map[string]any{
			"ok": true, "project_slug": slug, "repo": owner + "/" + repo,
			"proposal": proposalPublic(pull), "already_ready": true,
			"requested_by": requestedBy, "trace_id": trace, "main_modified": false,
		}
	}
	if !strings.HasPrefix(pull.Title, "WIP: ") {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
	}
	updated, status, err := s.pulls.UpdatePull(ctx, owner, repo, number, map[string]any{"title": strings.TrimSpace(strings.TrimPrefix(pull.Title, "WIP: "))})
	if err != nil || status != http.StatusOK || updated.Draft || updated.State != "open" {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "proposal_ready_failed", "upstream_status": status,
		}
	}
	result := map[string]any{
		"ok": true, "project_slug": slug, "repo": owner + "/" + repo,
		"proposal": proposalPublic(updated), "already_ready": false,
		"requested_by": requestedBy, "trace_id": trace, "main_modified": false,
	}
	event := copyMap(result)
	event["head"] = head
	event["base"] = base
	event["time"] = domain.Now()
	s.saveEvent(ctx, "proposal-ready-for-review", slug, event)
	return http.StatusOK, result
}

// ProposalClose answers POST /project/proposal/close.
func (s *Service) ProposalClose(ctx context.Context, payload map[string]any) (int, any) {
	if !domain.ExactKeys(payload, "project_slug", "number", "trace_id", "requested_by") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	slug := strings.TrimSpace(str(payload["project_slug"]))
	trace := strings.TrimSpace(str(payload["trace_id"]))
	requestedBy := strings.TrimSpace(str(payload["requested_by"]))
	number, ok := domain.ParseApprovalNumber(payload["number"])
	if !domain.ValidSlug(slug) || trace == "" || requestedBy == "" || !ok {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	owner, repo, pull, status, errCode := s.proposalDetail(ctx, slug, number)
	if errCode != "" {
		return status, map[string]any{"ok": false, "error": errCode}
	}
	controlled, branch, base := controlledPR(pull)
	if !controlled {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
	}
	if pull.State == "closed" {
		return http.StatusOK, map[string]any{
			"ok": true, "project_slug": slug, "number": number, "state": "closed",
			"branch": branch, "already_closed": true, "branch_deleted": false, "trace_id": trace,
		}
	}
	if pull.State != "open" {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_open"}
	}
	if !strings.HasPrefix(pull.Title, "WIP: ") {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
	}
	updated, status, err := s.pulls.UpdatePull(ctx, owner, repo, number, map[string]any{"state": "closed"})
	if err != nil || status != http.StatusOK {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "proposal_close_failed", "upstream_status": status,
		}
	}
	if updated.State != "closed" {
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "proposal_close_not_confirmed"}
	}
	result := map[string]any{
		"ok": true, "project_slug": slug, "repo": owner + "/" + repo, "number": number,
		"state": "closed", "branch": branch, "base": base, "already_closed": false,
		"branch_deleted": false, "requested_by": requestedBy, "trace_id": trace,
	}
	event := copyMap(result)
	event["time"] = domain.Now()
	s.saveEvent(ctx, "proposal-close", slug, event)
	return http.StatusOK, result
}

// ProposalDeleteBranch answers POST /project/proposal/delete-branch.
func (s *Service) ProposalDeleteBranch(ctx context.Context, payload map[string]any) (int, any) {
	if !domain.ExactKeys(payload, "project_slug", "number", "trace_id", "requested_by") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	slug := strings.TrimSpace(str(payload["project_slug"]))
	trace := strings.TrimSpace(str(payload["trace_id"]))
	requestedBy := strings.TrimSpace(str(payload["requested_by"]))
	number, ok := domain.ParseApprovalNumber(payload["number"])
	if !domain.ValidSlug(slug) || trace == "" || requestedBy == "" || !ok {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	owner, repo, pull, status, errCode := s.proposalDetail(ctx, slug, number)
	if errCode != "" {
		return status, map[string]any{"ok": false, "error": errCode}
	}
	controlled, branch, base := controlledPR(pull)
	if !controlled || branch == "main" {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
	}
	if pull.State != "closed" && !pull.Merged {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_must_be_closed_or_merged"}
	}
	branchStatus, err := s.pulls.Branch(ctx, owner, repo, branch)
	if err != nil {
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "branch_lookup_failed"}
	}
	if branchStatus == http.StatusNotFound {
		return http.StatusOK, map[string]any{
			"ok": true, "project_slug": slug, "number": number, "branch": branch,
			"branch_deleted": false, "already_absent": true, "trace_id": trace,
		}
	}
	if branchStatus != http.StatusOK {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "branch_lookup_failed", "upstream_status": branchStatus,
		}
	}
	deleteStatus, err := s.pulls.DeleteBranch(ctx, owner, repo, branch)
	if err != nil || (deleteStatus != http.StatusOK && deleteStatus != http.StatusNoContent) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "branch_delete_failed", "upstream_status": deleteStatus,
		}
	}
	confirm, err := s.pulls.Branch(ctx, owner, repo, branch)
	if err != nil || confirm != http.StatusNotFound {
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "branch_delete_not_confirmed"}
	}
	result := map[string]any{
		"ok": true, "project_slug": slug, "repo": owner + "/" + repo, "number": number,
		"branch": branch, "base": base, "branch_deleted": true, "already_absent": false,
		"requested_by": requestedBy, "trace_id": trace,
	}
	event := copyMap(result)
	event["time"] = domain.Now()
	s.saveEvent(ctx, "proposal-branch-delete", slug, event)
	return http.StatusOK, result
}

// ProposalAction answers POST /project/proposal/action.
func (s *Service) ProposalAction(ctx context.Context, payload map[string]any) (int, any) {
	action := strings.TrimSpace(str(payload["action"]))
	allowed := []string{"project_slug", "proposal_number", "action", "trace_id", "approval_id", "requested_by"}
	if action == "merge" {
		allowed = append(allowed, "expected_head_sha")
	}
	if !domain.ExactKeys(payload, allowed...) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	slug := strings.TrimSpace(str(payload["project_slug"]))
	trace := strings.TrimSpace(str(payload["trace_id"]))
	approvalID := strings.TrimSpace(str(payload["approval_id"]))
	requestedBy := strings.TrimSpace(str(payload["requested_by"]))
	number, ok := domain.ParseApprovalNumber(payload["proposal_number"])
	if !domain.ValidSlug(slug) || !ok || (action != "close" && action != "delete-branch" && action != "merge") || requestedBy == "" || trace == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	expected := ""
	if action == "merge" {
		expected = strings.TrimSpace(str(payload["expected_head_sha"]))
		if !domain.ProposalCommitRe.MatchString(expected) || !domain.ApprovalRe.MatchString(approvalID) {
			return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
		}
	} else if approvalID == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}

	doc, exists, loadErr := s.store.Load(slug)
	if loadErr != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", loadErr)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	owner, repo, repoErr := s.proposalRepo(doc, slug)
	if repoErr != nil {
		return http.StatusConflict, map[string]any{"ok": false, "error": "invalid_repo_mapping"}
	}
	pull, status, err := s.pulls.Pull(ctx, owner, repo, number)
	if err != nil || status != http.StatusOK {
		if status == http.StatusNotFound {
			return http.StatusNotFound, map[string]any{"ok": false, "error": "proposal_not_found"}
		}
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "forgejo_unavailable"}
	}
	controlled, head, base := controlledPR(pull)
	if !controlled {
		return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
	}
	repoName := owner + "/" + repo
	event := map[string]any{
		"project_slug": slug, "proposal_number": number, "action": action,
		"approval_id": approvalID, "requested_by": requestedBy, "trace_id": trace,
		"repo": repoName, "head": head, "base": base, "time": domain.Now(),
	}

	var result map[string]any
	switch action {
	case "close":
		if pull.State == "closed" {
			result = map[string]any{
				"ok": true, "action": "close", "project_slug": slug, "proposal_number": number,
				"state": "closed", "draft": pull.Draft, "head": head, "base": base,
				"already_closed": true, "branch_deleted": false, "main_modified": false,
				"approval_id": approvalID, "requested_by": requestedBy, "trace_id": trace,
			}
			break
		}
		if pull.State != "open" || pull.Merged {
			return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_open"}
		}
		if !strings.HasPrefix(pull.Title, "WIP: ") {
			return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_controlled"}
		}
		updated, status, err := s.pulls.UpdatePull(ctx, owner, repo, number, map[string]any{"state": "closed"})
		if err != nil || status != http.StatusOK {
			return http.StatusBadGateway, map[string]any{
				"ok": false, "error": "proposal_close_failed", "upstream_status": status,
			}
		}
		result = map[string]any{
			"ok": true, "action": "close", "project_slug": slug, "proposal_number": number,
			"state": updated.State, "draft": updated.Draft, "head": head, "base": base,
			"already_closed": false, "branch_deleted": false, "main_modified": false,
			"approval_id": approvalID, "requested_by": requestedBy, "trace_id": trace,
		}
	case "delete-branch":
		if pull.State == "open" && !pull.Merged {
			return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_still_open"}
		}
		branchStatus, err := s.pulls.Branch(ctx, owner, repo, head)
		if err != nil {
			return http.StatusBadGateway, map[string]any{"ok": false, "error": "branch_lookup_failed"}
		}
		if branchStatus == http.StatusNotFound {
			result = map[string]any{
				"ok": true, "action": "delete-branch", "project_slug": slug, "proposal_number": number,
				"state": pull.State, "draft": pull.Draft, "head": head, "base": base,
				"branch_deleted": false, "already_absent": true, "main_modified": false,
				"approval_id": approvalID, "requested_by": requestedBy, "trace_id": trace,
			}
			break
		}
		if branchStatus != http.StatusOK {
			return http.StatusBadGateway, map[string]any{
				"ok": false, "error": "branch_lookup_failed", "upstream_status": branchStatus,
			}
		}
		deleteStatus, err := s.pulls.DeleteBranch(ctx, owner, repo, head)
		if err != nil || (deleteStatus != http.StatusOK && deleteStatus != http.StatusNoContent) {
			return http.StatusBadGateway, map[string]any{
				"ok": false, "error": "branch_delete_failed", "upstream_status": deleteStatus,
			}
		}
		confirm, err := s.pulls.Branch(ctx, owner, repo, head)
		if err != nil || confirm != http.StatusNotFound {
			return http.StatusBadGateway, map[string]any{"ok": false, "error": "branch_delete_not_confirmed"}
		}
		result = map[string]any{
			"ok": true, "action": "delete-branch", "project_slug": slug, "proposal_number": number,
			"state": pull.State, "draft": pull.Draft, "head": head, "base": base,
			"branch_deleted": true, "already_absent": false, "main_modified": false,
			"approval_id": approvalID, "requested_by": requestedBy, "trace_id": trace,
		}
	case "merge":
		actual := pull.Head.SHA
		if !hmac.Equal([]byte(actual), []byte(expected)) {
			return http.StatusConflict, map[string]any{
				"ok": false, "error": "head_sha_mismatch", "actual_head_sha": actual,
			}
		}
		if pull.Merged {
			result = map[string]any{
				"ok": true, "action": "merge", "project_slug": slug, "proposal_number": number,
				"state": "closed", "merged": true, "already_merged": true, "draft": pull.Draft,
				"head": head, "base": base, "head_sha": actual, "branch_deleted": false,
				"main_modified": true, "approval_id": approvalID, "requested_by": requestedBy,
				"trace_id": trace,
			}
			break
		}
		if pull.State != "open" {
			return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_not_open"}
		}
		if pull.Draft {
			return http.StatusConflict, map[string]any{"ok": false, "error": "proposal_is_draft"}
		}
		mergeStatus, err := s.pulls.MergePull(ctx, owner, repo, number, map[string]any{
			"Do": "merge", "head_commit_id": expected, "delete_branch_after_merge": false,
			"force_merge": false, "merge_when_checks_succeed": false,
		})
		if err != nil || (mergeStatus != http.StatusOK && mergeStatus != http.StatusCreated && mergeStatus != http.StatusNoContent) {
			code := http.StatusBadGateway
			if mergeStatus == http.StatusMethodNotAllowed || mergeStatus == http.StatusConflict || mergeStatus == http.StatusLocked {
				code = http.StatusConflict
			}
			return code, map[string]any{
				"ok": false, "error": "proposal_merge_failed", "upstream_status": mergeStatus,
			}
		}
		mergedStatus, err := s.pulls.MergeStatus(ctx, owner, repo, number)
		if err != nil {
			return http.StatusBadGateway, map[string]any{"ok": false, "error": "proposal_merge_not_confirmed"}
		}
		verified, verifyStatus, verifyErr := s.pulls.Pull(ctx, owner, repo, number)
		if err != nil || verifyErr != nil || mergedStatus != http.StatusNoContent || verifyStatus != http.StatusOK || !verified.Merged || verified.State != "closed" {
			return http.StatusBadGateway, map[string]any{"ok": false, "error": "proposal_merge_not_confirmed"}
		}
		result = map[string]any{
			"ok": true, "action": "merge", "project_slug": slug, "proposal_number": number,
			"state": "closed", "merged": true, "already_merged": false,
			"merged_at": verified.MergedAt, "draft": verified.Draft, "head": head, "base": base,
			"head_sha": actual, "merge_commit_sha": verified.MergeCommitSHA, "branch_deleted": false,
			"main_modified": true, "approval_id": approvalID, "requested_by": requestedBy,
			"trace_id": trace,
		}
	}
	event["result"] = result
	s.saveEvent(ctx, "proposal-action", slug, event)
	return http.StatusOK, result
}

// ProposalMergeRoute answers POST /project/proposal/merge with the legacy
// field names.
func (s *Service) ProposalMergeRoute(ctx context.Context, payload map[string]any) (int, any) {
	if !domain.ExactKeys(payload, "project_slug", "number", "expected_head_sha", "approval_id", "requested_by", "trace_id") {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	return s.ProposalAction(ctx, map[string]any{
		"project_slug": payload["project_slug"], "proposal_number": payload["number"],
		"action": "merge", "expected_head_sha": payload["expected_head_sha"],
		"approval_id": payload["approval_id"], "requested_by": payload["requested_by"],
		"trace_id": payload["trace_id"],
	})
}

// ProposalCreate answers POST /project/proposal/create.
func (s *Service) ProposalCreate(ctx context.Context, payload map[string]any) (int, any) {
	allowed := []string{
		"project_slug", "base_branch", "path", "expected_sha256", "find", "replace",
		"title", "body", "trace_id", "approval_id", "requested_by",
	}
	if !domain.AllowedKeys(payload, allowed...) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	slug := strings.TrimSpace(str(payload["project_slug"]))
	base := strings.TrimSpace(str(payload["base_branch"]))
	if base == "" {
		base = "main"
	}
	path := strings.TrimSpace(str(payload["path"]))
	expected := strings.TrimSpace(str(payload["expected_sha256"]))
	findText := str(payload["find"])
	replaceText := str(payload["replace"])
	title := strings.TrimSpace(str(payload["title"]))
	body := strings.TrimSpace(str(payload["body"]))
	trace := strings.TrimSpace(str(payload["trace_id"]))
	approvalID := strings.TrimSpace(str(payload["approval_id"]))
	requestedBy := strings.TrimSpace(str(payload["requested_by"]))

	if !domain.ValidSlug(slug) || base != "main" || !domain.ProposalPathRe.MatchString(path) || !domain.SHA256Re.MatchString(expected) {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	if utf8.RuneCountInString(findText) < 1 || utf8.RuneCountInString(findText) > 512 || utf8.RuneCountInString(replaceText) > 1024 ||
		utf8.RuneCountInString(title) < 4 || utf8.RuneCountInString(title) > 160 || utf8.RuneCountInString(body) > 4000 ||
		approvalID == "" || requestedBy == "" {
		return http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid_request"}
	}
	doc, exists, loadErr := s.store.Load(slug)
	if loadErr != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", loadErr)
	}
	if !exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "project_not_found"}
	}
	owner, repo, repoErr := s.proposalRepo(doc, slug)
	if repoErr != nil {
		return http.StatusConflict, map[string]any{"ok": false, "error": "invalid_repo_mapping"}
	}
	before, status, err := s.files.File(ctx, owner, repo, path, base)
	if err != nil || status != http.StatusOK || !before.Exists {
		return http.StatusNotFound, map[string]any{"ok": false, "error": "file_not_found"}
	}
	actual := domain.SHA256Hex([]byte(before.Content))
	if !hmac.Equal([]byte(actual), []byte(expected)) {
		return http.StatusConflict, map[string]any{"ok": false, "error": "hash_mismatch", "actual_sha256": actual}
	}
	if strings.Count(before.Content, findText) != 1 {
		return http.StatusConflict, map[string]any{"ok": false, "error": "match_count"}
	}
	updated := strings.Replace(before.Content, findText, replaceText, 1)
	afterSHA := domain.SHA256Hex([]byte(updated))
	branch, err := proposalBranch(slug, path, expected, trace)
	if err != nil {
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "branch_create_failed"}
	}
	branchStatus, err := s.pulls.CreateBranch(ctx, owner, repo, branch, base)
	if err != nil || (branchStatus != http.StatusCreated && branchStatus != http.StatusOK) {
		return http.StatusBadGateway, map[string]any{
			"ok": false, "error": "branch_create_failed", "upstream_status": branchStatus,
		}
	}
	created := true
	writeResponse, writeStatus, writeErr := s.files.PutFile(ctx, owner, repo, path, branch, updated, "CloudIF: proposta "+title, before.SHA)
	if writeErr != nil || (writeStatus != http.StatusOK && writeStatus != http.StatusCreated) {
		s.cleanupBranch(ctx, owner, repo, branch, created)
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "commit_failed", "branch_cleaned": true}
	}
	commitSHA := commitSHAFrom(writeResponse)
	draftTitle := title
	if !strings.HasPrefix(draftTitle, "WIP: ") {
		draftTitle = "WIP: " + draftTitle
	}
	pr, prStatus, prErr := s.pulls.CreatePull(ctx, owner, repo, base, branch, draftTitle, body, true)
	if prErr != nil || (prStatus != http.StatusCreated && prStatus != http.StatusOK) || !pr.Draft {
		s.cleanupBranch(ctx, owner, repo, branch, created)
		return http.StatusBadGateway, map[string]any{"ok": false, "error": "pull_request_failed", "branch_cleaned": true}
	}
	result := map[string]any{
		"ok": true, "project_slug": slug, "repo": owner + "/" + repo, "base_branch": base,
		"branch": branch, "path": path, "before_sha256": actual, "after_sha256": afterSHA,
		"commit_sha": commitSHA, "pull_request": map[string]any{
			"number": pr.Number, "title": pr.Title, "draft": pr.Draft, "state": pr.State, "html_url": pr.HTMLURL,
		},
		"approval_id": approvalID, "requested_by": requestedBy, "trace_id": trace, "main_modified": false,
	}
	event := copyMap(result)
	event["time"] = domain.Now()
	s.saveEvent(ctx, "proposal", slug, event)
	return http.StatusCreated, result
}

// proposalDetail loads the project and the pull request.
func (s *Service) proposalDetail(ctx context.Context, slug string, number int) (string, string, forgejo.Pull, int, string) {
	doc, exists, err := s.store.Load(slug)
	if err != nil {
		s.log.WarnContext(ctx, "load project failed", "project_slug", slug, "error", err)
	}
	if !exists {
		return "", "", forgejo.Pull{}, http.StatusNotFound, "project_not_found"
	}
	owner, repo, repoErr := s.proposalRepo(doc, slug)
	if repoErr != nil {
		return "", "", forgejo.Pull{}, http.StatusConflict, "invalid_repo_mapping"
	}
	pull, status, callErr := s.pulls.Pull(ctx, owner, repo, number)
	if callErr != nil || status != http.StatusOK {
		if status == http.StatusNotFound {
			return owner, repo, forgejo.Pull{}, http.StatusNotFound, "proposal_not_found"
		}
		return owner, repo, forgejo.Pull{}, http.StatusBadGateway, "forgejo_unavailable"
	}
	return owner, repo, pull, http.StatusOK, ""
}

func (s *Service) proposalRepo(doc map[string]any, slug string) (string, string, error) {
	forgejoDoc := mapOf(doc["forgejo"])
	owner := firstNonEmpty(getString(forgejoDoc, "owner"), getString(doc, "forgejo_owner"), getString(doc, "forgejo_org"), s.cfg.Forgejo.Owner)
	repo := firstNonEmpty(getString(forgejoDoc, "repo"), getString(doc, "repo"), getString(doc, "repo_name"), domain.RepoName(slug, s.cfg.Forgejo.Prefix))
	owner, repo = splitRepo(repo, owner)
	if !domain.ValidSlug(owner) || !domain.ValidSlug(repo) {
		return "", "", errInvalidRepoMapping
	}
	return owner, repo, nil
}

func controlledPR(pull forgejo.Pull) (bool, string, string) {
	head := pull.Head.Ref
	if !strings.HasPrefix(head, "cloudif-proposal-") {
		head = pull.Head.Label
	}
	base := pull.Base.Ref
	return base == "main" && strings.HasPrefix(head, "cloudif-proposal-"), head, base
}

func proposalPublic(pull forgejo.Pull) map[string]any {
	mergeableState, reason := proposalMergeStatus(pull)
	var mergeable any
	if pull.Mergeable != nil {
		mergeable = *pull.Mergeable
	}
	author := any(nil)
	if pull.User != nil {
		author = pull.User.Login
	}
	controlled, _, _ := controlledPR(pull)
	return map[string]any{
		"number": pull.Number, "title": pull.Title, "state": pull.State, "draft": pull.Draft,
		"merged": pull.Merged, "head": pull.Head.Ref, "head_branch": pull.Head.Ref, "head_sha": pull.Head.SHA,
		"base": pull.Base.Ref, "base_branch": pull.Base.Ref, "base_sha": pull.Base.SHA,
		"author": author, "created_at": pull.CreatedAt, "updated_at": pull.UpdatedAt,
		"html_url": pull.HTMLURL, "mergeable": mergeable, "mergeable_state": mergeableState,
		"merge_block_reason": reason, "controlled": controlled,
	}
}

func proposalMergeStatus(pull forgejo.Pull) (string, any) {
	switch {
	case pull.Merged:
		return "merged", "already_merged"
	case pull.State != "open":
		return "closed", "proposal_not_open"
	case pull.Draft:
		return "draft", "proposal_is_draft"
	case pull.HasConflictingFiles:
		return "conflict", "proposal_has_conflicts"
	case pull.Mergeable != nil && !*pull.Mergeable:
		return "blocked", "proposal_not_mergeable"
	case pull.Mergeable != nil && *pull.Mergeable:
		return "ready", nil
	default:
		return "unknown", "mergeability_unknown"
	}
}

// commitSHAFrom extracts commit.sha from a Forgejo contents response.
func commitSHAFrom(response map[string]any) string {
	if commit, ok := response["commit"].(map[string]any); ok {
		if sha, ok := commit["sha"].(string); ok {
			return sha
		}
	}
	if sha, ok := response["commit_sha"].(string); ok {
		return sha
	}
	return ""
}

func proposalBranch(slug, path, expected, trace string) (string, error) {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	var h hash.Hash = sha256.New()
	h.Write([]byte(slug + path + expected + trace + hex.EncodeToString(suffix)))
	return "cloudif-proposal-" + hex.EncodeToString(h.Sum(nil))[:20], nil
}

func (s *Service) cleanupBranch(ctx context.Context, owner, repo, branch string, created bool) {
	if !created {
		return
	}
	if _, err := s.pulls.DeleteBranch(ctx, owner, repo, branch); err != nil {
		s.log.WarnContext(ctx, "cleanup branch failed", "repo", owner+"/"+repo, "branch", branch, "error", err)
	}
}

func (s *Service) saveEvent(ctx context.Context, kind, slug string, payload any) {
	if _, err := s.store.Event(kind, slug, payload); err != nil {
		s.log.WarnContext(ctx, "write event failed", "kind", kind, "project_slug", slug, "error", err)
	}
}

func onlyKeys(values url.Values, allowed ...string) bool {
	for key := range values {
		found := false
		for _, item := range allowed {
			if key == item {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func copyMap(source map[string]any) map[string]any {
	out := make(map[string]any, len(source)+3)
	for key, value := range source {
		out[key] = value
	}
	return out
}

var errInvalidRepoMapping = &mappingError{}

type mappingError struct{}

func (mappingError) Error() string { return "invalid_repo_mapping" }
