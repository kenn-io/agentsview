package sourcedb

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

const hasTrashedSessionByFilePathQuery = "SELECT 1 FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND deleted_at IS NOT NULL" +
	" LIMIT 1"

// HasTrashedSessionByFilePath returns true when a source path already belongs
// to a trashed row for this agent. Use the path index so each parsed source
// checks only its own rows, rather than scanning every session for the agent.
func (store *Source) HasTrashedSessionByFilePath(ctx context.Context, path, agent string) bool {
	var n int
	_ = store.Reader().QueryRow(ctx, hasTrashedSessionByFilePathQuery, path, agent).Scan(&n)
	return n == 1
}

// SessionSourceCurrent verifies one exact session after an interrupted import.
// Virtual members can have zero size. Repairs mark the mtime or version stale.
func (store *Source) SessionSourceCurrent(ctx context.Context, source db.SessionSourceCursor) bool {
	var current int
	err := store.Reader().QueryRow(ctx, `SELECT 1 FROM sessions
		WHERE id = ? AND agent = ? AND file_path = ? AND source_missing_at IS NULL
		  AND file_mtime <> 0 AND data_version >= ?`,
		source.ID, source.Agent, source.FilePath, db.CurrentDataVersion()).Scan(&current)
	return err == nil
}

// GetSessionFileInfo returns file_size and file_mtime for a session. Used for
// fast skip checks during sync. Missing sources are excluded so an identical
// source restoration cannot be mistaken for fresh.
func (store *Source) GetSessionFileInfo(ctx context.Context,
	id string,
) (size int64, mtime int64, ok bool) {
	var s, m sql.NullInt64
	err := store.Reader().QueryRow(ctx,
		"SELECT file_size, file_mtime FROM sessions WHERE id = ?"+
			" AND source_missing_at IS NULL",
		id,
	).Scan(&s, &m)
	if err != nil {
		return 0, 0, false
	}
	return s.Int64, m.Int64, true
}

// GetSessionFilePathNotSourceMissing returns the stored file_path for a
// session unless its source is missing. Freshness gates use
// it to decide whether a canonical primary row still vouches for its source: a
// source-missing row must not, or a rowless source could never be marked
// fresh, while a user-trashed row keeps its path so trash handling is
// unchanged. It returns "" when no eligible row exists or file_path is NULL.
func (store *Source) GetSessionFilePathNotSourceMissing(ctx context.Context, id string) string {
	var fp sql.NullString
	err := store.Reader().QueryRow(ctx,
		"SELECT file_path FROM sessions WHERE id = ?"+
			" AND source_missing_at IS NULL",
		id,
	).Scan(&fp)
	if err != nil || !fp.Valid {
		return ""
	}
	return fp.String
}

// GetFileInfoByPath returns file_size and file_mtime for a session identified
// by file_path. Missing sources are excluded so a source that returns with
// identical metadata cannot be skipped before revival.
func (store *Source) GetFileInfoByPath(ctx context.Context,
	path string,
) (size int64, mtime int64, ok bool) {
	var s, m sql.NullInt64
	err := store.Reader().QueryRow(ctx,
		"SELECT file_size, file_mtime FROM sessions"+
			" WHERE file_path = ?"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path,
	).Scan(&s, &m)
	if err != nil {
		return 0, 0, false
	}
	return s.Int64, m.Int64, true
}

// GetFileInfoByAgentPath is GetFileInfoByPath scoped to the agent that owns
// the source path. Agent-scoped freshness queries force the path index because
// SQLite otherwise prefers idx_sessions_agent and scans every session for the
// agent once per discovered source, making archive reconciliation quadratic.
const getFileInfoByAgentPathQuery = "SELECT file_size, file_mtime FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND source_missing_at IS NULL" +
	" ORDER BY file_mtime DESC LIMIT 1"

func (store *Source) GetFileInfoByAgentPath(ctx context.Context,
	path, agent string,
) (size int64, mtime int64, ok bool) {
	var s, m sql.NullInt64
	err := store.Reader().QueryRow(ctx, getFileInfoByAgentPathQuery, path, agent).
		Scan(&s, &m)
	if err != nil {
		return 0, 0, false
	}
	return s.Int64, m.Int64, true
}

// GetFileIdentityByAgentPath extends GetFileInfoByAgentPath with the stored
// file identity (inode/device), used by the stat-only freshness gate that
// skips a checkpointed Codex source without hashing its transcript.
func (store *Source) GetFileIdentityByAgentPath(ctx context.Context,
	path, agent string,
) (size int64, mtime int64, inode, device uint64, ok bool) {
	var s, m, i, d sql.NullInt64
	err := store.Reader().QueryRow(ctx,
		"SELECT file_size, file_mtime, file_inode, file_device FROM sessions"+
			" WHERE file_path = ? AND agent = ?"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path, agent,
	).Scan(&s, &m, &i, &d)
	if err != nil || !s.Valid || !m.Valid || !i.Valid || !d.Valid {
		return 0, 0, 0, 0, false
	}
	return s.Int64, m.Int64, uint64(i.Int64), uint64(d.Int64), true
}

// GetCwdByAgentPath returns the stored Cwd for the source owned by agent. A
// source-missing row remains eligible because its positive Cwd is the
// preservation authority when the source is parsed again.
func (store *Source) GetCwdByAgentPath(ctx context.Context, path, agent string) (cwd string, ok bool) {
	err := store.Reader().QueryRow(ctx,
		"SELECT cwd FROM sessions"+
			" INDEXED BY idx_sessions_file_path"+
			" WHERE file_path = ? AND agent = ?"+
			" AND deleted_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path, agent,
	).Scan(&cwd)
	if err != nil {
		return "", false
	}
	return cwd, true
}

// UpdateCwdByAgentPath updates the workspace identity for every active or
// source-missing row at one agent/path identity.
func (store *Source) UpdateCwdByAgentPath(ctx context.Context, path, agent, cwd string) error {
	_, err := store.UpdateCwdByAgentPathCount(ctx, path, agent, cwd)
	return err
}

// UpdateCwdByAgentPathCount returns the number of source rows changed and
// marks them stale so a later admitted parse can refresh project identity.
func (store *Source) UpdateCwdByAgentPathCount(ctx context.Context, path, agent, cwd string) (int, error) {
	if err := store.RequireWritable(); err != nil {
		return 0, err
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	staleVersion := max(db.CurrentDataVersion()-1, 0)
	result, err := store.Writer().Exec(ctx,
		`UPDATE sessions SET
			cwd = ?,
			data_version = `+db.RetryDataVersionSQL+`,
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE file_path = ? AND agent = ?
		 AND cwd IS NOT ?
		 AND deleted_at IS NULL`,
		cwd, staleVersion, staleVersion, path, agent, cwd,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"updating cwd for %s/%s: %w", agent, path, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(
			"counting cwd updates for %s/%s: %w", agent, path, err,
		)
	}
	return int(rows), nil
}

// RecentSessionSource is the stored source of a session whose last recorded
// activity is recent enough that its file may still be growing.
type RecentSessionSource struct {
	ID         string
	FilePath   string
	FileSize   *int64
	FileMtime  *int64
	FileInode  *int64
	FileDevice *int64
	EndedAt    string
}

// recentSessionSourcesSQL takes the machine IN list as its one verb.
const recentSessionSourcesSQL = `
	SELECT id, file_path, file_size, file_mtime, file_inode, file_device, ended_at
	FROM sessions
	WHERE agent = ? AND machine IN %s AND julianday(ended_at) >= julianday(?)
	  AND file_path IS NOT NULL AND file_path != ''
	  AND file_path NOT LIKE 's3://%%'
	  AND deleted_at IS NULL AND source_missing_at IS NULL
	ORDER BY julianday(ended_at) DESC, id LIMIT ?`

// RecentSessionSources lists the live local sessions of an agent, attributed
// to any of machines, whose ended_at is at or after since, newest first at
// SQLite millisecond precision. Object-storage sources have no local file to
// poll.
func (store *Source) RecentSessionSources(ctx context.Context,
	agent string, machines []string, since time.Time, limit int,
) ([]RecentSessionSource, error) {
	if len(machines) == 0 {
		return nil, nil
	}
	machineList, machineArgs := db.InPlaceholders(machines)
	args := append([]any{agent}, machineArgs...)
	args = append(args, since.UTC().Format(time.RFC3339Nano), limit)
	rows, err := store.Reader().Query(ctx,
		fmt.Sprintf(recentSessionSourcesSQL, machineList), args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing recent session sources: %w", err)
	}
	defer rows.Close()
	var sources []RecentSessionSource
	for rows.Next() {
		var source RecentSessionSource
		if err := rows.Scan(
			&source.ID, &source.FilePath, &source.FileSize,
			&source.FileMtime, &source.FileInode, &source.FileDevice,
			&source.EndedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning recent session source: %w", err)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading recent session sources: %w", err)
	}
	return sources, nil
}

// VirtualContainerMemberFreshness is one stored virtual member's freshness
// signal: the newest stored file_mtime for its path, the minimum stored
// data version, and the newest row's fingerprint hash, mirroring
// GetFileInfoByPath, GetDataVersionByPath, and GetFileHashByPath.
type VirtualContainerMemberFreshness struct {
	Agent       string
	Project     string
	MTimeNS     int64
	DataVersion int
	Hash        string
	// Trashed reports that the newest-mtime row is in the user trash.
	Trashed bool
	// Excluded reports a permanently deleted member: no sessions row, only an
	// excluded_sessions ID, so the other fields are zero.
	Excluded bool
}

// VirtualContainerMemberFreshnessRow pairs one virtual member path with its
// folded freshness signal.
type VirtualContainerMemberFreshnessRow struct {
	Path string
	VirtualContainerMemberFreshness
}

const virtualContainerMemberFreshnessQuery = `SELECT file_path, file_mtime, data_version, file_hash,
 deleted_at IS NOT NULL, agent, project FROM sessions INDEXED BY idx_sessions_file_path
 WHERE file_path %s ? AND file_path < ? || '$' AND source_missing_at IS NULL
 ORDER BY file_path, rowid`

// VirtualContainerMemberFreshnessPages returns how many stored member
// freshness pages this archive has listed.
func (store *Source) VirtualContainerMemberFreshnessPages() int64 {
	return store.MemberFreshnessPages.Load()
}

// ListVirtualContainerMemberFreshnessPage returns the freshness signal for
// stored sessions whose file_path is a virtual member of the shared container
// at containerPath ("<containerPath>#<sessionID>"), excluding source-missing
// tombstones: at most limit member paths strictly after afterPath, in
// ascending path order, and whether the container's stored membership is
// exhausted. Permanently deleted members whose excluded_sessions ID is
// idPrefix plus a raw ID merge into the same order at
// "<containerPath>#<raw ID>", marked Excluded; an empty idPrefix skips them.
// Changed-path classification merges a streamed watermark-only
// listing against these pages, so a one-session write flows one candidate
// into the sync pipeline while peak memory stays one page — never the
// container's full membership.
//
// One ordered scan rides idx_sessions_file_path, read lazily up to limit
// paths. '$' is the ASCII successor of '#', so the half-open range covers
// exactly the "<containerPath>#" prefix. A page ends only when the path
// changes, keeping each path's fold complete. Duplicates fold in rowid order:
// MAX(file_mtime), MIN(data_version), and the hash of the first newest-mtime
// row. SQLite's bare-column-from-the-extreme-row guarantee only holds with
// exactly one min/max aggregate, so the fold stays in Go.
func (store *Source) ListVirtualContainerMemberFreshnessPage(
	ctx context.Context, containerPath, idPrefix, afterPath string, limit int,
) ([]VirtualContainerMemberFreshnessRow, bool, error) {
	if containerPath == "" || limit <= 0 {
		return nil, true, nil
	}
	store.MemberFreshnessPages.Add(1)
	lower := containerPath + "#"
	lowerOp := ">="
	if afterPath > lower {
		lower = afterPath
		lowerOp = ">"
	}
	rows, err := store.Reader().QueryContext(ctx,
		fmt.Sprintf(virtualContainerMemberFreshnessQuery, lowerOp),
		lower, containerPath,
	)
	if err != nil {
		return nil, false, fmt.Errorf(
			"listing container member freshness %s: %w", containerPath, err,
		)
	}
	defer rows.Close()
	var paths []string
	members := make(map[string]VirtualContainerMemberFreshness, limit)
	for rows.Next() {
		var path string
		var mtime, version sql.NullInt64
		var hash, agent, project sql.NullString
		var trashed bool
		if err := rows.Scan(&path, &mtime, &version, &hash, &trashed, &agent, &project); err != nil {
			return nil, false, fmt.Errorf(
				"scanning container member freshness %s: %w",
				containerPath, err,
			)
		}
		row := VirtualContainerMemberFreshness{
			Agent: agent.String, Project: project.String,
			MTimeNS:     mtime.Int64,
			DataVersion: int(version.Int64),
			Hash:        hash.String,
			Trashed:     trashed,
		}
		member, seen := members[path]
		if !seen {
			if len(paths) == limit {
				break
			}
			paths = append(paths, path)
			members[path] = row
			continue
		}
		if row.MTimeNS > member.MTimeNS {
			member.MTimeNS = row.MTimeNS
			member.Hash = row.Hash
			member.Agent, member.Project = row.Agent, row.Project
			member.Trashed = row.Trashed
		}
		if row.DataVersion < member.DataVersion {
			member.DataVersion = row.DataVersion
		}
		members[path] = member
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	// An early page boundary leaves rows open. Release this reader before
	// querying exclusions so one page uses only one reader connection.
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	excluded, err := store.listExcludedContainerMemberPaths(
		ctx, containerPath, idPrefix, afterPath, limit,
	)
	if err != nil {
		return nil, false, err
	}
	done := len(paths) < limit && len(excluded) < limit
	merged, excludedSet := mergeContainerMemberPaths(paths, excluded)
	if len(merged) > limit {
		merged = merged[:limit]
		done = false
	}
	if len(merged) == 0 {
		return nil, true, nil
	}
	page := make([]VirtualContainerMemberFreshnessRow, 0, len(merged))
	for _, path := range merged {
		member, stored := members[path]
		if _, ok := excludedSet[path]; ok && !stored {
			member = VirtualContainerMemberFreshness{Excluded: true}
		}
		page = append(page, VirtualContainerMemberFreshnessRow{
			Path:                            path,
			VirtualContainerMemberFreshness: member,
		})
	}
	return page, done, nil
}

// listExcludedContainerMemberPaths returns at most limit virtual paths
// "<containerPath>#<raw ID>" strictly after afterPath, in ascending order,
// for excluded_sessions IDs spelled idPrefix plus a raw ID. The ID range
// rides the primary key, and raw-ID order equals virtual-path order.
func (store *Source) listExcludedContainerMemberPaths(
	ctx context.Context, containerPath, idPrefix, afterPath string, limit int,
) ([]string, error) {
	if idPrefix == "" {
		return nil, nil
	}
	memberPrefix := containerPath + "#"
	lower, lowerOp := idPrefix, ">="
	if raw, ok := strings.CutPrefix(afterPath, memberPrefix); ok && raw != "" {
		lower, lowerOp = idPrefix+raw, ">"
	} else if afterPath >= containerPath+"$" {
		return nil, nil
	}
	last := idPrefix[len(idPrefix)-1]
	upper := idPrefix[:len(idPrefix)-1] + string(rune(last+1))
	rows, err := store.Reader().QueryContext(ctx,
		"SELECT id FROM excluded_sessions WHERE id "+lowerOp+" ? AND id < ?"+
			" ORDER BY id LIMIT ?",
		lower, upper, limit,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"listing excluded container members %s: %w", containerPath, err,
		)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning excluded container member %s: %w", containerPath, err,
			)
		}
		if raw := strings.TrimPrefix(id, idPrefix); raw != "" {
			paths = append(paths, memberPrefix+raw)
		}
	}
	return paths, rows.Err()
}

// mergeContainerMemberPaths merges two ascending path lists without
// duplicates and reports which paths came from the excluded list.
func mergeContainerMemberPaths(
	stored, excluded []string,
) ([]string, map[string]struct{}) {
	excludedSet := make(map[string]struct{}, len(excluded))
	for _, path := range excluded {
		excludedSet[path] = struct{}{}
	}
	merged := make([]string, 0, len(stored)+len(excluded))
	i, j := 0, 0
	for i < len(stored) && j < len(excluded) {
		switch {
		case stored[i] < excluded[j]:
			merged = append(merged, stored[i])
			i++
		case excluded[j] < stored[i]:
			merged = append(merged, excluded[j])
			j++
		default:
			merged = append(merged, stored[i])
			i++
			j++
		}
	}
	if i < len(stored) {
		merged = append(merged, stored[i:]...)
	}
	if j < len(excluded) {
		merged = append(merged, excluded[j:]...)
	}
	return merged, excludedSet
}

// GetProjectByPath returns the stored project for the newest
// non-deleted session matching file_path.
func (store *Source) GetProjectByPath(ctx context.Context, path string) (project string, ok bool) {
	err := store.Reader().QueryRow(ctx,
		"SELECT project FROM sessions"+
			" WHERE file_path = ?"+
			" AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path,
	).Scan(&project)
	if err != nil {
		return "", false
	}
	return project, true
}

// GetProjectByAgentPath is GetProjectByPath scoped to the agent that owns the
// source path.
func (store *Source) GetProjectByAgentPath(ctx context.Context,
	path, agent string,
) (project string, ok bool) {
	err := store.Reader().QueryRow(ctx,
		"SELECT project FROM sessions"+
			" WHERE file_path = ? AND agent = ?"+
			" AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path, agent,
	).Scan(&project)
	if err != nil {
		return "", false
	}
	return project, true
}

// ProjectInputsByAgentPath returns the directory and branch from which
// a single-session transcript's project can be derived again.
func (store *Source) ProjectInputsByAgentPath(ctx context.Context, path, agent string) (cwd, branch string, ok bool) {
	err := store.Reader().QueryRow(ctx, `
		SELECT cwd, git_branch FROM sessions
		WHERE file_path = ? AND agent = ? AND deleted_at IS NULL AND source_missing_at IS NULL
		ORDER BY file_mtime DESC LIMIT 1`, path, agent).Scan(&cwd, &branch)
	return cwd, branch, err == nil
}

// GetSourceRepairStateByPath returns the newest active session's project and
// file metadata plus the minimum active parser data version for one source
// path. It combines the lightweight self-healing checks used by hot sync paths
// into one query.
func (store *Source) GetSourceRepairStateByPath(ctx context.Context,
	path string,
) (
	project string,
	dataVersion int,
	fileSize int64,
	fileMtime int64,
	ok bool,
) {
	err := store.Reader().QueryRow(ctx, `
		SELECT project, file_size, file_mtime, (
			SELECT MIN(data_version)
			FROM sessions
			WHERE file_path = ? AND deleted_at IS NULL
			  AND source_missing_at IS NULL
		)
		FROM sessions
		WHERE file_path = ? AND deleted_at IS NULL
		  AND source_missing_at IS NULL
		ORDER BY file_mtime DESC
		LIMIT 1`, path, path,
	).Scan(&project, &fileSize, &fileMtime, &dataVersion)
	if err != nil {
		return "", 0, 0, 0, false
	}
	return project, dataVersion, fileSize, fileMtime, true
}

// GetSourceRepairStateByAgentPath is GetSourceRepairStateByPath scoped to the
// agent that owns the source path.
func (store *Source) GetSourceRepairStateByAgentPath(ctx context.Context,
	path, agent string,
) (
	project string,
	dataVersion int,
	fileSize int64,
	fileMtime int64,
	ok bool,
) {
	err := store.Reader().QueryRow(ctx, `
		SELECT project, file_size, file_mtime, (
			SELECT MIN(data_version)
			FROM sessions
			WHERE file_path = ? AND agent = ? AND deleted_at IS NULL
			  AND source_missing_at IS NULL
		)
		FROM sessions
		WHERE file_path = ? AND agent = ? AND deleted_at IS NULL
		  AND source_missing_at IS NULL
		ORDER BY file_mtime DESC
		LIMIT 1`, path, agent, path, agent,
	).Scan(&project, &fileSize, &fileMtime, &dataVersion)
	if err != nil {
		return "", 0, 0, 0, false
	}
	return project, dataVersion, fileSize, fileMtime, true
}

// GetFileHashByPath returns the stored file_hash for a non-source-missing
// session matching file_path, preferring the most recently modified row.
// The bool is false when no row exists or the column is NULL. Used
// by the Shelley skip to compare a per-conversation content
// fingerprint alongside file_mtime.
func (store *Source) GetFileHashByPath(ctx context.Context, path string) (hash string, ok bool) {
	var h sql.NullString
	err := store.Reader().QueryRow(ctx,
		"SELECT file_hash FROM sessions"+
			" WHERE file_path = ?"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path,
	).Scan(&h)
	if err != nil {
		return "", false
	}
	return h.String, h.Valid
}

// GetFileHashByAgentPath is GetFileHashByPath scoped to the agent that owns
// the source path.
const getFileHashByAgentPathQuery = "SELECT file_hash FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND source_missing_at IS NULL" +
	" ORDER BY file_mtime DESC LIMIT 1"

func (store *Source) GetFileHashByAgentPath(ctx context.Context,
	path, agent string,
) (hash string, ok bool) {
	var h sql.NullString
	err := store.Reader().QueryRow(ctx, getFileHashByAgentPathQuery, path, agent).
		Scan(&h)
	if err != nil {
		return "", false
	}
	return h.String, h.Valid
}

// ListSessionIDsByFilePath returns non-deleted session IDs for a source path
// and agent. Used by parsers whose canonical session ID can change while the
// underlying source file remains the same.
func (store *Source) ListSessionIDsByFilePath(ctx context.Context, path, agent string) ([]string, error) {
	rows, err := store.Reader().Query(ctx,
		"SELECT id FROM sessions"+
			" WHERE file_path = ? AND agent = ? AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" ORDER BY id",
		path, agent,
	)
	if err != nil {
		return nil, fmt.Errorf("listing session IDs by file path: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning session ID by file path: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session IDs by file path: %w", err)
	}
	return ids, nil
}

// SessionPathRecord is a session id with the source file recorded for it,
// from a stored row or from a permanent deletion.
type SessionPathRecord struct {
	ID            string
	FilePath      string
	SourceMissing bool
	Excluded      bool
	MessageCount  int
	Trashed       bool
}

const sessionPathRecordQuery = "SELECT id, COALESCE(file_path, ''), source_missing_at IS NOT NULL, 0, message_count, deleted_at IS NOT NULL FROM sessions WHERE "

// ListSessionPathRecords returns the records for baseID and every id
// parser.AltSessionID derives from it, stored rows first, then deletions.
func (store *Source) ListSessionPathRecords(ctx context.Context, baseID string) ([]SessionPathRecord, error) {
	const match = "(id = ? OR (id >= ? AND id < ?))"
	low, high := baseID+"_alt-", baseID+"_alt."
	return store.querySessionPathRecords(ctx,
		sessionPathRecordQuery+match+
			" UNION ALL SELECT id, COALESCE(file_path, ''), 0, 1, 0, 0 FROM excluded_sessions WHERE "+match,
		baseID, low, high, baseID, low, high,
	)
}

// ListSessionPathRecordsForAgents returns the stored rows of the given agents.
// A rebuild loads it once from the original archive.
func (store *Source) ListSessionPathRecordsForAgents(ctx context.Context, agents []string) ([]SessionPathRecord, error) {
	if len(agents) == 0 {
		return nil, nil
	}
	args := make([]any, len(agents))
	for i, agent := range agents {
		args[i] = agent
	}
	return store.querySessionPathRecords(ctx,
		sessionPathRecordQuery+"agent IN (?"+strings.Repeat(",?", len(agents)-1)+")", args...,
	)
}

func (store *Source) querySessionPathRecords(ctx context.Context, query string, args ...any) ([]SessionPathRecord, error) {
	rows, err := store.Reader().Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing session path records: %w", err)
	}
	defer rows.Close()
	var records []SessionPathRecord
	for rows.Next() {
		var r SessionPathRecord
		if err := rows.Scan(&r.ID, &r.FilePath, &r.SourceMissing, &r.Excluded, &r.MessageCount, &r.Trashed); err != nil {
			return nil, fmt.Errorf("scanning session path record: %w", err)
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// ListStaleForkSessionOwnerships returns every active fork row written by an
// older parser data version for one agent, with its stored machine and source
// path. A rebuild loads this once from the write-barriered original archive so
// per-file legacy fork checks read memory instead of opening archive
// connections while the replacement database is being written.
func (store *Source) ListStaleForkSessionOwnerships(ctx context.Context,
	agent string,
) ([]db.SessionSourceOwnership, error) {
	rows, err := store.Reader().Query(ctx,
		"SELECT id, machine, file_path FROM sessions"+
			" WHERE agent = ? AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" AND relationship_type = 'fork' AND data_version < ?"+
			" AND file_path IS NOT NULL"+
			" ORDER BY file_path, id",
		agent, db.DataVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("listing stale fork session ownerships: %w", err)
	}
	defer rows.Close()

	var ownerships []db.SessionSourceOwnership
	for rows.Next() {
		var ownership db.SessionSourceOwnership
		if err := rows.Scan(
			&ownership.ID, &ownership.Machine, &ownership.FilePath,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning stale fork session ownership: %w", err,
			)
		}
		ownership.Agent = agent
		ownerships = append(ownerships, ownership)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating stale fork session ownerships: %w", err,
		)
	}
	return ownerships, nil
}

// ListStaleForkSessionIDsByFilePath returns active fork rows written by an
// older parser data version for one provider-owned source path. Both signals
// are required before a caller may treat a row omitted by a current complete
// parse as a legacy fork artifact rather than parser presence drift.
func (store *Source) ListStaleForkSessionIDsByFilePath(ctx context.Context,
	path, agent string,
) ([]string, error) {
	rows, err := store.Reader().Query(ctx,
		"SELECT id FROM sessions"+
			" WHERE file_path = ? AND agent = ? AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" AND relationship_type = 'fork' AND data_version < ?"+
			" ORDER BY id",
		path, agent, db.DataVersion,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"listing stale fork session IDs by file path: %w", err,
		)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning stale fork session ID by file path: %w", err,
			)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating stale fork session IDs by file path: %w", err,
		)
	}
	return ids, nil
}

const descendantSessionRootBatchSize = 100

// ListActiveDescendantSessionSourcePaths returns the source paths of active
// descendants already linked beneath parentIDs. Both the seed and recursive
// steps use idx_sessions_parent, so work scales with the affected subagent
// trees rather than every archived session.
func (store *Source) ListActiveDescendantSessionSourcePaths(
	ctx context.Context,
	machine, agent string,
	parentIDs []string,
) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var paths []string
	for start := 0; start < len(parentIDs); start += descendantSessionRootBatchSize {
		if err := func() error {
			end := min(start+descendantSessionRootBatchSize, len(parentIDs))
			batch := parentIDs[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
			query := `
			WITH RECURSIVE descendants(id, file_path) AS (
				SELECT id, file_path
				  FROM sessions INDEXED BY idx_sessions_parent
				 WHERE parent_session_id IS NOT NULL
				   AND parent_session_id IN (` + placeholders + `)
				   AND machine = ? AND agent = ? AND deleted_at IS NULL
				   AND source_missing_at IS NULL
				UNION
				SELECT s.id, s.file_path
				  FROM sessions AS s INDEXED BY idx_sessions_parent
				  JOIN descendants AS d ON s.parent_session_id = d.id
				 WHERE s.parent_session_id IS NOT NULL
				   AND s.machine = ? AND s.agent = ? AND s.deleted_at IS NULL
				   AND s.source_missing_at IS NULL
			)
			SELECT file_path
			  FROM descendants
			 WHERE file_path IS NOT NULL AND file_path <> ''
			 ORDER BY file_path`
			args := make([]any, 0, len(batch)+4)
			for _, id := range batch {
				args = append(args, id)
			}
			args = append(args, machine, agent, machine, agent)
			rows, err := store.Reader().QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf(
					"listing active descendant session sources: %w", err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var path string
				if err := rows.Scan(&path); err != nil {
					_ = rows.Close()
					return fmt.Errorf(
						"scanning active descendant session source: %w", err,
					)
				}
				if _, exists := seen[path]; exists {
					continue
				}
				seen[path] = struct{}{}
				paths = append(paths, path)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf(
					"iterating active descendant session sources: %w", err,
				)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf(
					"closing active descendant session sources: %w", err,
				)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// storedSourcePathHintRootBatchSize bounds the roots in one hint query. It is
// a variable so tests can cross a batch with a few roots.
var storedSourcePathHintRootBatchSize = 100

// WatchReconcileSourcePageSize bounds each watcher reconciliation ownership
// page. The engine releases every page before requesting the next one, so its
// live Go memory does not scale with the number of archived sessions. It is a
// variable so tests can span several pages with a few sessions.
var WatchReconcileSourcePageSize = 128

// watchReconcileOwnershipScopeBatchSize bounds the SQL expression and bind
// parameter count independently of the number of configured provider roots.
const watchReconcileOwnershipScopeBatchSize = 32

// SessionSourceAttribution is one distinct immutable machine label represented
// by active sessions at an exact provider source.
type SessionSourceAttribution struct {
	Machine  string
	Agent    string
	FilePath string
}

// ListActiveSessionSourceOwnershipScopesPage returns one stable keyset page
// across a provider's bounded physical scopes. Machine is an exact stored key,
// including the empty key retained by legacy sessions. Normalization
// deduplicates repeated declarations before building the query.
func (store *Source) ListActiveSessionSourceOwnershipScopesPage(
	ctx context.Context,
	machine string,
	agent string,
	scopes []db.StoredSourcePathHintScope,
	after db.SessionSourceCursor,
) ([]db.SessionSourceOwnership, error) {
	scopes = normalizeStoredSourcePathHintScopes(scopes)
	if agent == "" || len(scopes) == 0 {
		return nil, nil
	}
	if after.Agent != "" && after.Agent != agent {
		return nil, fmt.Errorf(
			"source ownership cursor agent %q does not match %q", after.Agent, agent,
		)
	}
	var ownership []db.SessionSourceOwnership
	for start := 0; start < len(scopes); start += watchReconcileOwnershipScopeBatchSize {
		end := min(start+watchReconcileOwnershipScopeBatchSize, len(scopes))
		page, err := store.listActiveSessionSourceOwnershipScopeBatch(
			ctx, machine, agent, scopes[start:end], after,
		)
		if err != nil {
			return nil, err
		}
		ownership = mergeSessionSourceOwnershipPages(
			ownership, page, WatchReconcileSourcePageSize,
		)
	}
	return ownership, nil
}

func (store *Source) listActiveSessionSourceOwnershipScopeBatch(
	ctx context.Context,
	machine string,
	agent string,
	scopes []db.StoredSourcePathHintScope,
	after db.SessionSourceCursor,
) ([]db.SessionSourceOwnership, error) {
	rootClauses := make([]string, 0, len(scopes))
	args := []any{machine, agent}
	for _, scope := range scopes {
		root := scope.Path
		likeRoot := sqliteLikeEscape(root)
		// A drive root or share root already ends in a separator, so the
		// child prefix must not add a second one: stored children carry one.
		childPrefix := likeRoot + string(filepath.Separator) + "%"
		if strings.HasSuffix(root, string(filepath.Separator)) {
			childPrefix = likeRoot + "%"
		}
		rootClause := `(b.file_path = ? OR b.file_path LIKE ? ESCAPE '!')`
		args = append(args, root, childPrefix)
		if scope.IncludeVirtualMembers {
			// Mirror storedSourcePathHintInRoot: a virtual member is the
			// container plus '#' and a nonempty single segment. Nested stored
			// paths such as root+"#backup/session.json" belong to other
			// sources and must not be claimed (and later tombstoned) here.
			rootClause = `(` + rootClause + ` OR (b.file_path > ? AND b.file_path < ?
				AND b.file_path NOT LIKE ? ESCAPE '!'
				AND b.file_path NOT LIKE ? ESCAPE '!'))`
			args = append(args, root+"#", root+"$",
				likeRoot+`#%/%`, likeRoot+`#%\%`)
		}
		rootClauses = append(rootClauses, rootClause)
	}
	rootClause := `(` + strings.Join(rootClauses, ` OR `) + `)`
	args = append(args,
		after.FilePath, after.FilePath, after.ID,
		WatchReconcileSourcePageSize,
	)
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT s.machine, s.agent, s.id, s.file_path
		FROM local_session_source_baselines AS b
		JOIN sessions AS s
		  ON s.id = b.session_id
		 AND s.machine = b.machine
		 AND s.agent = b.agent
		 AND s.file_path = b.file_path
		WHERE b.machine = ?
		  AND b.agent = ?
		  AND s.deleted_at IS NULL
		  AND s.source_missing_at IS NULL
		  AND `+rootClause+`
		  AND (b.file_path > ? OR (b.file_path = ? AND b.session_id > ?))
		ORDER BY b.file_path, b.session_id
		LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing active session source ownership: %w", err)
	}
	defer rows.Close()

	ownership := make([]db.SessionSourceOwnership, 0, WatchReconcileSourcePageSize)
	for rows.Next() {
		var item db.SessionSourceOwnership
		if err := rows.Scan(
			&item.Machine, &item.Agent, &item.ID, &item.FilePath,
		); err != nil {
			return nil, fmt.Errorf("scanning active session source ownership: %w", err)
		}
		ownership = append(ownership, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating active session source ownership: %w", err)
	}
	return ownership, nil
}

func mergeSessionSourceOwnershipPages(
	left, right []db.SessionSourceOwnership,
	limit int,
) []db.SessionSourceOwnership {
	// Every batch returns its first page after the same cursor. Keeping the
	// smallest unique limit across those prefixes therefore produces the first
	// global page without retaining work proportional to the number of scopes.
	combined := make([]db.SessionSourceOwnership, 0, min(len(left)+len(right), limit*2))
	combined = append(combined, left...)
	combined = append(combined, right...)
	sort.Slice(combined, func(i, j int) bool {
		if combined[i].FilePath != combined[j].FilePath {
			return combined[i].FilePath < combined[j].FilePath
		}
		return combined[i].ID < combined[j].ID
	})
	merged := combined[:0]
	for _, item := range combined {
		if len(merged) > 0 {
			previous := merged[len(merged)-1]
			if item.FilePath == previous.FilePath && item.ID == previous.ID {
				continue
			}
		}
		merged = append(merged, item)
		if len(merged) == limit {
			break
		}
	}
	return merged
}

// BaselineActiveSessionSourcePaths marks exact active local ownerships as
// observed. Machine is an exact stored key, including the empty key retained by
// legacy sessions. Callers pass one bounded discovery page or changed-path
// batch at a time so this update never scales its live memory with the archive.
func (store *Source) BaselineActiveSessionSourcePaths(
	ctx context.Context,
	machine string,
	sources []db.SessionSourcePath,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(sources) == 0 {
		return nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := baselineActiveSessionSourcePathsTx(
		ctx, tx, machine, sources,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline transaction: %w", err)
	}
	return nil
}

// BaselineActiveSessionSourceOwnerships marks only the supplied exact active
// ownerships as observed. It is used when source-wide admission would include
// archived members that a per-session policy deliberately rejects.
func (store *Source) BaselineActiveSessionSourceOwnerships(
	ctx context.Context,
	ownerships []db.SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ownerships) == 0 {
		return nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting exact source baseline transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := baselineActiveSessionSourceOwnershipsTx(
		ctx, tx, ownerships,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing exact source baselines: %w", err)
	}
	return nil
}

// CopySessionSourceOwnershipBaselinesFrom copies deletion proof from another
// archive only for the supplied exact active ownerships. Rebuilds use this for
// admitted archive-only members without granting proof to unrelated or
// policy-rejected orphaned sessions.
func (store *Source) CopySessionSourceOwnershipBaselinesFrom(
	ctx context.Context,
	sourcePath string,
	ownerships []db.SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ownerships) == 0 {
		return nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring source baseline copy connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source baseline archive: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(ctx, "DETACH DATABASE old_db")
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline copy transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if db.OldDBHasTable(ctx, tx, "local_session_source_baselines") {
		for _, ownership := range ownerships {
			if ownership.ID == "" || ownership.Agent == "" || ownership.FilePath == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO main.local_session_source_baselines
					(session_id, machine, agent, file_path)
				SELECT b.session_id, b.machine, b.agent, b.file_path
				FROM old_db.local_session_source_baselines AS b
				JOIN main.sessions AS s
				  ON s.id = b.session_id
				 AND s.machine = b.machine
				 AND s.agent = b.agent
				 AND s.file_path = b.file_path
				WHERE b.session_id = ? AND b.machine = ?
				  AND b.agent = ? AND b.file_path = ?
				  AND s.deleted_at IS NULL
				  AND s.source_missing_at IS NULL
				ON CONFLICT(session_id) DO UPDATE SET
					machine = excluded.machine,
					agent = excluded.agent,
					file_path = excluded.file_path`,
				ownership.ID, ownership.Machine,
				ownership.Agent, ownership.FilePath,
			); err != nil {
				return fmt.Errorf(
					"copying exact session source baseline: %w", err,
				)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline copy: %w", err)
	}
	return nil
}

// RemoveSessionSourceOwnershipBaselines revokes deletion proof only for the
// supplied exact ownerships. It preserves other active rows sharing the same
// source path.
func (store *Source) RemoveSessionSourceOwnershipBaselines(
	ctx context.Context,
	ownerships []db.SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ownerships) == 0 {
		return nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting exact source baseline removal: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := removeSessionSourceOwnershipBaselinesTx(
		ctx, tx, ownerships,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing exact source baseline removal: %w", err)
	}
	return nil
}

// RemoveSessionSourceBaselines revokes deletion proof for the supplied source
// paths across every stored machine attribution.
func (store *Source) RemoveSessionSourceBaselines(
	ctx context.Context,
	sources []db.SessionSourcePath,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(sources) == 0 {
		return nil
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline removal: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteSessionSourceBaselinesAcrossMachinesTx(
		ctx, tx, sources, "rejected",
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline removal: %w", err)
	}
	return nil
}

// ReplaceActiveSessionSourceBaselines makes admitted the exact subset of a
// bounded candidate page that carries deletion proof. Machine is an exact
// stored key, including the empty key retained by legacy sessions. Existing
// proof for rejected candidates is removed in the same transaction that admits
// the successful candidates.
//
// The replacement is a diff, not a rewrite: warm no-op syncs replay every
// unchanged archived source as an admitted candidate each pass, so unchanged
// admitted rows must not be touched. Only rejected pairs, missing or changed
// admitted rows, and admitted-pair rows no longer backed by an active session
// with the same ownership (moved or tombstoned sessions) produce writes.
func (store *Source) ReplaceActiveSessionSourceBaselines(
	ctx context.Context,
	machine string,
	candidates []db.SessionSourcePath,
	admitted []db.SessionSourcePath,
) error {
	return store.ReplaceActiveSessionSourceBaselinesWithExceptions(
		ctx, machine, candidates, admitted, nil, nil,
	)
}

// ReplaceActiveSessionSourceBaselinesWithExceptions replaces source-wide
// deletion proof and applies per-session CWD exceptions in one transaction.
// This prevents a canceled or failed pass from committing broad proof before
// it revokes proof from rejected members of the same source.
func (store *Source) ReplaceActiveSessionSourceBaselinesWithExceptions(
	ctx context.Context,
	machine string,
	candidates []db.SessionSourcePath,
	admitted []db.SessionSourcePath,
	exactAdmitted []db.SessionSourceOwnership,
	exactRejected []db.SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(candidates) == 0 && len(exactAdmitted) == 0 &&
		len(exactRejected) == 0 {
		return nil
	}
	rejected := rejectedSourceCandidates(candidates, admitted)
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline replacement transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteSessionSourceBaselinesTx(
		ctx, tx, machine, rejected, "", "rejected",
	); err != nil {
		return err
	}
	if err := baselineActiveSessionSourcePathsTx(
		ctx, tx, machine, admitted,
	); err != nil {
		return err
	}
	if err := deleteSessionSourceBaselinesTx(
		ctx, tx, machine, admitted, `
			  AND NOT EXISTS (
				SELECT 1 FROM sessions AS s
				WHERE s.id = local_session_source_baselines.session_id
				  AND s.machine = local_session_source_baselines.machine
				  AND s.agent = local_session_source_baselines.agent
				  AND s.file_path = local_session_source_baselines.file_path
				  AND s.deleted_at IS NULL
				  AND s.source_missing_at IS NULL
			  )`, "stale admitted",
	); err != nil {
		return err
	}
	if err := removeSessionSourceOwnershipBaselinesTx(
		ctx, tx, exactRejected,
	); err != nil {
		return err
	}
	if err := baselineActiveSessionSourceOwnershipsTx(
		ctx, tx, exactAdmitted,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline replacement: %w", err)
	}
	return nil
}

func baselineActiveSessionSourceOwnershipsTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerships []db.SessionSourceOwnership,
) error {
	for _, ownership := range ownerships {
		if ownership.ID == "" || ownership.Agent == "" || ownership.FilePath == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO local_session_source_baselines
				(session_id, machine, agent, file_path)
			SELECT id, machine, agent, file_path
			FROM sessions
			WHERE id = ? AND machine = ? AND agent = ? AND file_path = ?
			  AND deleted_at IS NULL
			  AND source_missing_at IS NULL
			ON CONFLICT(session_id) DO UPDATE SET
				machine = excluded.machine,
				agent = excluded.agent,
				file_path = excluded.file_path
			WHERE local_session_source_baselines.machine IS NOT excluded.machine
			   OR local_session_source_baselines.agent IS NOT excluded.agent
			   OR local_session_source_baselines.file_path IS NOT excluded.file_path`,
			ownership.ID, ownership.Machine,
			ownership.Agent, ownership.FilePath,
		); err != nil {
			return fmt.Errorf("baselining exact active session ownership: %w", err)
		}
	}
	return nil
}

func removeSessionSourceOwnershipBaselinesTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerships []db.SessionSourceOwnership,
) error {
	for _, ownership := range ownerships {
		if ownership.ID == "" || ownership.Agent == "" || ownership.FilePath == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_session_source_baselines
			WHERE session_id = ? AND machine = ? AND agent = ? AND file_path = ?`,
			ownership.ID, ownership.Machine,
			ownership.Agent, ownership.FilePath,
		); err != nil {
			return fmt.Errorf("removing exact session source baseline: %w", err)
		}
	}
	return nil
}

// rejectedSourceCandidates returns the candidates not admitted, preserving
// candidate order. Admission is exact (agent, file_path) pair equality.
func rejectedSourceCandidates(
	candidates []db.SessionSourcePath, admitted []db.SessionSourcePath,
) []db.SessionSourcePath {
	admittedSet := make(map[db.SessionSourcePath]struct{}, len(admitted))
	for _, source := range admitted {
		admittedSet[source] = struct{}{}
	}
	rejected := make([]db.SessionSourcePath, 0, max(0, len(candidates)-len(admitted)))
	for _, source := range candidates {
		if _, ok := admittedSet[source]; ok {
			continue
		}
		rejected = append(rejected, source)
	}
	return rejected
}

// deleteSessionSourceBaselinesTx removes baseline rows matching the sources'
// (agent, file_path) pairs under machine, restricted by an optional extra
// condition, chunked to stay under SQLite's bind-variable limit.
func deleteSessionSourceBaselinesTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	sources []db.SessionSourcePath,
	condition string,
	what string,
) error {
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		execArgs := append([]any{machine}, args...)
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_session_source_baselines
			WHERE machine = ? AND `+filter+condition, execArgs...,
		); err != nil {
			return fmt.Errorf(
				"removing %s session source baselines: %w", what, err,
			)
		}
	}
	return nil
}

func deleteSessionSourceBaselinesAcrossMachinesTx(
	ctx context.Context,
	tx *sql.Tx,
	sources []db.SessionSourcePath,
	what string,
) error {
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_session_source_baselines
			WHERE `+filter, args...,
		); err != nil {
			return fmt.Errorf(
				"removing %s session source baselines across machines: %w",
				what, err,
			)
		}
	}
	return nil
}

// baselinePairChunk bounds how many (agent, file_path) pairs bind into one
// set-based baseline statement. Warm no-op reconciliation replays a full
// discovery page (up to reconciliationPageSize) of unchanged sources every
// pass, so folding those per-source round trips into a handful of set-based
// statements keeps the unchanged path from allocating one prepared-statement
// exec per archived source. The chunk keeps the bind-variable count well under
// SQLite's default limit regardless of the caller's page size.
var baselinePairChunk = 200

// buildSourcePairFilter renders a row-value IN clause matching each non-empty
// (agent, file_path) pair and returns the SQL fragment plus its bind arguments
// in pair order. It returns ok=false when the batch holds no usable pair.
func buildSourcePairFilter(sources []db.SessionSourcePath) (string, []any, bool) {
	args := make([]any, 0, len(sources)*2)
	var sb strings.Builder
	sb.Grow(len("(agent, file_path) IN (VALUES )") + len(sources)*len("(?,?),"))
	sb.WriteString("(agent, file_path) IN (VALUES ")
	for _, source := range sources {
		if source.Agent == "" || source.FilePath == "" {
			continue
		}
		if len(args) > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("(?,?)")
		args = append(args, source.Agent, source.FilePath)
	}
	if len(args) == 0 {
		return "", nil, false
	}
	sb.WriteString(")")
	return sb.String(), args, true
}

// ListActiveSessionSourceAttributions returns every distinct machine label
// represented by active rows at the requested exact sources. A shared provider
// database may contain sessions admitted under multiple immutable labels, so
// the result is intentionally not collapsed to one machine per path.
func (store *Source) ListActiveSessionSourceAttributions(
	ctx context.Context,
	sources []db.SessionSourcePath,
) ([]SessionSourceAttribution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[SessionSourceAttribution]struct{})
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		if err := func() error {
			rows, err := store.Reader().QueryContext(ctx, `
			SELECT DISTINCT machine, agent, file_path
			FROM sessions
			WHERE `+filter+`
			  AND file_path IS NOT NULL
			  AND deleted_at IS NULL
			  AND source_missing_at IS NULL`, args...)
			if err != nil {
				return fmt.Errorf("listing active session source attributions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var attribution SessionSourceAttribution
				if err := rows.Scan(
					&attribution.Machine,
					&attribution.Agent,
					&attribution.FilePath,
				); err != nil {
					_ = rows.Close()
					return fmt.Errorf(
						"scanning active session source attribution: %w", err,
					)
				}
				seen[attribution] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf(
					"iterating active session source attributions: %w", err,
				)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf(
					"closing active session source attributions: %w", err,
				)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	attributions := make([]SessionSourceAttribution, 0, len(seen))
	for attribution := range seen {
		attributions = append(attributions, attribution)
	}
	sort.Slice(attributions, func(i, j int) bool {
		if attributions[i].Machine != attributions[j].Machine {
			return attributions[i].Machine < attributions[j].Machine
		}
		if attributions[i].Agent != attributions[j].Agent {
			return attributions[i].Agent < attributions[j].Agent
		}
		return attributions[i].FilePath < attributions[j].FilePath
	})
	return attributions, nil
}

func baselineActiveSessionSourcePathsTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	sources []db.SessionSourcePath,
) error {
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		execArgs := append([]any{machine}, args...)
		if _, err := tx.ExecContext(ctx, baselineActiveSessionSourcePathsQuery(filter), execArgs...); err != nil {
			return fmt.Errorf("baselining active session source paths: %w", err)
		}
	}
	return nil
}

func baselineActiveSessionSourcePathsQuery(filter string) string {
	// Seek the admitted paths instead of scanning every session on the machine.
	return `
			INSERT INTO local_session_source_baselines
				(session_id, machine, agent, file_path)
			SELECT id, machine, agent, file_path
			FROM sessions INDEXED BY idx_sessions_file_path
			WHERE machine = ? AND ` + filter + `
			  AND file_path IS NOT NULL AND deleted_at IS NULL
			  AND source_missing_at IS NULL
			ON CONFLICT(session_id) DO UPDATE SET
				machine = excluded.machine,
				agent = excluded.agent,
				file_path = excluded.file_path
			WHERE local_session_source_baselines.machine IS NOT excluded.machine
			   OR local_session_source_baselines.agent IS NOT excluded.agent
			   OR local_session_source_baselines.file_path IS NOT excluded.file_path`
}

// MarkSessionSourceMissing records unavailable source material only while the
// row is still owned by the exact agent and source observed by reconciliation.
// It deliberately does not change user-owned deletion state.
func (store *Source) MarkSessionSourceMissing(
	ctx context.Context,
	machine string,
	agent string,
	id string,
	filePath string,
) (bool, error) {
	store.Mu.Lock()
	defer store.Mu.Unlock()
	result, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET source_missing_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE machine = ? AND agent = ? AND id = ? AND file_path = ?
		  AND source_missing_at IS NULL
		  AND EXISTS (
			SELECT 1 FROM local_session_source_baselines AS b
			WHERE b.session_id = sessions.id
			  AND b.machine = sessions.machine
			  AND b.agent = sessions.agent
			  AND b.file_path = sessions.file_path
		  )`,
		machine, agent, id, filePath,
	)
	if err != nil {
		return false, fmt.Errorf("marking exact session source missing: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting exact missing session source: %w", err)
	}
	return count > 0, nil
}

// ListStoredSourcePathHints returns active source paths for agent whose stored
// file_path falls under any affected source prefix. It is used by provider
// changed-path comparison to avoid losing sessions when the changed path is a
// sidecar or database event rather than the exact persisted source path.
func (store *Source) ListStoredSourcePathHints(
	agent string,
	scopes []db.StoredSourcePathHintScope,
) ([]string, error) {
	return store.ListStoredSourcePathHintsContext(
		context.Background(), agent, scopes,
	)
}

// ListStoredSourcePathHintsContext is ListStoredSourcePathHints with
// caller-controlled cancellation for watcher classification.
func (store *Source) ListStoredSourcePathHintsContext(
	ctx context.Context,
	agent string,
	scopes []db.StoredSourcePathHintScope,
) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if agent == "" {
		return nil, nil
	}
	scopes = normalizeStoredSourcePathHintScopes(scopes)
	if len(scopes) == 0 {
		return nil, nil
	}

	seen := make(map[string]struct{})
	var hints []string
	for start := 0; start < len(scopes); start += storedSourcePathHintRootBatchSize {
		if err := func() error {
			end := min(start+storedSourcePathHintRootBatchSize, len(scopes))
			batch := scopes[start:end]
			query, args := storedSourcePathHintQuery(agent, batch)
			rows, err := store.Reader().QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("listing stored source path hints: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var path string
				if err := rows.Scan(&path); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scanning stored source path hint: %w", err)
				}
				path = db.CleanStoredSourcePathHint(path)
				if !db.StoredSourcePathHintInAnyRoot(path, batch) {
					continue
				}
				if _, ok := seen[path]; ok {
					continue
				}
				seen[path] = struct{}{}
				hints = append(hints, path)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("closing stored source path hint rows: %w", err)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating stored source path hints: %w", err)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sort.Strings(hints)
	return hints, nil
}

func normalizeStoredSourcePathHintScopes(
	scopes []db.StoredSourcePathHintScope,
) []db.StoredSourcePathHintScope {
	byPath := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		path := db.CleanStoredSourcePathHint(scope.Path)
		if path == "" || path == "." {
			continue
		}
		byPath[path] = byPath[path] || scope.IncludeVirtualMembers
	}
	out := make([]db.StoredSourcePathHintScope, 0, len(byPath))
	for path, includeVirtualMembers := range byPath {
		out = append(out, db.StoredSourcePathHintScope{
			Path: path, IncludeVirtualMembers: includeVirtualMembers,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out
}

func storedSourcePathHintQuery(
	agent string,
	scopes []db.StoredSourcePathHintScope,
) (string, []any) {
	selects := make([]string, 0, len(scopes)*3)
	var args []any
	appendSelect := func(predicate string, values ...any) {
		selects = append(selects, `SELECT file_path
			FROM sessions
			WHERE agent = ?
			  AND file_path IS NOT NULL
			  AND deleted_at IS NULL
			  AND source_missing_at IS NULL
			  AND `+predicate)
		args = append(args, agent)
		args = append(args, values...)
	}
	for _, scope := range scopes {
		root := db.CleanStoredSourcePathHint(scope.Path)
		if root == "" || root == "." {
			continue
		}
		descendantPrefix, descendantEnd := db.ActiveSessionSourceBounds(root)
		appendSelect(`file_path = ?`, root)
		appendSelect(`file_path >= ? AND file_path < ?`, descendantPrefix, descendantEnd)
		if scope.IncludeVirtualMembers {
			appendSelect(`file_path >= ? AND file_path < ?`, root+"#", root+"$")
		}
	}
	if len(selects) == 0 {
		return `SELECT file_path FROM sessions WHERE 0`, nil
	}
	query := `SELECT file_path FROM (` + strings.Join(selects, " UNION ALL ") + `)
		ORDER BY file_path`
	return query, args
}

func sqliteLikeEscape(value string) string {
	value = strings.ReplaceAll(value, `!`, `!!`)
	value = strings.ReplaceAll(value, `%`, `!%`)
	value = strings.ReplaceAll(value, `_`, `!_`)
	return value
}

// GetDataVersionByPath returns the minimum data_version for non-source-missing
// sessions matching a file_path. Returns 0 when no eligible session exists.
func (store *Source) GetDataVersionByPath(ctx context.Context, path string) int {
	var v int
	err := store.Reader().QueryRow(ctx,
		"SELECT MIN(data_version) FROM sessions"+
			" WHERE file_path = ?"+
			" AND source_missing_at IS NULL", path,
	).Scan(&v)
	if err != nil {
		return 0
	}
	return v
}

// GetDataVersionByAgentPath is GetDataVersionByPath scoped to the agent that
// owns the source path.
const getDataVersionByAgentPathQuery = "SELECT MIN(data_version) FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND source_missing_at IS NULL"

func (store *Source) GetDataVersionByAgentPath(ctx context.Context, path, agent string) int {
	var v int
	err := store.Reader().QueryRow(ctx, getDataVersionByAgentPathQuery, path, agent).
		Scan(&v)
	if err != nil {
		return 0
	}
	return v
}
