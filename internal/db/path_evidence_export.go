package db

import (
	"context"
	"fmt"

	"go.kenn.io/agentsview/internal/export"
)

// unverifiedPathKeys collects local keys whose historical path evidence cannot
// certify an exported path. Call once within the export transaction.
func unverifiedPathKeys(ctx context.Context, q sessionExportQuerier, scope export.IdentityScope, memo map[export.ProjectIdentityObservation]export.ProjectReference) (map[string]struct{}, error) {
	keys := make(map[string]struct{})
	rows, err := q.QueryContext(ctx, `SELECT session_id, project, machine, root_path, git_remote, git_remote_name, repository_path, worktree_name, worktree_root_path, worktree_relationship, checkout_state, git_branch, remote_resolution FROM session_project_identity_snapshots WHERE path_exact=0`)
	if err != nil {
		return nil, fmt.Errorf("listing unverified path snapshots: %w", err)
	}
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		if err := rows.Scan(&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath, &obs.GitRemote, &obs.GitRemoteName, &obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath, &obs.WorktreeRelationship, &obs.CheckoutState, &obs.GitBranch, &obs.RemoteResolution); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning unverified path snapshot: %w", err)
		}
		for _, path := range []string{obs.RootPath, obs.RepositoryPath, obs.WorktreeRootPath} {
			if path != "" {
				other := obs
				other.RootPath = path
				other.RepositoryPath = path
				other.GitRemote = ""
				other.GitRemoteName = ""
				other.RemoteResolution = export.ProjectResolutionUnknown
				addPathReferenceKeys(keys, resolveExportProjectRef(other, scope, memo))
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterating unverified path snapshots: %w", err)
	}
	rows.Close()

	// Touches have no per-touch historical proof, even when their session's
	// cwd was verified by a later full parse.
	rows, err = q.QueryContext(ctx, `SELECT repository_touches FROM tool_calls WHERE repository_touches IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("listing repository touches: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scanning repository touches: %w", err)
		}
		refs, err := decodeRepositoryTouches(raw)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			addPathReferenceKeys(keys, ref)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating repository touches: %w", err)
	}
	return keys, nil
}

func addPathReferenceKeys(keys map[string]struct{}, ref export.ProjectReference) {
	add := func(key string) {
		if key != "" {
			keys[key] = struct{}{}
		}
	}
	if ref.Identity != nil {
		add(ref.Identity.RootKey)
		if ref.Identity.Kind == export.ProjectKindMachineRoot {
			add(ref.Identity.RepositoryKey)
		}
	}
	add(ref.Worktree.WorktreeKey)
	if ref.Identity == nil || ref.Identity.Kind == export.ProjectKindMachineRoot {
		add(ref.Worktree.RepositoryKey)
	}
	for _, key := range ref.LocalAncestorRootKeys {
		add(key)
	}
}

// pathReferenceVerified reports whether a reference avoids every unknown key.
func pathReferenceVerified(ref export.ProjectReference, unknown map[string]struct{}) bool {
	keys := make(map[string]struct{})
	addPathReferenceKeys(keys, ref)
	if len(keys) == 0 {
		return false
	}
	for key := range keys {
		if _, ok := unknown[key]; ok {
			return false
		}
	}
	return true
}
