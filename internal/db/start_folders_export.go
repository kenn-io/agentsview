package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const StartFoldersExportSchemaVersion = 1

// StartFolderExportOptions selects which local sessions contribute to the
// distinct start-folder summary export.
type StartFolderExportOptions struct {
	ActiveSince      string
	IncludeOneShot   bool
	IncludeAutomated bool
	IncludeChildren  bool
}

// StartFolderSummary aggregates matching local sessions that started in one
// working directory.
type StartFolderSummary struct {
	StartFolder    string `json:"start_folder"`
	SessionCount   int    `json:"session_count"`
	LastActivityAt string `json:"last_activity_at"`
}

// StartFoldersExportResult is the snapshot-consistent output of
// ExportStartFolders.
type StartFoldersExportResult struct {
	SchemaVersion int                  `json:"schema_version"`
	ArchiveID     string               `json:"archive_id"`
	DatabaseID    string               `json:"database_id"`
	Folders       []StartFolderSummary `json:"folders"`
}

// ExportStartFolders returns distinct local starting folders aggregated in
// SQLite inside a single read-only transaction. Session eligibility and local
// origin resolution match ExportSessionSummaries with StartFolders enabled.
func (db *DB) ExportStartFolders(
	ctx context.Context, opts StartFolderExportOptions,
) (StartFoldersExportResult, error) {
	activeSince := strings.TrimSpace(opts.ActiveSince)
	if activeSince != "" {
		if _, err := time.Parse(time.RFC3339Nano, activeSince); err != nil {
			return StartFoldersExportResult{}, fmt.Errorf(
				"invalid active-since timestamp %q: %w", opts.ActiveSince, err,
			)
		}
	}

	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return StartFoldersExportResult{}, fmt.Errorf(
			"starting start-folders export snapshot: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	databaseID, err := sessionExportMetadataValue(
		ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing,
		"database id",
	)
	if err != nil {
		return StartFoldersExportResult{}, err
	}
	archiveID, err := sessionExportMetadataValue(
		ctx, tx, archiveMetadataArchiveIDKey, ErrArchiveIDMissing,
		"archive id",
	)
	if err != nil {
		return StartFoldersExportResult{}, err
	}

	result := StartFoldersExportResult{
		SchemaVersion: StartFoldersExportSchemaVersion,
		ArchiveID:     archiveID,
		DatabaseID:    databaseID,
		Folders:       []StartFolderSummary{},
	}

	local := db.reportingMachine
	if local != "" {
		ids, err := loadMachineIdentities(ctx, tx)
		if err != nil {
			return StartFoldersExportResult{}, fmt.Errorf(
				"loading machine identities: %w", err,
			)
		}
		if localMachines := ids.localSessionMachines(archiveID, local); len(localMachines) > 0 {
			filter := canonicalSessionExportFilter(SessionFilter{
				ActiveSince:      activeSince,
				ExcludeOneShot:   !opts.IncludeOneShot,
				ExcludeAutomated: !opts.IncludeAutomated,
				IncludeChildren:  opts.IncludeChildren,
			})
			b := NewQueryBuilder(SQLiteQueryDialect(), 0)
			where := buildSessionFilterWithBuilder(filter, b, "sessions")
			machinePred := inPredicate("sessions.machine", localMachines, b)

			// SQLite's bare-column MAX() rule binds last_activity_at to a row that
			// achieves MAX(julianday(last_activity_at)) within each start_cwd group.
			query := `
SELECT
	start_cwd,
	COUNT(*) AS session_count,
	last_activity_at,
	MAX(julianday(last_activity_at)) AS max_activity_sort
FROM (
	SELECT
		sessions.start_cwd,
		` + sessionExportLastActivityExprFor("sessions") + ` AS last_activity_at
	FROM sessions
	WHERE ` + where + `
	  AND sessions.start_cwd != ''
	  AND ` + machinePred + `
)
GROUP BY start_cwd
ORDER BY max_activity_sort DESC, start_cwd ASC`

			rows, err := tx.QueryContext(ctx, query, b.Args()...)
			if err != nil {
				return StartFoldersExportResult{}, fmt.Errorf(
					"querying start-folders export: %w", err,
				)
			}
			defer rows.Close()

			for rows.Next() {
				var item StartFolderSummary
				var lastActivity sql.NullString
				var maxSort sql.NullFloat64
				if err := rows.Scan(
					&item.StartFolder,
					&item.SessionCount,
					&lastActivity,
					&maxSort,
				); err != nil {
					return StartFoldersExportResult{}, fmt.Errorf(
						"scanning start-folders export: %w", err,
					)
				}
				if lastActivity.Valid {
					item.LastActivityAt = lastActivity.String
				}
				result.Folders = append(result.Folders, item)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return StartFoldersExportResult{}, fmt.Errorf(
					"iterating start-folders export: %w", err,
				)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return StartFoldersExportResult{}, fmt.Errorf(
			"committing start-folders export snapshot: %w", err,
		)
	}
	return result, nil
}

// localSessionMachines returns every stored sessions.machine value whose
// origin(machine, archiveID) equals local.
func (m machineIdentities) localSessionMachines(archiveID, local string) []string {
	if local == "" {
		return nil
	}
	var out []string
	if local == "archive:"+archiveID {
		out = append(out, "")
	}
	if m.local == local {
		out = append(out, "local")
	}
	if local != "local" && m.aliases[local] == "" {
		out = append(out, local)
	}
	for alias, canonical := range m.aliases {
		if alias != "" && alias != "local" && canonical == local {
			out = append(out, alias)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
