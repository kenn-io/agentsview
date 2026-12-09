package db

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
)

// SessionStartFolderRow is one session's local starting folder.
type SessionStartFolderRow struct {
	ID               string  `json:"id"`
	StartFolder      string  `json:"start_folder"`
	LastActivityAt   string  `json:"last_activity_at"`
	lastActivitySort float64 // orders rows like the full session export
}

// SessionStartFoldersResult lists the sessions matching a session export
// filter that started in a folder on this machine.
type SessionStartFoldersResult struct {
	ArchiveID  string
	DatabaseID string
	Rows       []SessionStartFolderRow
}

// ExportSessionStartFolders returns, for every session matching filter, the
// start_folder that ExportAllSessionSummaries reports with StartFolders set,
// omitting sessions that report none. It reads only session rows and machine
// identities, skipping project, usage, pricing, and worktree lookups.
func (db *DB) ExportSessionStartFolders(
	ctx context.Context, filter SessionFilter,
) (SessionStartFoldersResult, error) {
	filter = canonicalSessionExportFilter(filter)
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SessionStartFoldersResult{}, fmt.Errorf(
			"starting session start folder export snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	identity, err := loadExportArchiveIdentity(ctx, tx)
	if err != nil {
		return SessionStartFoldersResult{}, err
	}
	result := SessionStartFoldersResult{
		ArchiveID:  identity.scope.ArchiveID,
		DatabaseID: identity.databaseID,
		Rows:       []SessionStartFolderRow{},
	}
	local := db.reportingMachine
	if local == "" {
		return result, tx.Commit()
	}
	ids, err := loadMachineIdentities(ctx, tx)
	if err != nil {
		return SessionStartFoldersResult{}, err
	}

	where, args := buildSessionExportFilterForAlias(filter, "sessions")
	sqlRows, err := tx.QueryContext(ctx, `
SELECT
	sessions.id,
	sessions.machine,
	sessions.start_cwd,
	`+sessionExportLastActivityExprFor("sessions")+`,
	`+sessionExportLastActivitySortExprFor("sessions")+`
FROM sessions
WHERE `+where+` AND sessions.start_cwd != ''`, args...)
	if err != nil {
		return SessionStartFoldersResult{}, fmt.Errorf(
			"querying session start folders: %w", err)
	}
	defer sqlRows.Close()
	for sqlRows.Next() {
		var row SessionStartFolderRow
		var machine string
		var activitySort sql.NullFloat64
		if err := sqlRows.Scan(
			&row.ID, &machine, &row.StartFolder, &row.LastActivityAt, &activitySort,
		); err != nil {
			return SessionStartFoldersResult{}, fmt.Errorf(
				"scanning session start folders: %w", err)
		}
		if !activitySort.Valid || ids.origin(machine, result.ArchiveID) != local {
			continue
		}
		row.lastActivitySort = activitySort.Float64
		result.Rows = append(result.Rows, row)
	}
	if err := sqlRows.Err(); err != nil {
		return SessionStartFoldersResult{}, fmt.Errorf(
			"iterating session start folders: %w", err)
	}
	slices.SortFunc(result.Rows, func(a, b SessionStartFolderRow) int {
		if d := cmp.Compare(b.lastActivitySort, a.lastActivitySort); d != 0 {
			return d
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if err := tx.Commit(); err != nil {
		return SessionStartFoldersResult{}, fmt.Errorf(
			"committing session start folder export snapshot: %w", err)
	}
	return result, nil
}
