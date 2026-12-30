package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/export"
)

// RemoteOriginSessionIdentity carries originating-machine project and Git
// repository identity recorded in the remote host's archive for one local
// session.
type RemoteOriginSessionIdentity struct {
	SessionID            string                      `json:"session_id"`
	FilePath             string                      `json:"file_path,omitempty"`
	Project              string                      `json:"project"`
	RootPath             string                      `json:"root_path,omitempty"`
	GitRemote            string                      `json:"git_remote,omitempty"`
	GitRemoteName        string                      `json:"git_remote_name,omitempty"`
	RecordedGitRemote    string                      `json:"recorded_git_remote,omitempty"`
	RepositoryPath       string                      `json:"repository_path,omitempty"`
	WorktreeName         string                      `json:"worktree_name,omitempty"`
	WorktreeRootPath     string                      `json:"worktree_root_path,omitempty"`
	WorktreeRelationship export.WorktreeRelationship `json:"worktree_relationship,omitempty"`
	CheckoutState        export.CheckoutState        `json:"checkout_state,omitempty"`
	GitBranch            string                      `json:"git_branch,omitempty"`
	RemoteResolution     export.ProjectResolution    `json:"remote_resolution,omitempty"`
	RemoteCandidateCount int                         `json:"remote_candidate_count,omitempty"`
	ObservedAt           string                      `json:"observed_at,omitempty"`
}

// HasIdentity reports whether the remote snapshot carries repository, worktree,
// or recorded-remote evidence beyond a bare unresolved directory label.
func (s RemoteOriginSessionIdentity) HasIdentity() bool {
	return s.RemoteResolution == export.ProjectResolutionResolved ||
		s.RemoteResolution == export.ProjectResolutionAmbiguous ||
		strings.TrimSpace(s.GitRemote) != "" ||
		strings.TrimSpace(s.RecordedGitRemote) != "" ||
		strings.TrimSpace(s.WorktreeRootPath) != "" ||
		strings.TrimSpace(s.RepositoryPath) != ""
}

func TxHasTable(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`,
		table,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking table %s: %w", table, err)
	}
	return exists, nil
}
