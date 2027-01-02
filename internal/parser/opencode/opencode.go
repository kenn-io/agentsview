package opencode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
)

// OpenCodeSessionMeta is lightweight metadata for a session,
// used to detect changes without parsing messages or parts.
type OpenCodeSessionMeta struct {
	SessionID   string
	VirtualPath string
	FileMtime   int64
	// ReplyMtime is the save time of the newest finished reply in nanoseconds.
	ReplyMtime int64
	// CompositeMtime reports that FileMtime is the per-session composite
	// (see openCodeCompositeMtimeExpr) rather than the session row's own
	// time_updated. When true the fingerprint omits the shared container's
	// size, because the composite already discriminates per session.
	CompositeMtime bool
	// ChildDigest is the per-session freshness identity carried into the
	// fingerprint's Hash. It folds the composite watermark together with the
	// child row counts, so a deletion that leaves the watermark untouched
	// still changes it. Empty when the container has no composite support.
	ChildDigest string
	// WatermarkOnly means the child digest is unresolved. FileMtime carries
	// the session timestamp or, for a newly finished reply, its save time.
	WatermarkOnly bool
}

// OpenCodeSQLiteSessionExists reports whether a session row with
// the given ID is present in the OpenCode SQLite database at
// dbPath. Returns false when the file is missing, the schema is
// unexpected, or no row matches. Used by the OpenCode-format
// provider's source lookup so callers can distinguish "this DB has
// the session" from
// "this DB exists but doesn't have it" — the latter must let
// resolution continue to other configured roots.
func OpenCodeSQLiteSessionExists(ctx context.Context, dbPath, sessionID string) bool {
	if dbPath == "" || sessionID == "" {
		return false
	}
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return false
	}
	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return false
	}
	defer db.Close()
	table, err := openCodeSessionTableCached(ctx, db, dbPath, sessionID)
	if err != nil {
		return false
	}
	from, err := openCodeSessionFromCached(ctx, db, dbPath, table)
	if err != nil {
		return false
	}
	var found int
	err = db.QueryRowContext(ctx,
		"SELECT 1 FROM "+from+" WHERE id = ? LIMIT 1",
		sessionID,
	).Scan(&found)
	return err == nil
}

// ListOpenCodeSessionMeta returns lightweight metadata for
// all sessions without parsing messages or parts. Used by
// the sync engine to detect which sessions have changed.
func ListOpenCodeSessionMeta(
	ctx context.Context, dbPath string,
) ([]OpenCodeSessionMeta, error) {
	var metas []OpenCodeSessionMeta
	err := ForEachOpenCodeSessionMeta(
		ctx, dbPath,
		func(meta OpenCodeSessionMeta) error {
			metas = append(metas, meta)
			return nil
		},
	)
	return metas, err
}

// The two container freshness query shapes, counted so tests can pin that
// watcher-driven passes stay bounded by the changed batch: the grouped
// whole-container child scan must not run on a changed-path pass, and
// per-session child lookups must scale with the number of changed sessions,
// not the archive.
var (
	openCodeContainerChildScans atomic.Int64
	openCodeSessionChildLookups atomic.Int64
)

// OpenCodeContainerChildScans returns how many whole-container child-table
// identity scans (grouped message/part aggregation) have run.
func OpenCodeContainerChildScans() int64 {
	return openCodeContainerChildScans.Load()
}

// OpenCodeSessionChildLookups returns how many single-session indexed child
// digest lookups have run.
func OpenCodeSessionChildLookups() int64 {
	return openCodeSessionChildLookups.Load()
}

// ListOpenCodeSessionWatermarkMeta lists session timestamps without reading children.
func ListOpenCodeSessionWatermarkMeta(
	ctx context.Context, dbPath string,
) ([]OpenCodeSessionMeta, error) {
	var metas []OpenCodeSessionMeta
	err := ForEachOpenCodeSessionWatermarkMeta(
		ctx, dbPath,
		func(meta OpenCodeSessionMeta) error {
			metas = append(metas, meta)
			return nil
		},
	)
	return metas, err
}

// ForEachOpenCodeSessionWatermarkMeta streams session timestamps without reading children.
func ForEachOpenCodeSessionWatermarkMeta(ctx context.Context, dbPath string, yield func(OpenCodeSessionMeta) error) error {
	return forEachOpenCodeSessionWatermarkMeta(ctx, dbPath, false, yield)
}

// Bound message reads per watcher event to sessions updated in the last 24 hours.
const openCodeReplyWindowSeconds = 24 * 60 * 60

// A failed or interrupted turn can finish without updating the session.
// Only watchers with stored timestamps can distinguish a new reply from
// one already archived. Other listings need just the session timestamp.
func forEachOpenCodeSessionWatermarkMeta(
	ctx context.Context, dbPath string, checkReplies bool,
	yield func(OpenCodeSessionMeta) error,
) error {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}

	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	composite, err := openCodeCompositeMtimeSupportedCached(ctx, db, dbPath)
	if err != nil {
		return err
	}
	// Ordered by id so the virtual paths ("<db>#<id>") stream in ascending
	// byte order: the changed-path merge walks a paged stored-freshness
	// cursor in step with this stream, and both sides must share one order.
	tables, idle, migration, err := openCodeSessionTablesCached(ctx, db, dbPath)
	if err != nil {
		return err
	}
	hasLegacy, err := openCodeHasLegacyTablesCached(ctx, db, dbPath)
	if err != nil {
		return err
	}
	replyTime := "0"
	if checkReplies && composite && hasLegacy {
		indexed, err := openCodeTableIndexesColumns(ctx, db, "message", "session_id", "time_created")
		if err != nil {
			return err
		}
		if indexed {
			// A queued prompt can be newer than the reply that just finished.
			replyTime = fmt.Sprintf(`CASE WHEN s.time_updated >= (CAST(strftime('%%s','now') AS INTEGER) - %d) * 1000
				THEN COALESCE((SELECT time_updated FROM message
				WHERE session_id = s.id AND CASE WHEN json_valid(data)
					THEN json_extract(data, '$.time.completed') END IS NOT NULL
				ORDER BY time_created DESC, id DESC LIMIT 1), 0)
				ELSE 0 END`, openCodeReplyWindowSeconds)
		}
	}
	var queries []string
	for _, table := range tables {
		from := openCodeSessionFrom(table, idle, migration)
		reply := "0"
		if table == "session" || hasLegacy {
			reply = replyTime
		}
		query := "SELECT s.id, " + openCodeSessionRowWatermarkExpr + ", " + reply + " FROM " + from + " s"

		if table == "session" && len(tables) == 2 {
			query += " WHERE NOT EXISTS (SELECT 1 FROM session_v2 WHERE id = s.id)"
		}
		queries = append(queries, query)
	}
	query := strings.Join(queries, " UNION ALL ") + " ORDER BY 1"

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf(
			"listing opencode session watermarks: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var watermark, reply int64
		if err := rows.Scan(&id, &watermark, &reply); err != nil {
			return fmt.Errorf(
				"scanning opencode session watermark: %w", err,
			)
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(OpenCodeSessionMeta{
			SessionID:      id,
			VirtualPath:    dbPath + "#" + id,
			FileMtime:      watermark * 1_000_000,
			ReplyMtime:     reply * 1_000_000,
			CompositeMtime: composite,
			WatermarkOnly:  composite,
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ForEachOpenCodeSessionMeta streams lightweight session rows directly from
// SQLite. The callback runs while the read-only query is open and receives one
// row at a time; callers must not retain database-owned values.
func ForEachOpenCodeSessionMeta(
	ctx context.Context,
	dbPath string,
	yield func(OpenCodeSessionMeta) error,
) error {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}

	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	composite, err := openCodeCompositeMtimeSupportedCached(ctx, db, dbPath)
	if err != nil {
		return err
	}
	tables, idle, migration, err := openCodeSessionTablesCached(ctx, db, dbPath)
	if err != nil {
		return err
	}
	var queries []string
	for _, table := range tables {
		from := openCodeSessionFrom(table, idle, migration)
		query := "SELECT s.id, s.time_updated, s.time_updated, 0, 0, 0, '', '', 0, 0, '' " +
			"FROM " + from + " s"
		if composite {
			openCodeContainerChildScans.Add(1)
			v2, err := openCodeProjectionFormatCached(ctx, db, dbPath)
			if err != nil {
				return err
			}
			partRows, err := openCodePartRowsCached(ctx, db, dbPath)
			if err != nil {
				return err
			}
			hasLegacy, err := openCodeHasLegacyTablesCached(ctx, db, dbPath)
			if err != nil {
				return err
			}
			columns, joins := openCodeV2AggregateSQL(v2, partRows, false)
			watermark, counts, baseJoins := openCodeCompositeMtimeExpr, openCodeCompositeCountsExpr, openCodeCompositeMtimeJoins
			if table == "session_v2" && !hasLegacy {
				watermark, counts, baseJoins = openCodeSessionRowWatermarkExpr, openCodeV2BaseCountsExpr, openCodeSessionCompositeMtimeJoins
			}
			query = "SELECT s.id, " + watermark + ", " + counts + columns +
				" FROM " + from + " s" + baseJoins + joins
		}

		if table == "session" && len(tables) == 2 {
			query += " WHERE NOT EXISTS (SELECT 1 FROM session_v2 WHERE id = s.id)"
		}
		queries = append(queries, query)
	}
	query := strings.Join(queries, " UNION ALL ") + " ORDER BY 1"

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf(
			"listing opencode sessions: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var agg openCodeChildAggregate
		if err := rows.Scan(
			&id, &agg.watermark, &agg.sessionTime, &agg.projectTime,
			&agg.messages, &agg.parts,
			&agg.messageIdent, &agg.partIdent,
			&agg.projectionTime, &agg.projections, &agg.projectionIdent,
		); err != nil {
			return fmt.Errorf(
				"scanning opencode session meta: %w", err,
			)
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(OpenCodeSessionMeta{
			SessionID:      id,
			VirtualPath:    dbPath + "#" + id,
			FileMtime:      max(agg.watermark, agg.projectionTime) * 1_000_000,
			CompositeMtime: composite,
			ChildDigest:    agg.digest(composite),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// openCodeSessionCompositeMtime returns one session's composite change signal
// in milliseconds, and whether the container schema supports it. Discovery,
// single-session source lookup, and the parse path all resolve mtime through
// this so a session's stored file_mtime always equals the value the freshness
// gate compares it against.
func openCodeSessionCompositeMtime(ctx context.Context,
	db *sql.DB, dbPath, sessionID string,
) (int64, string, bool, error) {
	composite, err := openCodeCompositeMtimeSupportedCached(ctx, db, dbPath)
	if err != nil {
		return 0, "", false, err
	}
	table, err := openCodeSessionTableCached(ctx, db, dbPath, sessionID)
	if err != nil {
		return 0, "", false, err
	}

	from, err := openCodeSessionFromCached(ctx, db, dbPath, table)
	if err != nil {
		return 0, "", false, err
	}

	query := "SELECT s.time_updated, s.time_updated, 0, 0, 0, '', '', 0, 0, '' " +
		"FROM " + from + " s WHERE s.id = ?"
	if composite {
		openCodeSessionChildLookups.Add(1)
		v2, err := openCodeProjectionFormatCached(ctx, db, dbPath)
		if err != nil {
			return 0, "", false, err
		}
		partRows, err := openCodePartRowsCached(ctx, db, dbPath)
		if err != nil {
			return 0, "", false, err
		}
		hasLegacy, err := openCodeHasLegacyTablesCached(ctx, db, dbPath)
		if err != nil {
			return 0, "", false, err
		}
		columns, _ := openCodeV2AggregateSQL(v2, partRows, true)
		watermark, counts := openCodeSessionCompositeMtimeExpr, openCodeSessionCompositeCountsExpr
		if table == "session_v2" && !hasLegacy {
			watermark, counts = openCodeSessionRowWatermarkExpr, openCodeV2BaseCountsExpr
		}
		query = "SELECT " + watermark + ", " + counts + columns +
			" FROM " + from + " s" + openCodeSessionCompositeMtimeJoins +
			" WHERE s.id = ?"
	}
	var agg openCodeChildAggregate
	if err := db.QueryRowContext(ctx, query, sessionID).Scan(
		&agg.watermark, &agg.sessionTime, &agg.projectTime,
		&agg.messages, &agg.parts,
		&agg.messageIdent, &agg.partIdent,
		&agg.projectionTime, &agg.projections, &agg.projectionIdent,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", composite, nil
		}
		return 0, "", composite, fmt.Errorf(
			"loading opencode session mtime %s#%s: %w",
			dbPath, sessionID, err,
		)
	}
	return max(agg.watermark, agg.projectionTime), agg.digest(composite), composite, nil
}

// openCodeSessionWatermark resolves only the composite watermark, skipping the
// eight child COUNT/SUM/MIN/MAX subqueries that make up the digest. Callers
// that stamp or compare an mtime do not need the digest, and one of them
// (OpenCodeSourceMtime) backs the session watcher's 1.5s poll, so computing a
// digest there would burn eight child-range scans per tick per watched session
// for a value the caller discards.
func openCodeSessionWatermark(ctx context.Context,
	db *sql.DB, dbPath, sessionID string,
) (int64, bool, error) {
	composite, err := openCodeCompositeMtimeSupportedCached(ctx, db, dbPath)
	if err != nil {
		return 0, false, err
	}
	table, err := openCodeSessionTableCached(ctx, db, dbPath, sessionID)
	if err != nil {
		return 0, false, err
	}

	from, err := openCodeSessionFromCached(ctx, db, dbPath, table)
	if err != nil {
		return 0, false, err
	}

	query := "SELECT s.time_updated FROM " + from + " s WHERE s.id = ?"
	if composite {
		v2, err := openCodeProjectionFormatCached(ctx, db, dbPath)
		if err != nil {
			return 0, false, err
		}
		partRows, err := openCodePartRowsCached(ctx, db, dbPath)
		if err != nil {
			return 0, false, err
		}
		hasLegacy, err := openCodeHasLegacyTablesCached(ctx, db, dbPath)
		if err != nil {
			return 0, false, err
		}
		watermark := openCodeSessionCompositeMtimeExpr
		if table == "session_v2" && !hasLegacy {
			watermark = openCodeSessionRowWatermarkExpr
		}
		if v2 != openCodeProjectionAbsent {
			watermark = "MAX(" + watermark + ", COALESCE((SELECT MAX(time_updated) FROM session_message WHERE session_id = s.id), 0))"
			if partRows {
				watermark = "MAX(" + watermark + ", COALESCE((SELECT MAX(time_updated) FROM session_part WHERE session_id = s.id), 0))"
			}
		}
		query = "SELECT " + watermark +
			" FROM " + from + " s WHERE s.id = ?"
	}
	var watermark int64
	if err := db.QueryRowContext(ctx, query, sessionID).Scan(&watermark); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, composite, nil
		}
		return 0, composite, fmt.Errorf(
			"loading opencode session mtime %s#%s: %w",
			dbPath, sessionID, err,
		)
	}
	return watermark, composite, nil
}

// openCodeChildAggregate is the cheap per-session identity read alongside the
// watermark. Each component covers a change the others cannot:
//
//   - watermark: an edit or insert that advances a timestamp
//   - session time: a metadata update, such as a title change,
//     that lands below an already-higher child watermark
//   - project worktree: a folder change without a session update
//   - counts: a deletion, which never moves a MAX
//   - child identity: every ordered (id, time_updated) pair, hashed. Reduced
//     aggregates are not collision-resistant — swapping a non-boundary row for
//     one carrying the same timestamp preserves counts, sums and min/max ids
//     alike, so only the complete set separates them.
//
// All of it lives in the child tables' main b-tree pages, so computing it does
// not read the transcript text held in overflow pages.
type openCodeChildAggregate struct {
	watermark       int64
	sessionTime     int64
	projectTime     int64
	messages        int64
	parts           int64
	messageIdent    string
	partIdent       string
	projectionTime  int64
	projections     int64
	projectionIdent string
}

// The field layout is load-bearing beyond equality comparison:
// OpenCodeChildDigestMetadataWatermarkNS recovers the session time
// from a stored digest by position. Any layout change must bump the prefix
// version so stale digests fail that parse (and the equality gate) instead
// of yielding wrong fields.
func (a openCodeChildAggregate) digest(composite bool) string {
	if !composite {
		return ""
	}
	identity := a.messageIdent + "\x00" + a.partIdent
	if a.projections != 0 {
		identity += "\x00v2:" + a.projectionIdent
	}
	sum := sha256.Sum256([]byte(identity))
	return fmt.Sprintf(
		"%s%d:%d:%d:%d:%d:%x",
		openCodeChildDigestPrefix,
		max(a.watermark, a.projectionTime), a.sessionTime, a.projectTime,
		a.messages+a.projections, a.parts,
		sum[:16],
	)
}

const openCodeChildDigestPrefix = "opencode-child:v1:"

// OpenCodeChildDigestStats holds the numeric fields recorded in an
// opencode-child:v1 fingerprint hash.
type OpenCodeChildDigestStats struct {
	WatermarkMs   int64
	SessionTimeMs int64
	TotalMsgs     int
	Parts         int
}

// ParseOpenCodeChildDigest decodes the numeric fields from an
// opencode-child:v1 fingerprint hash. Returns false for any other hash shape.
func ParseOpenCodeChildDigest(hash string) (OpenCodeChildDigestStats, bool) {
	rest, ok := strings.CutPrefix(hash, openCodeChildDigestPrefix)
	if !ok {
		return OpenCodeChildDigestStats{}, false
	}
	fields := strings.Split(rest, ":")
	if len(fields) != 6 {
		return OpenCodeChildDigestStats{}, false
	}
	var vals [5]int64
	for i, field := range fields[:5] {
		v, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return OpenCodeChildDigestStats{}, false
		}
		vals[i] = v
	}
	return OpenCodeChildDigestStats{
		WatermarkMs:   vals[0],
		SessionTimeMs: vals[1],
		TotalMsgs:     int(vals[3]),
		Parts:         int(vals[4]),
	}, true
}

// OpenCodeChildDigestMetadataWatermarkNS reads the session time in nanoseconds.
// Older digests also include the project time; new ones store zero there. The
// watermark filter compares the live session-row watermark like-for-like
// against this value: the stored composite MTimeNS may be dominated by a
// newer child timestamp, and comparing the session-row watermark against
// that composite would hide a metadata update (title or directory)
// whose stamp lands below it. Returns false for any other hash shape —
// legacy fingerprints, storage fingerprints, future digest versions — which
// callers treat as "compare against the composite instead", the
// conservative pre-digest behavior.
func OpenCodeChildDigestMetadataWatermarkNS(hash string) (int64, bool) {
	stats, ok := ParseOpenCodeChildDigest(hash)
	if !ok {
		return 0, false
	}
	return stats.SessionTimeMs * 1_000_000, true
}

// OpenCodeChildDigestHasLegacyParts reports whether a stored opencode-child:v1
// digest recorded legacy v1 part rows (parts > 0). Pre-295 archives left
// SourceVersion empty: native v2 rows always recorded parts == 0, whereas
// non-empty v1 SQLite sessions recorded parts > 0.
func OpenCodeChildDigestHasLegacyParts(hash string) (hasParts, isChildDigest bool) {
	stats, ok := ParseOpenCodeChildDigest(hash)
	if !ok {
		return false, false
	}
	return stats.Parts > 0, true
}

// parseOpenCodeDBSession parses a single session by ID from the
// OpenCode SQLite database. The OpenCode-format provider owns this
// path; Kilo and MiMoCode reuse it and relabel the result.
func parseOpenCodeDBSession(
	dbPath, sessionID, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	return parseOpenCodeDBSessionContext(
		context.Background(), dbPath, sessionID, machine,
	)
}

func parseOpenCodeDBSessionContext(
	ctx context.Context, dbPath, sessionID, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil, fmt.Errorf(
			"opencode db not found: %s", dbPath,
		)
	}

	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	projects, err := loadOpenCodeProjectsCached(ctx, db, dbPath)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"loading opencode projects: %w", err,
		)
	}

	table, err := openCodeSessionTableCached(ctx, db, dbPath, sessionID)
	if err != nil {
		return nil, nil, err
	}
	hasDirectory, err := openCodeSessionHasDirectoryCached(ctx, db, dbPath, table)
	if err != nil {
		return nil, nil, fmt.Errorf("probing opencode session schema: %w", err)
	}
	from, err := openCodeSessionFromCached(ctx, db, dbPath, table)
	if err != nil {
		return nil, nil, err
	}
	s, err := loadOneOpenCodeSession(ctx, db, from, sessionID, hasDirectory)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"loading opencode session %s: %w",
			sessionID, err,
		)
	}

	projectWorktree := projects[s.projectID]
	cwd := resolveOpenCodeWorktree(s.directory, projectWorktree)
	if cwd == "" &&
		(strings.TrimSpace(s.directory) == "" ||
			strings.TrimSpace(s.directory) == string(filepath.Separator) ||
			strings.TrimSpace(s.directory) == "/") &&
		(strings.TrimSpace(projectWorktree) == string(filepath.Separator) ||
			strings.TrimSpace(projectWorktree) == "/") {
		// SQLite's global project uses / as its declared worktree. Preserve
		// that source value; file-backed metadata applies the stricter policy.
		cwd = "/"
	}
	if !openCodeUsableWorktree(projectWorktree) {
		projectWorktree = cwd
	}
	return buildOpenCodeSessionContext(
		ctx, db, s, cwd, projectWorktree, dbPath, machine,
	)
}

// resolveOpenCodeWorktree picks the session working directory used for
// cwd/project. OpenCode's synthetic "global" project stores worktree="/",
// while session.directory still holds the real path the session ran in.
// Prefer a concrete session directory; fall back to the project worktree.
func resolveOpenCodeWorktree(
	sessionDirectory, projectWorktree string,
) string {
	if openCodeUsableWorktree(sessionDirectory) {
		return sessionDirectory
	}
	if openCodeUsableWorktree(projectWorktree) {
		return projectWorktree
	}
	return ""
}

func openCodeUsableWorktree(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	// Root is OpenCode's global-project placeholder, not a real project cwd.
	return path != string(filepath.Separator) && path != "/"
}

type openCodeProjectFile struct {
	Worktree string `json:"worktree"`
}

func openCodeProjectPath(sessionPath string) string {
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(sessionPath))))
	projectID := filepath.Base(filepath.Dir(sessionPath))
	return filepath.Join(root, "storage", "project", projectID+".json")
}

// resolveOpenCodeStorageWorktree applies the file-backed session precedence
// and reads only the project metadata named by the session path.
func resolveOpenCodeStorageWorktree(
	sessionPath, sessionDirectory string,
) (string, error) {
	if openCodeUsableWorktree(sessionDirectory) {
		return resolveOpenCodeWorktree(sessionDirectory, ""), nil
	}
	projectPath := openCodeProjectPath(sessionPath)
	projectWorktree := ""
	raw, err := os.ReadFile(projectPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf(
				"reading opencode project file %s: %w", projectPath, err,
			)
		}
	} else {
		var project openCodeProjectFile
		if err := json.Unmarshal(raw, &project); err != nil {
			return "", fmt.Errorf(
				"decoding opencode project file %s: %w", projectPath, err,
			)
		}
		projectWorktree = project.Worktree
	}
	return resolveOpenCodeWorktree(sessionDirectory, projectWorktree), nil
}

// parseOpenCodeStorageFile parses a file-backed OpenCode storage
// session rooted at storage/session/<project>/<session>.json. The
// OpenCode-format provider owns this path; Kilo and MiMoCode reuse it
// and relabel the result.
func parseOpenCodeStorageFile(
	sessionPath, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	return parseOpenCodeStorageFileContext(
		context.Background(), sessionPath, machine,
	)
}

func parseOpenCodeStorageFileContext(
	ctx context.Context, sessionPath, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	snapshot, err := loadOpenCodeStorageSnapshot(ctx, sessionPath, true)
	if err != nil {
		return nil, nil, err
	}
	sess, parsed, err := buildOpenCodeParsedSessionContext(
		ctx,
		snapshot.session,
		snapshot.worktree,
		snapshot.worktree,
		snapshot.sessionPath,
		snapshot.fileMtime,
		machine,
		snapshot.messages,
		snapshot.parts,
	)
	if err != nil || sess == nil {
		return sess, parsed, err
	}
	sess.File.Size = snapshot.fileSize
	sess.File.Hash = snapshot.fingerprint()
	return sess, parsed, nil
}

// openCodeStorageSessionFingerprint hashes raw storage rows without parsing messages.
func openCodeStorageSessionFingerprint(ctx context.Context, sessionPath string) (string, error) {
	snapshot, err := loadOpenCodeStorageSnapshot(ctx, sessionPath, false)
	if err != nil {
		return "", err
	}
	return openCodeStorageFingerprintFromSnapshot(snapshot)
}

func openCodeStorageFingerprintFromSnapshot(
	snapshot openCodeStorageSnapshot,
) (string, error) {
	if !snapshot.hasMaterializedMessages() {
		// Empty or still-in-progress sessions intentionally map to SkipNoSession;
		// fingerprinting must preserve that normal outcome.
		return "", nil
	}
	hash := snapshot.fingerprint()
	if !parser.HasOpenCodeStorageFingerprint(hash) {
		return "", fmt.Errorf(
			"opencode storage session %s has no content fingerprint",
			snapshot.sessionPath,
		)
	}
	return hash, nil
}

func openOpenCodeDB(dbPath string) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{BusyTimeoutMS: 3000, ReadOnlySharedMemory: true})
	if err != nil {
		return nil, fmt.Errorf(
			"opening opencode db %s: %w", dbPath, err,
		)
	}
	return db, nil
}

// openCodeProject is a row from the opencode project table.
type openCodeProject struct {
	id       string
	worktree string
}

func loadOpenCodeProjects(ctx context.Context,
	db *sql.DB,
) (map[string]string, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT id, worktree FROM project",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	projects := make(map[string]string)
	for rows.Next() {
		var p openCodeProject
		if err := rows.Scan(&p.id, &p.worktree); err != nil {
			return nil, err
		}
		projects[p.id] = p.worktree
	}
	return projects, rows.Err()
}

type openCodeProjectsCacheEntry struct {
	state    parser.SQLiteContainerState
	projects map[string]string
}

// openCodeProjectsCache memoizes the project table per shared SQLite DB,
// keyed by the container's change-detection state. The engine parses each
// session of a container through an independent provider instance, so
// without this cache every parsed session re-queried the full project
// table — the dominant per-session cost when re-verifying a changed
// container. Entries hold only a handful of small maps (one per configured
// container path) and are replaced in place.
var (
	openCodeProjectsCacheMu sync.Mutex
	openCodeProjectsCache   = map[string]openCodeProjectsCacheEntry{}
)

// loadOpenCodeProjectsCached returns the project→worktree map for the
// shared DB at dbPath, reusing the previous load while the container state
// is unchanged. The state is captured before the query, so a write racing
// the load can only make cached data newer than its key — the next capture
// then mismatches and reloads. The returned map is shared and must be
// treated as read-only.
func loadOpenCodeProjectsCached(ctx context.Context,
	db *sql.DB, dbPath string,
) (map[string]string, error) {
	state, ok := parser.StatSQLiteContainerState(dbPath)
	if !ok {
		return loadOpenCodeProjects(ctx, db)
	}
	openCodeProjectsCacheMu.Lock()
	entry, hit := openCodeProjectsCache[dbPath]
	openCodeProjectsCacheMu.Unlock()
	if hit && entry.state == state {
		return entry.projects, nil
	}
	projects, err := loadOpenCodeProjects(ctx, db)
	if err != nil {
		return nil, err
	}
	openCodeProjectsCacheMu.Lock()
	openCodeProjectsCache[dbPath] = openCodeProjectsCacheEntry{
		state:    state,
		projects: projects,
	}
	openCodeProjectsCacheMu.Unlock()
	return projects, nil
}

// openCodeSessionRow is a row from the opencode session table.
type openCodeSessionRow struct {
	id          string
	projectID   string
	parentID    string
	title       string
	directory   string
	timeCreated int64
	timeUpdated int64
}

// openCodeSessionSchemaCacheEntry memoizes schema probes for one
// container. Each probe has its own "resolved" flag so populating one never
// makes the other report a false negative from its zero value.
type openCodeSessionSchemaCacheEntry struct {
	state             parser.SQLiteContainerState
	directoryColumns  map[string]bool
	hasComposite      bool
	compositeOnce     bool
	projectionFormat  openCodeProjectionFormat
	v2Once            bool
	hasPartRows       bool
	partRowsOnce      bool
	hasLegacyTables   bool
	legacyTablesOnce  bool
	sessionTables     []string
	hasTimeIdle       bool
	hasMigrationState bool
}

// openCodeSessionSchemaCache memoizes whether session.directory exists for
// each shared OpenCode SQLite path. Legacy OpenCode-family DBs (older
// OpenCode, Kilo, MiMoCode, ICodeMate) omit the column; probing once per
// container state avoids a PRAGMA on every session parse.
var (
	openCodeSessionSchemaCacheMu sync.Mutex
	openCodeSessionSchemaCache   = map[string]openCodeSessionSchemaCacheEntry{}
)

func openCodeSessionHasDirectoryCached(ctx context.Context,
	db *sql.DB, dbPath, table string,
) (bool, error) {
	state, ok := parser.StatSQLiteContainerState(dbPath)
	if !ok {
		return openCodeTableHasColumn(ctx, db, table, "directory")
	}
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if hasDirectory, resolved := entry.directoryColumns[table]; hit && entry.state == state && resolved {
		return hasDirectory, nil
	}
	hasDirectory, err := openCodeTableHasColumn(ctx, db, table, "directory")
	if err != nil {
		return false, err
	}
	openCodeSessionSchemaCacheMu.Lock()
	prev := openCodeSessionSchemaCache[dbPath]
	if prev.state != state {
		prev = openCodeSessionSchemaCacheEntry{}
	}
	prev.state = state
	prev.directoryColumns = maps.Clone(prev.directoryColumns)
	if prev.directoryColumns == nil {
		prev.directoryColumns = make(map[string]bool)
	}
	prev.directoryColumns[table] = hasDirectory
	openCodeSessionSchemaCache[dbPath] = prev
	openCodeSessionSchemaCacheMu.Unlock()
	return hasDirectory, nil
}

// openCodeCompositeMtimeExpr is the per-session change signal for a
// SQLite-backed OpenCode container. Every session in a root shares one
// physical opencode.db, so the container file's own size and mtime move
// whenever any single session is written and cannot discriminate between
// sessions. These three columns can:
//
//   - session.time_updated  — the session row itself
//   - max(message.time_updated) / max(part.time_updated) — child content,
//     including in-place edits that leave time_created untouched
//
// The child scans read only small columns; OpenCode keeps each part's `data`
// in SQLite overflow pages, so this does not read transcript bytes.
// The streaming form groups the child tables once for the whole container, so
// listing every session costs a single pass over each child table.
const openCodeCompositeMtimeExpr = `MAX(s.time_updated,
		COALESCE(m.mx, 0),
		COALESCE(p.mx, 0))`

const openCodeCompositeMtimeJoins = `
	LEFT JOIN project pr ON pr.id = s.project_id
	LEFT JOIN (
		SELECT session_id, MAX(time_updated) mx, COUNT(*) n,
		       group_concat(id || ':' || time_updated) ident
		FROM (SELECT session_id, id, time_updated FROM message
		      ORDER BY session_id, id)
		GROUP BY session_id
	) m ON m.session_id = s.id
	LEFT JOIN (
		SELECT session_id, MAX(time_updated) mx, COUNT(*) n,
		       group_concat(id || ':' || time_updated) ident
		FROM (SELECT session_id, id, time_updated FROM part
		      ORDER BY session_id, id)
		GROUP BY session_id
	) p ON p.session_id = s.id`

// OpenCode updates project.time_updated on launch. Keep its digest slot
// zero for compatibility and hash the worktree with the message identity
// so a complete pass still detects project moves.
//
// openCodeCompositeCountsExpr yields the child row counts that make the
// signal deletion-sensitive. A MAX over timestamps cannot see a delete: on a
// real container the session row may already hold the higher
// value, so removing a message or part leaves the max untouched and the
// session would look fresh with the deleted content still archived.
const openCodeCompositeCountsExpr = `s.time_updated,
	0,
	COALESCE(m.n, 0), COALESCE(p.n, 0),
	COALESCE(m.ident, '') || '|' || COALESCE(pr.worktree, ''), COALESCE(p.ident, '')`

const openCodeSessionCompositeCountsExpr = `
	s.time_updated,
	0,
	(SELECT COUNT(*) FROM message WHERE session_id = s.id),
	(SELECT COUNT(*) FROM part WHERE session_id = s.id),
	(SELECT COALESCE(group_concat(id || ':' || time_updated), '')
	 FROM (SELECT id, time_updated FROM message
	       WHERE session_id = s.id ORDER BY id)) || '|' || COALESCE(pr.worktree, ''),
	(SELECT COALESCE(group_concat(id || ':' || time_updated), '')
	 FROM (SELECT id, time_updated FROM part
	       WHERE session_id = s.id ORDER BY id))`

// The single-session form must NOT reuse the grouped subqueries above: a
// GROUP BY subquery is materialized over the whole container before the outer
// WHERE narrows to one session, so every per-session lookup would scan every
// message and part in the container. Correlated aggregates filtered by
// session_id ride the message/part session_id indexes instead, which is the
// difference between an index seek and an archive-wide scan on every call.
const openCodeSessionCompositeMtimeExpr = `MAX(s.time_updated,
		COALESCE((
			SELECT MAX(time_updated) FROM message WHERE session_id = s.id
		), 0),
		COALESCE((
			SELECT MAX(time_updated) FROM part WHERE session_id = s.id
		), 0))`

const openCodeSessionCompositeMtimeJoins = `
	LEFT JOIN project pr ON pr.id = s.project_id`

const openCodeSessionRowWatermarkExpr = `s.time_updated`

// openCodeCompositeMtimeSupportedCached reports whether this container's schema
// carries every column openCodeCompositeMtimeExpr needs. Older OpenCode-family
// containers (Kilo, MiMoCode, ICodeMate, legacy OpenCode) omit the child
// time_updated columns; those keep the previous session-only mtime and the
// container-stat fallback in Fingerprint.
func openCodeCompositeMtimeSupportedCached(ctx context.Context,
	db *sql.DB, dbPath string,
) (bool, error) {
	state, ok := parser.StatSQLiteContainerState(dbPath)
	if !ok {
		return openCodeSupportsCompositeMtime(ctx, db)
	}
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if hit && entry.state == state && entry.compositeOnce {
		return entry.hasComposite, nil
	}
	supported, err := openCodeSupportsCompositeMtime(ctx, db)
	if err != nil {
		return false, err
	}
	openCodeSessionSchemaCacheMu.Lock()
	prev := openCodeSessionSchemaCache[dbPath]
	if prev.state != state {
		prev = openCodeSessionSchemaCacheEntry{state: state}
	}
	prev.state = state
	prev.hasComposite = supported
	prev.compositeOnce = true
	openCodeSessionSchemaCache[dbPath] = prev
	openCodeSessionSchemaCacheMu.Unlock()
	return supported, nil
}

func openCodeSupportsCompositeMtime(ctx context.Context, db *sql.DB) (bool, error) {
	hasWorktree, err := openCodeTableHasColumn(ctx, db, "project", "worktree")
	if err != nil || !hasWorktree {
		return false, err
	}
	hasV2, err := openCodeTableHasColumn(ctx, db, "session_v2", "id")
	if err != nil {
		return false, err
	}
	if hasV2 {
		has, err := openCodeTableHasColumn(ctx, db, "session_message", "time_updated")
		if err != nil || !has {
			return false, err
		}
		indexed, err := openCodeTableIndexesColumns(ctx, db, "session_message", "session_id")
		if err != nil || !indexed {
			return false, err
		}
		legacy, err := openCodeTableHasColumn(ctx, db, "session", "id")
		if err != nil {
			return false, err
		}
		if !legacy {
			hasMsg, err := openCodeTableHasColumn(ctx, db, "message", "id")
			if err != nil {
				return false, err
			}
			hasPart := false
			if hasMsg {
				hasPart, err = openCodeTableHasColumn(ctx, db, "part", "message_id")
				if err != nil {
					return false, err
				}
			}
			if !hasMsg || !hasPart {
				return true, nil
			}
		}
	}

	// The per-session lookups are correlated aggregates keyed on session_id.
	// SQLite does not index a foreign key automatically, so without a
	// session_id index each one degrades to a full child-table scan — and one
	// of these backs the session watcher's 1.5s poll. Fall back to the
	// session-only mtime rather than put an archive scan on that path.
	for _, table := range []string{"message", "part"} {
		has, err := openCodeTableHasColumn(ctx, db, table, "time_updated")
		if err != nil || !has {
			return false, err
		}
		indexed, err := openCodeTableIndexesColumns(ctx, db, table, "session_id")
		if err != nil || !indexed {
			return false, err
		}
	}
	return true, nil
}

// openCodeTableIndexesColumns checks for an index starting with columns in order.
func openCodeTableIndexesColumns(ctx context.Context,
	db *sql.DB, table string, columns ...string,
) (bool, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT 1 FROM pragma_index_list(?) il
		 JOIN pragma_index_info(il.name) ii
		 WHERE il.partial = 0 AND ii.seqno < ?
		 GROUP BY il.name HAVING group_concat(ii.name ORDER BY ii.seqno) = ?`,
		table, len(columns), strings.Join(columns, ","),
	)
	if err != nil {
		return false, fmt.Errorf(
			"listing opencode %s indexes: %w", table, err,
		)
	}
	defer rows.Close()
	if rows.Next() {
		return true, rows.Err()
	}
	return false, rows.Err()
}

// openCodeTableHasColumn reports whether table carries column. An unknown
// table yields no PRAGMA rows and reports false rather than erroring, so a
// container missing an optional table degrades to the legacy signal.
func openCodeTableHasColumn(ctx context.Context,
	db *sql.DB, table, column string,
) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT 1 FROM pragma_table_info(?) WHERE name = ?`,
		table, column)
	if err != nil {
		return false, fmt.Errorf(
			"listing opencode %s table info: %w", table, err,
		)
	}
	defer rows.Close()
	if rows.Next() {
		return true, rows.Err()
	}
	return false, rows.Err()
}

func loadOneOpenCodeSession(ctx context.Context,
	db *sql.DB, table, sessionID string, hasDirectory bool,
) (openCodeSessionRow, error) {
	var (
		row *sql.Row
		s   openCodeSessionRow
		err error
	)
	if hasDirectory {
		row = db.QueryRowContext(ctx, `
			SELECT s.id, s.project_id,
			       COALESCE(s.parent_id, ''),
			       COALESCE(s.title, ''),
			       COALESCE(s.directory, ''),
			       s.time_created, s.time_updated
			FROM `+table+` s
			WHERE s.id = ?
		`, sessionID)
		err = row.Scan(
			&s.id, &s.projectID, &s.parentID,
			&s.title, &s.directory,
			&s.timeCreated, &s.timeUpdated,
		)
		return s, err
	}

	// Legacy OpenCode-family schemas omit session.directory; cwd falls
	// back to project.worktree via resolveOpenCodeWorktree.
	row = db.QueryRowContext(ctx, `
		SELECT s.id, s.project_id,
		       COALESCE(s.parent_id, ''),
		       COALESCE(s.title, ''),
		       s.time_created, s.time_updated
		FROM `+table+` s
		WHERE s.id = ?
	`, sessionID)
	err = row.Scan(
		&s.id, &s.projectID, &s.parentID,
		&s.title, &s.timeCreated, &s.timeUpdated,
	)
	return s, err
}

// openCodeMessageRow is a row from the opencode message table.
// The role is extracted from the JSON data column.
type openCodeMessageRow struct {
	id          string
	data        string
	timeCreated int64
	fileMtime   int64
}

// openCodeMessageData holds the scalar fields we extract from
// the message data JSON blob. Token usage lives under `tokens`
// and is read separately via gjson so the parser can
// distinguish explicit zero fields from absent ones.
type openCodeMessageData struct {
	Role       string `json:"role"`
	ModelID    string `json:"modelID"`
	ProviderID string `json:"providerID"`
	Model      struct {
		ModelID    string `json:"modelID"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
}

// openCodePartRow is a row from the opencode part table.
// The part type is extracted from the JSON data column.
type openCodePartRow struct {
	id          string
	messageID   string
	data        string
	timeCreated int64
	fileMtime   int64
}

type openCodeStorageFingerprint struct {
	Session  *openCodeStorageFingerprintSession  `json:"session,omitempty"`
	Messages []openCodeStorageFingerprintMessage `json:"messages"`
}

type openCodeStorageFingerprintSession struct {
	ID          string `json:"id,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	ParentID    string `json:"parent_id,omitempty"`
	Title       string `json:"title,omitempty"`
	Directory   string `json:"directory,omitempty"`
	Worktree    string `json:"worktree,omitempty"`
	TimeCreated int64  `json:"time_created,omitempty"`
	TimeUpdated int64  `json:"time_updated,omitempty"`
}

type openCodeStorageFingerprintMessage struct {
	ID    string                           `json:"id"`
	Time  int64                            `json:"time"`
	Hash  string                           `json:"hash,omitempty"`
	Parts []openCodeStorageFingerprintPart `json:"parts,omitempty"`
}

type openCodeStorageFingerprintPart struct {
	ID   string `json:"id"`
	Time int64  `json:"time"`
	Hash string `json:"hash,omitempty"`
}

func loadOpenCodeMessages(ctx context.Context,
	db *sql.DB, sessionID string, projections bool,
) ([]openCodeMessageRow, error) {
	query := "SELECT id, data, time_created FROM message WHERE session_id = ?"
	if projections {
		query += " AND NOT EXISTS (SELECT 1 FROM session_message WHERE session_message.id = message.id AND session_message.session_id = message.session_id)"
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY time_created, id", sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []openCodeMessageRow
	for rows.Next() {
		var m openCodeMessageRow
		if err := rows.Scan(
			&m.id, &m.data, &m.timeCreated,
		); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// The decoder and fingerprint builder each sort parts per message.
// Sorting the whole session here can spill its text to a temporary file.
const openCodePartsQuery = `
	SELECT p.id, p.message_id,
	       COALESCE(p.data, '{}'),
	       p.time_created
	FROM part p
	WHERE p.session_id = ?
`

func loadOpenCodeParts(ctx context.Context,
	db *sql.DB, sessionID string,
) (map[string][]openCodePartRow, error) {
	rows, err := db.QueryContext(ctx, openCodePartsQuery, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	parts := make(map[string][]openCodePartRow)
	for rows.Next() {
		var p openCodePartRow
		if err := rows.Scan(
			&p.id, &p.messageID,
			&p.data, &p.timeCreated,
		); err != nil {
			return nil, err
		}
		parts[p.messageID] = append(
			parts[p.messageID], p,
		)
	}
	return parts, rows.Err()
}

func buildOpenCodeSessionContext(
	ctx context.Context,
	db *sql.DB,
	s openCodeSessionRow,
	cwd, projectWorktree, dbPath, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	// Capture the watermark BEFORE reading children. Messages and parts are
	// read through separate autocommit queries, so a concurrent write landing
	// between them would otherwise be stamped with a watermark newer than the
	// content actually read, and every later sync would skip the session as
	// fresh — permanently archiving a torn transcript. Reading the watermark
	// first inverts the race: the stamp is never newer than the content, so a
	// concurrent change leaves the stored value behind the source and the next
	// pass re-syncs it.
	//
	// Stamp the same composite the fingerprint reports, so the stored
	// file_mtime is directly comparable to it. Falling back to the session
	// row's own time_updated keeps legacy containers on their prior value.
	fileMtime := s.timeUpdated
	if composite, _, err := openCodeSessionWatermark(ctx,
		db, dbPath, s.id,
	); err != nil {
		return nil, nil, err
	} else if composite != 0 {
		fileMtime = composite
	}

	v2, err := openCodeProjectionFormatCached(ctx, db, dbPath)
	if err != nil {
		return nil, nil, err
	}
	tables, _, _, err := openCodeSessionTablesCached(ctx, db, dbPath)
	if err != nil {
		return nil, nil, err
	}
	hasSessionV2Table := slices.Contains(tables, "session_v2")
	table, err := openCodeSessionTableCached(ctx, db, dbPath, s.id)
	if err != nil {
		return nil, nil, err
	}
	var projected []parser.ParsedMessage
	var projectedIDs map[string]struct{}
	var v2SystemIDs map[string]struct{}
	var migrationNoticeIDs map[string]struct{}
	var projectionHash string
	if v2 != openCodeProjectionAbsent {
		partRows, err := openCodePartRowsCached(ctx, db, dbPath)
		if err != nil {
			return nil, nil, err
		}
		projected, projectedIDs, v2SystemIDs, projectionHash, err = loadOpenCodeV2Messages(ctx, db, s.id, cwd, v2, partRows)
		if err != nil {
			return nil, nil, err
		}
		migrationNoticeIDs = v2SystemIDs
	}
	var msgs []openCodeMessageRow
	var parts map[string][]openCodePartRow
	parsed := projected
	malformed := 0
	usedLegacyForV2 := false
	hasLegacyTables := table == "session"
	rawLegacyCount := 0
	var maxLegacyAt time.Time
	var legacySessionUpdatedAt time.Time
	var legacyMessageIDs map[string]struct{}
	var legacyPartTimesMs []int64
	var legacyAsstSummaries []parser.OpenCodeLegacyAsstSummary
	var legacyZeroPartUsers []parser.OpenCodeLegacyZeroPartUser
	collectLegacyPartTimes := func(rawMsgs []openCodeMessageRow, rawParts map[string][]openCodePartRow) ([]int64, []parser.OpenCodeLegacyAsstSummary) {
		if len(rawMsgs) == 0 && len(rawParts) == 0 {
			return nil, nil
		}
		msgCreated := make(map[string]int64, len(rawMsgs))
		var summaries []parser.OpenCodeLegacyAsstSummary
		for _, m := range rawMsgs {
			msgCreated[m.id] = m.timeCreated
			var md openCodeMessageData
			if err := json.Unmarshal([]byte(m.data), &md, jsontext.AllowInvalidUTF8(true)); err == nil && md.Role == "assistant" {
				summary := parser.OpenCodeLegacyAsstSummary{
					MessageID:     m.id,
					TimeCreatedMs: m.timeCreated,
				}
				for _, p := range rawParts[m.id] {
					switch extractOpenCodePartType(p.data) {
					case "step-start":
						summary.HasStepStart = true
					case "step-finish":
						if _, ok := parser.RecordedCostDollars(gjson.Get(p.data, "cost")); ok {
							summary.HasCost = true
						}
					default:
						summary.HasContent = true
						summary.ContentPartCount++
					}
				}
				summaries = append(summaries, summary)
			}
		}
		var times []int64
		for msgID, list := range rawParts {
			mc := msgCreated[msgID]
			for _, p := range list {
				times = append(times, max(p.timeCreated, mc))
			}
		}
		return times, summaries
	}
	collectOmittedLegacyUsers := func(
		rawMsgs []openCodeMessageRow,
		rawParts map[string][]openCodePartRow,
		decoded []parser.ParsedMessage,
		subtasks map[string]struct{},
	) []parser.OpenCodeLegacyZeroPartUser {
		if len(rawMsgs) == 0 {
			return nil
		}
		decodedIDs := make(map[string]struct{}, len(decoded))
		for _, dm := range decoded {
			if base := openCodeV2MessageBaseID(dm.SourceUUID); base != "" {
				decodedIDs[base] = struct{}{}
			}
		}
		var omitted []parser.OpenCodeLegacyZeroPartUser
		for _, m := range rawMsgs {
			if m.id == "" {
				continue
			}
			if _, ok := decodedIDs[m.id]; ok {
				continue
			}
			if _, ok := subtasks[m.id]; ok {
				continue
			}
			var md openCodeMessageData
			if err := json.Unmarshal([]byte(m.data), &md, jsontext.AllowInvalidUTF8(true)); err == nil && md.Role == "user" {
				omitted = append(omitted, parser.OpenCodeLegacyZeroPartUser{
					MessageID:     m.id,
					TimeCreatedMs: m.timeCreated,
					PartCount:     len(rawParts[m.id]),
				})
			}
		}
		return omitted
	}
	var decodedProjectedIDs map[string]struct{}
	if table == "session_v2" && len(projected) > 0 {
		decodedProjectedIDs = make(map[string]struct{}, len(projected))
		for _, pm := range projected {
			if base := openCodeV2MessageBaseID(pm.SourceUUID); base != "" {
				decodedProjectedIDs[base] = struct{}{}
			}
		}
	}
	unrecoveredMalformed := 0
	var revertAt time.Time
	var revertedMsgs, revertedUsers int
	var revertedSubtaskMsgs, revertedSubtaskUsers int
	var revertedIDs map[string]struct{}
	var subtaskPromptIDs map[string]struct{}
	switch table {
	case "session":
		if s.timeUpdated > 0 {
			legacySessionUpdatedAt = parser.MillisToTime(s.timeUpdated)
		}
		msgs, err = loadOpenCodeMessages(ctx, db, s.id, v2 != openCodeProjectionAbsent)
		if err != nil {
			return nil, nil, fmt.Errorf("loading messages for %s: %w", s.id, err)
		}
		rawLegacyCount = len(msgs)
		if len(msgs) > 0 {
			legacyMessageIDs = make(map[string]struct{}, len(msgs))
			var maxLegacyCreated int64
			for _, m := range msgs {
				if m.id != "" {
					legacyMessageIDs[m.id] = struct{}{}
				}
				if m.timeCreated > maxLegacyCreated {
					maxLegacyCreated = m.timeCreated
				}
			}
			if maxLegacyCreated > 0 {
				maxLegacyAt = parser.MillisToTime(maxLegacyCreated)
			}
		}
		parts, err = loadOpenCodeParts(ctx, db, s.id)
		if err != nil {
			return nil, nil, fmt.Errorf("loading parts for %s: %w", s.id, err)
		}
		legacyPartTimesMs, legacyAsstSummaries = collectLegacyPartTimes(msgs, parts)
		var legacy []parser.ParsedMessage
		legacy, _, malformed, subtaskPromptIDs = decodeOpenCodeMessageRowsWithSubtasks(ctx, cwd, msgs, parts)
		legacyZeroPartUsers = collectOmittedLegacyUsers(msgs, parts, legacy, subtaskPromptIDs)
		for _, lm := range legacy {
			if !lm.Timestamp.IsZero() && lm.Timestamp.After(maxLegacyAt) {
				maxLegacyAt = lm.Timestamp
			}
		}
		// Cross-path reuse in 1.18.25 appends projections without converting old
		// messages. Keep v2 seq order and insert unmatched v1 rows by creation time.
		parsed = make([]parser.ParsedMessage, 0, len(legacy)+len(projected))
		for _, message := range projected {
			for len(legacy) > 0 && !legacy[0].Timestamp.After(message.Timestamp) {
				parsed = append(parsed, legacy[0])
				legacy = legacy[1:]
			}
			parsed = append(parsed, message)
		}
		parsed = append(parsed, legacy...)
	case "session_v2":
		// OpenCode 2's v1-to-v2 migration retains the v1 message and part
		// tables as backups while dropping subtask turns, failed compactions,
		// unreadable rows, and compaction tokens/cost from session_message.
		// Read retained v1 rows first, then append genuinely new v2 messages.
		hasLegacy, err := openCodeHasLegacyTablesCached(ctx, db, dbPath)
		if err != nil {
			return nil, nil, err
		}
		hasLegacyTables = hasLegacy
		if hasLegacy {
			if slices.Contains(tables, "session") {
				hasLegacyDir, _ := openCodeTableHasColumn(ctx, db, "session", "directory")
				if legacyRow, rowErr := loadOneOpenCodeSession(ctx, db, "session", s.id, hasLegacyDir); rowErr == nil {
					if legacyRow.timeUpdated > 0 {
						legacySessionUpdatedAt = parser.MillisToTime(legacyRow.timeUpdated)
					}
				}
			}
			msgs, err = loadOpenCodeMessages(ctx, db, s.id, false)
			if err != nil {
				return nil, nil, fmt.Errorf("loading legacy messages for %s: %w", s.id, err)
			}
			rawLegacyCount = len(msgs)
			if len(msgs) > 0 {
				var maxLegacyCreated int64
				for _, m := range msgs {
					if m.timeCreated > maxLegacyCreated {
						maxLegacyCreated = m.timeCreated
					}
				}
				if maxLegacyCreated > 0 {
					maxLegacyAt = parser.MillisToTime(maxLegacyCreated)
				}
				parts, err = loadOpenCodeParts(ctx, db, s.id)
				if err != nil {
					return nil, nil, fmt.Errorf("loading legacy parts for %s: %w", s.id, err)
				}
				legacyPartTimesMs, legacyAsstSummaries = collectLegacyPartTimes(msgs, parts)
				rawMalformed, rawUnrecovered := countOpenCodeMalformedLegacyRows(msgs, parts, decodedProjectedIDs)
				unrecoveredMalformed = rawUnrecovered
				var trimmed []openCodeMessageRow
				msgs, trimmed = trimOpenCodeV1RevertedRows(msgs, parts, projectedIDs)
				if len(trimmed) > 0 {
					revertAt = parser.MillisToTime(trimmed[0].timeCreated)
					revertedIDs = make(map[string]struct{}, len(trimmed))
					for _, tm := range trimmed {
						revertedIDs[tm.id] = struct{}{}
					}
					trimmedDecoded, _, _, trimmedSubtasks := decodeOpenCodeMessageRowsWithSubtasks(ctx, cwd, trimmed, parts)
					revertedMsgs = len(trimmedDecoded)
					for _, tm := range trimmedDecoded {
						_, isSubtask := trimmedSubtasks[tm.SourceUUID]
						if isSubtask {
							revertedSubtaskMsgs++
						}
						if tm.Role == parser.RoleUser && !tm.IsSystem && tm.SourceSubtype != parser.SourceSubtypeToolResult {
							revertedUsers++
							if isSubtask {
								revertedSubtaskUsers++
							}
						}
					}
				}
				if len(msgs) > 0 {
					legacyMessageIDs = make(map[string]struct{}, len(msgs))
					for _, lm := range msgs {
						if lm.id != "" {
							legacyMessageIDs[lm.id] = struct{}{}
						}
					}
					var legacy []parser.ParsedMessage
					legacy, _, malformed, subtaskPromptIDs = decodeOpenCodeMessageRowsWithSubtasks(ctx, cwd, msgs, parts)
					legacyZeroPartUsers = collectOmittedLegacyUsers(msgs, parts, legacy, subtaskPromptIDs)
					for _, lm := range legacy {
						if !lm.Timestamp.IsZero() && lm.Timestamp.After(maxLegacyAt) {
							maxLegacyAt = lm.Timestamp
						}
					}
					parsed, migrationNoticeIDs = mergeOpenCodeV2WithLegacy(legacy, projected, msgs, v2SystemIDs)
					usedLegacyForV2 = true
				}
				malformed = max(malformed, rawMalformed)
			}
		}
	}
	for i := range parsed {
		parsed[i].Ordinal = i
	}
	sess, parsed, err := finishOpenCodeSessionContext(ctx, s, cwd, projectWorktree, dbPath+"#"+s.id, fileMtime*1_000_000, machine, parsed)
	if err != nil || sess == nil {
		return sess, parsed, err
	}
	sess.MalformedLines = malformed
	sess.OpenCodeRevertAt = revertAt
	sess.OpenCodeRevertedMessages = revertedMsgs
	sess.OpenCodeRevertedUsers = revertedUsers
	sess.OpenCodeRevertedIDs = revertedIDs
	sess.OpenCodeHasV2Projection = v2 != openCodeProjectionAbsent
	sess.OpenCodeHasSessionV2Table = hasSessionV2Table
	sess.OpenCodeHasLegacyTables = hasLegacyTables
	sess.OpenCodeHasLegacyRows = rawLegacyCount > 0
	sess.OpenCodeMaxLegacyAt = maxLegacyAt
	sess.OpenCodeLegacySessionUpdatedAt = legacySessionUpdatedAt
	sess.OpenCodeLegacyMessageIDs = legacyMessageIDs
	sess.OpenCodeLegacyPartTimesMs = legacyPartTimesMs
	sess.OpenCodeLegacyAsstSummaries = legacyAsstSummaries
	sess.OpenCodeLegacyZeroPartUsers = legacyZeroPartUsers
	sess.OpenCodeMigrationNoticeIDs = migrationNoticeIDs
	sess.OpenCodeSubtaskPromptIDs = subtaskPromptIDs
	sess.OpenCodeRevertedSubtaskMsgs = revertedSubtaskMsgs
	sess.OpenCodeRevertedSubtaskUsers = revertedSubtaskUsers
	if table == "session" && len(projectedIDs) > 0 {
		sess.OpenCodeProjectedIDs = projectedIDs
	}
	metadata := buildOpenCodeSessionFingerprint(s, cwd, projectWorktree, msgs, parts)
	sess.File.Hash = metadata
	switch table {
	case "session_v2":
		if rawLegacyCount > 0 && unrecoveredMalformed == 0 {
			// Keep SourceVersionV2V1 even when a full revert trimmed all v1 rows
			// or a malformed legacy part was recovered from an intact v2
			// projection, so ingest recognizes the legacy tables are still
			// present on disk and does not resurrect pre-migration undone turns.
			// If any retained legacy row was unreadable without an intact v2
			// projection, report SourceVersionV2 so archive protection retains
			// prior messages/usage.
			sess.SourceVersion = SourceVersionV2V1
		} else {
			sess.SourceVersion = SourceVersionV2
		}
	default:
		if len(projected) > 0 {
			sess.SourceVersion = SourceVersionV1Mixed
		} else {
			sess.SourceVersion = SourceVersionV1
		}
	}
	if v2 != openCodeProjectionAbsent {
		prefix := "opencode-v2:"
		if usedLegacyForV2 {
			prefix = "opencode-v2+v1:"
		}
		sess.File.Hash = fmt.Sprintf("%s%x", prefix, sha256.Sum256([]byte(metadata+projectionHash)))
	}
	return sess, parsed, nil
}

func buildOpenCodeParsedSessionContext(
	ctx context.Context,
	s openCodeSessionRow,
	cwd, projectWorktree, filePath string,
	fileMtime int64,
	machine string,
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	parsed, hasUserOrAst, malformed := decodeOpenCodeMessageRowsContext(ctx, cwd, msgs, parts)
	if !hasUserOrAst || len(parsed) == 0 {
		return nil, nil, nil
	}

	sess, parsed, err := finishOpenCodeSessionContext(ctx, s, cwd, projectWorktree, filePath, fileMtime, machine, parsed)
	if sess != nil {
		sess.MalformedLines = malformed
	}
	return sess, parsed, err
}

// The user compaction part requests a summary. Only a finished reply
// with summary text replaces the context, even if reasoning arrived first.
func applyOpenCodeSummary(parsed []parser.ParsedMessage, pm *parser.ParsedMessage, data string, parts []openCodePartRow) []parser.ParsedMessage {
	if gjson.Get(data, "finish").Str == "" || gjson.Get(data, "error").Exists() {
		return parsed
	}
	summary := openCodeSummaryText(parts)
	if strings.TrimSpace(summary) == "" {
		return parsed
	}
	pm.Content = summary
	pm.ContentLength = len(summary)
	pm.IsSystem = true
	pm.IsCompactBoundary = true
	pm.SourceType = "system"
	pm.SourceSubtype = "compact_boundary"
	return splitOpenCodeReasoning(parsed, pm)
}

func openCodeSummaryText(parts []openCodePartRow) string {
	var texts []string
	for _, part := range parts {
		if extractOpenCodePartType(part.data) != "text" {
			continue
		}
		if text := extractOpenCodeText(part.data); text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

// Keep the original request identity and usage on the summary.
func splitOpenCodeReasoning(parsed []parser.ParsedMessage, boundary *parser.ParsedMessage) []parser.ParsedMessage {
	if !boundary.HasThinking {
		return parsed
	}
	content := "[Thinking]\n" + boundary.ThinkingText + "\n[/Thinking]"
	thought := parser.ParsedMessage{
		Ordinal: boundary.Ordinal, Role: parser.RoleAssistant, Timestamp: boundary.Timestamp,
		Content: content, ContentLength: len(content), HasThinking: true, ThinkingText: boundary.ThinkingText,
		Model: boundary.Model,
	}
	if boundary.SourceUUID != "" {
		thought.SourceUUID = boundary.SourceUUID + ":reasoning"
	}
	boundary.Ordinal++
	boundary.ThinkingText = ""
	boundary.HasThinking = false
	return append(parsed, thought)
}

// decodeOpenCodeMessageRowsContext turns legacy message rows into parsed
// messages. It reports whether any row had a user or assistant role, and how
// many message and part rows were skipped because their data did not decode.
func decodeOpenCodeMessageRowsContext(
	ctx context.Context,
	cwd string,
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
) (parsed []parser.ParsedMessage, hasUserOrAst bool, malformed int) {
	parsed, hasUserOrAst, malformed, _ = decodeOpenCodeMessageRowsWithSubtasks(ctx, cwd, msgs, parts)
	return parsed, hasUserOrAst, malformed
}

func decodeOpenCodeMessageRowsWithSubtasks(
	ctx context.Context,
	cwd string,
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
) (parsed []parser.ParsedMessage, hasUserOrAst bool, malformed int, subtaskPromptIDs map[string]struct{}) {
	ordinal := 0
	for _, m := range msgs {
		var md openCodeMessageData
		if !gjson.Valid(m.data) || !gjson.Parse(m.data).IsObject() || json.Unmarshal([]byte(m.data), &md) != nil {
			malformed++
			continue
		}
		role := normalizeOpenCodeRole(md.Role)
		if role == "" {
			continue
		}
		hasUserOrAst = true

		msgParts := parts[m.id]
		sort.Slice(msgParts, func(a, b int) bool {
			if msgParts[a].timeCreated ==
				msgParts[b].timeCreated {
				return msgParts[a].id < msgParts[b].id
			}
			return msgParts[a].timeCreated <
				msgParts[b].timeCreated
		})
		// buildOpenCodeMessage drops a part whose data is not a JSON object with a type.
		for _, p := range msgParts {
			if !openCodePartDataValid(p.data) {
				malformed++
			}
		}

		built := buildOpenCodeMessageWithMeta(
			ctx, ordinal, m.id, role, m.timeCreated, msgParts, cwd,
		)
		pm, attached, subtaskOnly := built.msg, built.attached, built.subtaskOnly
		applyOpenCodeTokenUsage(&pm, md, m.data, msgParts, false)
		applyOpenCodeRecordedCost(&pm, msgParts)
		if role == parser.RoleAssistant && gjson.Get(m.data, "summary").Type == gjson.True {
			parsed = applyOpenCodeSummary(parsed, &pm, m.data, msgParts)
		}
		if strings.TrimSpace(pm.Content) == "" &&
			!pm.HasToolUse {
			var ok bool
			if pm, ok = parser.UsageOnlyMessage(pm); !ok {
				continue
			}
		}

		parsed = append(parsed, pm)
		if subtaskOnly && pm.SourceUUID != "" {
			if subtaskPromptIDs == nil {
				subtaskPromptIDs = make(map[string]struct{})
			}
			subtaskPromptIDs[pm.SourceUUID] = struct{}{}
		}
		if attached != "" {
			parsed = append(parsed, parser.AttachedText(pm, attached))
		}
		ordinal = len(parsed)
	}
	return parsed, hasUserOrAst, malformed, subtaskPromptIDs
}

func normalizeOpenCodeSessionTitle(title string) string {
	name := strings.TrimSpace(title)
	if isOpenCodeDefaultTitle(name) {
		return ""
	}
	return name
}

func finishOpenCodeSessionContext(
	ctx context.Context,
	s openCodeSessionRow, cwd, projectWorktree, filePath string,
	fileMtime int64, machine string, parsed []parser.ParsedMessage,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	if len(parsed) == 0 {
		return nil, nil, nil
	}
	// session.title holds both /rename names and generated titles; the
	// placeholder OpenCode assigns before generating one is not a title.
	sessionName := normalizeOpenCodeSessionTitle(s.title)
	firstMsg := ""
	for _, m := range parsed {
		if m.Role == parser.RoleUser && !m.IsSystem {
			firstMsg = parser.Truncate(strings.ReplaceAll(m.Content, "\n", " "), 300)
			break
		}
	}
	if firstMsg == "" {
		firstMsg = parser.Truncate(sessionName, 300)
	}

	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, projectWorktree, "")
	if project == "" {
		project = "unknown"
	}

	startedAt := parser.MillisToTime(s.timeCreated)
	endedAt := parser.MillisToTime(s.timeUpdated)

	userCount := 0
	for _, m := range parsed {
		if m.Role == parser.RoleUser && !m.IsSystem && m.Content != "" {
			userCount++
		}
	}

	sess := &parser.ParsedSession{
		ID:               "opencode:" + s.id,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentOpenCode,
		Cwd:              cwd,
		FirstMessage:     firstMsg,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(parsed),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  filePath,
			Mtime: fileMtime,
		},
	}

	// OpenCode sets parentID for delegated work. Forks copy messages
	// into a new session without setting parentID.
	if s.parentID != "" {
		sess.ParentSessionID = "opencode:" + s.parentID
		sess.RelationshipType = parser.RelSubagent
	}

	parser.AccumulateMessageTokenUsage(sess, parsed)

	return sess, parsed, nil
}

// applyOpenCodeTokenUsage copies the assistant message's model
// id and per-message token counts into pm so the usage
// dashboard can attribute cost. OpenCode's token field names
// use a nested `cache.{read,write}` shape; this maps them onto
// the agentsview-native `cache_{read,creation}_input_tokens`
// keys that internal/db/usagedb/usage.go expects.
//
// Coverage semantics match the claude parser contract: a field
// that is present at zero is preserved as "known zero" and
// sets its coverage flag, while a tokens object with no
// recognized fields (empty `{}` or a foreign schema) leaves
// TokenUsage empty so the usage query filter skips the row.
//
// Stored output_tokens includes reasoning and reasoning_tokens is the
// subset, the convention pricing bills from. OpenCode-family writers
// changed how they store tokens.output, so openCodeOutputExcludesReasoning
// decides per record whether reasoning must be added back. projection marks
// a v2 session_message row.
func applyOpenCodeTokenUsage(
	pm *parser.ParsedMessage,
	md openCodeMessageData,
	dataRaw string,
	parts []openCodePartRow,
	projection bool,
) {
	if md.ModelID != "" {
		pm.Model = md.ModelID
	} else if md.Model.ModelID != "" {
		pm.Model = md.Model.ModelID
	}
	raws := []string{dataRaw}
	for _, part := range parts {
		if extractOpenCodePartType(part.data) == "step-finish" {
			raws = append(raws, part.data)
		}
	}
	fields, ok := collectOpenCodeTokenFields(raws...)
	if !ok {
		return
	}

	output := fields.output
	if openCodeOutputExcludesReasoning(fields, projection) {
		output += fields.reasoning
	}
	normalized := map[string]int{
		"input_tokens":                fields.input,
		"output_tokens":               output,
		"cache_read_input_tokens":     fields.cacheRead,
		"cache_creation_input_tokens": fields.cacheCreate,
	}
	if fields.reasoning > 0 {
		normalized["reasoning_tokens"] = fields.reasoning
	}
	j, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	pm.TokenUsage = j
	pm.OutputTokens = output
	pm.HasOutputTokens = fields.hasOutput || fields.reasoning > 0
	pm.ContextTokens = fields.input +
		fields.cacheRead + fields.cacheCreate
	pm.HasContextTokens = fields.hasInput ||
		fields.hasCacheRead || fields.hasCacheCreate
}

// applyOpenCodeRecordedCost keeps the cost OpenCode, Kilo, and MiMo Code
// record for each model request on its step-finish part, summed over the
// message. The message's own cost is not used: Kilo adds child subagent
// costs into the parent message, and MiMo Code adds max-mode candidate costs,
// so it covers more than this message's requests. The step cost is usually
// the harness's estimate from models.dev rates, 0 for a model it cannot
// price; for some providers it is the provider's reported charge.
func applyOpenCodeRecordedCost(pm *parser.ParsedMessage, parts []openCodePartRow) {
	var total money.Money
	found := false
	for _, part := range parts {
		if extractOpenCodePartType(part.data) != "step-finish" {
			continue
		}
		cost, ok := parser.RecordedCostDollars(gjson.Get(part.data, "cost"))
		if !ok {
			continue
		}
		sum, err := money.Add(total, cost)
		if err != nil {
			return
		}
		total, found = sum, true
	}
	if found {
		pm.SetRecordedCost(total)
	}
}

type openCodeTokenFields struct {
	input          int
	output         int
	reasoning      int
	cacheRead      int
	cacheCreate    int
	total          int
	hasInput       bool
	hasOutput      bool
	hasCacheRead   bool
	hasCacheCreate bool
	hasTotal       bool
}

// openCodeOutputExcludesReasoning reports whether a record's tokens.output
// omits its tokens.reasoning, so the stored output must add it back.
//
// OpenCode before v1.3.16 and Kilo before v7.2.6 stored the SDK's output
// count, which already includes reasoning. Later builds, every MiMo Code
// release, and every v2 session_message writer store output minus reasoning
// and bill reasoning separately. The v1 writers in both eras persist
// tokens.total, the SDK's input-plus-output total, so the record shows which
// convention wrote it: a total that counts reasoning on top of output means
// output excludes it. A v1 record with no total or a total that matches
// neither sum keeps its stored output, which never bills reasoning twice.
// v2 projections carry no total; all of their writers postdate the change.
func openCodeOutputExcludesReasoning(fields openCodeTokenFields, projection bool) bool {
	if fields.reasoning <= 0 {
		return false
	}
	if projection {
		return true
	}
	if !fields.hasTotal {
		return false
	}
	base := fields.input + fields.cacheRead + fields.cacheCreate + fields.output
	return fields.total == base+fields.reasoning
}

func collectOpenCodeTokenFields(
	raws ...string,
) (openCodeTokenFields, bool) {
	var (
		fields openCodeTokenFields
		value  bool
	)

	for _, raw := range raws {
		tokens := gjson.Get(raw, "tokens")
		if !tokens.Exists() {
			continue
		}
		if field := tokens.Get("input"); field.Exists() {
			fields.input = int(field.Int())
			fields.hasInput = true
			value = true
		}
		if field := tokens.Get("output"); field.Exists() {
			fields.output = int(field.Int())
			fields.hasOutput = true
			value = true
		}
		if field := tokens.Get("reasoning"); field.Exists() {
			fields.reasoning = max(int(field.Int()), 0)
		}
		if field := tokens.Get("total"); field.Exists() && field.Type == gjson.Number {
			fields.total = int(field.Int())
			fields.hasTotal = true
		}
		if field := tokens.Get("cache.read"); field.Exists() {
			fields.cacheRead = int(field.Int())
			fields.hasCacheRead = true
			value = true
		}
		if field := tokens.Get("cache.write"); field.Exists() {
			fields.cacheCreate = int(field.Int())
			fields.hasCacheCreate = true
			value = true
		}
	}

	return fields, value
}

// openCodeDefaultTitleRe matches the exact placeholder format
// OpenCode uses before the LLM generates a real title:
// "New session - 2026-03-22T10:00:00.000Z" or
// "Child session - 2026-03-22T10:00:00.000Z".
var openCodeDefaultTitleRe = regexp.MustCompile(
	`^(New session|Child session) - \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`,
)

func isOpenCodeDefaultTitle(title string) bool {
	return openCodeDefaultTitleRe.MatchString(title)
}

func normalizeOpenCodeRole(role string) parser.RoleType {
	switch role {
	case "user":
		return parser.RoleUser
	case "assistant":
		return parser.RoleAssistant
	default:
		return ""
	}
}

func openCodeAttachment(name, mime string) string {
	if strings.HasPrefix(mime, "image/") {
		if name == "" {
			return parser.ImageMarker
		}
		return parser.ImageMarker + "\n[Attachment: " + name + "]"
	}
	return "[Attachment: " + parser.FirstNonEmptyJSONLString(name, mime) + "]"
}

func decodeOpenCodeV1TextFile(mime, rawURL string) (string, bool) {
	if !strings.HasPrefix(mime, "text/") || !strings.HasPrefix(rawURL, "data:") {
		return "", false
	}
	header, payload, ok := strings.Cut(rawURL[len("data:"):], ",")
	if !ok {
		return "", false
	}
	var (
		decoded []byte
		err     error
	)
	if strings.HasSuffix(header, ";base64") {
		decoded, err = base64.StdEncoding.DecodeString(payload)
	} else {
		var unescaped string
		unescaped, err = url.PathUnescape(payload)
		decoded = []byte(unescaped)
	}
	if err != nil || !utf8.Valid(decoded) || len(decoded) == 0 {
		return "", false
	}
	return string(decoded), true
}

func formatOpenCodeSubtask(data string) string {
	command := strings.TrimSpace(gjson.Get(data, "command").Str)
	prompt := strings.TrimSpace(gjson.Get(data, "prompt").Str)
	desc := strings.TrimSpace(gjson.Get(data, "description").Str)
	body := parser.FirstNonEmptyJSONLString(prompt, desc)
	if command != "" {
		cmd := "/" + strings.TrimPrefix(command, "/")
		if body == "" || body == cmd || body == command {
			return cmd
		}
		if strings.HasPrefix(body, cmd+" ") || strings.HasPrefix(body, cmd+"\n") {
			return body
		}
		return cmd + "\n" + body
	}
	return body
}

type openCodeBuiltMessage struct {
	msg         parser.ParsedMessage
	attached    string
	subtaskOnly bool
}

func buildOpenCodeMessage(
	ctx context.Context,
	ordinal int,
	messageID string,
	role parser.RoleType,
	timeCreatedMs int64,
	parts []openCodePartRow,
	cwd string,
) (parser.ParsedMessage, string) {
	built := buildOpenCodeMessageWithMeta(ctx, ordinal, messageID, role, timeCreatedMs, parts, cwd)
	return built.msg, built.attached
}

func buildOpenCodeMessageWithMeta(
	ctx context.Context,
	ordinal int,
	messageID string,
	role parser.RoleType,
	timeCreatedMs int64,
	parts []openCodePartRow,
	cwd string,
) openCodeBuiltMessage {
	type inlineTextFile struct {
		label string
		body  string
	}
	var (
		inlineFiles     []inlineTextFile
		synthetic       []string
		texts           []string
		thinking        []string
		toolCalls       []parser.ParsedToolCall
		hasThinking     bool
		hasToolUse      bool
		hasSubtaskText  bool
		hasNonSubtaskTx bool
	)

	for _, p := range parts {
		partType := extractOpenCodePartType(p.data)
		switch partType {
		case "file":
			if role != parser.RoleUser {
				continue
			}
			filename := gjson.Get(p.data, "filename").Str
			mime := gjson.Get(p.data, "mime").Str
			attachment := openCodeAttachment(filename, mime)
			if body, ok := decodeOpenCodeV1TextFile(mime, gjson.Get(p.data, "url").Str); ok {
				inlineFiles = append(inlineFiles, inlineTextFile{label: attachment, body: body})
				continue
			}
			texts = append(texts, attachment)
			hasNonSubtaskTx = true
		case "subtask":
			if role != parser.RoleUser {
				continue
			}
			if text := formatOpenCodeSubtask(p.data); text != "" {
				texts = append(texts, text)
				hasSubtaskText = true
			}
		case "text":
			d := decodeOpenCodeText(p.data)
			text := d.Text
			if role == parser.RoleUser && d.Synthetic && text != "" {
				synthetic = append(synthetic, text)
				continue
			}
			if text != "" {
				texts = append(texts, text)
				hasNonSubtaskTx = true
			}
		case "tool":
			hasToolUse = true
			tc := extractOpenCodeToolCall(ctx, p.data, cwd)
			if tc.ToolName != "" {
				toolCalls = append(toolCalls, tc)
			}
		case "reasoning":
			text := extractOpenCodeText(p.data)
			if text != "" {
				hasThinking = true
				thinking = append(thinking, text)
				texts = append(texts,
					"[Thinking]\n"+text+"\n[/Thinking]")
				hasNonSubtaskTx = true
			}
		}
		// skip step-start, step-finish, patch, etc.
	}

	// OpenCode v1 emits both a synthetic text part with the file's contents
	// and the inline file part for plain-text attachments. Skip expanding the
	// file body into :attached when a synthetic part already carries it so the
	// searchable row does not duplicate the file contents.
	var attachedFiles []string
	for _, f := range inlineFiles {
		trimmed := strings.TrimSpace(f.body)
		dupInSynthetic := false
		if trimmed != "" {
			for _, s := range synthetic {
				if strings.Contains(s, trimmed) {
					dupInSynthetic = true
					break
				}
			}
		}
		if dupInSynthetic {
			texts = append(texts, f.label)
			hasNonSubtaskTx = true
			continue
		}
		attachedFiles = append(attachedFiles, f.label+"\n"+f.body)
	}

	content := strings.Join(texts, "\n")
	attachedParts := make([]string, 0, len(attachedFiles)+len(synthetic))
	attachedParts = append(attachedParts, attachedFiles...)
	attachedParts = append(attachedParts, synthetic...)
	subtaskOnly := role == parser.RoleUser && hasSubtaskText && !hasNonSubtaskTx && !hasToolUse && len(attachedFiles) == 0
	hidden := false
	if len(attachedFiles) > 0 && strings.TrimSpace(content) == "" {
		labels := make([]string, len(attachedFiles))
		for i, file := range attachedFiles {
			labels[i], _, _ = strings.Cut(file, "\n")
		}
		content = strings.Join(labels, "\n")
	} else if len(synthetic) > 0 && strings.TrimSpace(content) == "" {
		hidden = true
		content = strings.Join(synthetic, "\n")
		attachedParts = nil
	}
	return openCodeBuiltMessage{
		msg: parser.ParsedMessage{
			IsSystem: hidden,
			Ordinal:  ordinal,
			Role:     role,
			Content:  content,
			// Reasoning text is carried separately for consumers that read
			// thinking_text; the inline marker above stays for older renderers.
			ThinkingText: strings.Join(thinking, "\n\n"),
			// The storage message ID is the stable identity archive guards use
			// to match stored rows when ordinals shift or are sparse.
			SourceUUID:    messageID,
			Timestamp:     parser.MillisToTime(timeCreatedMs),
			HasThinking:   hasThinking,
			HasToolUse:    hasToolUse,
			ContentLength: len(content),
			ToolCalls:     parser.ExpandPatchCalls(toolCalls, "patchText"),
		},
		attached:    strings.Join(attachedParts, "\n"),
		subtaskOnly: subtaskOnly,
	}
}

// openCodePartTypeData extracts just the type from a part's
// JSON data blob.
type openCodePartTypeData struct {
	Type string `json:"type"`
}

func extractOpenCodePartType(data string) string {
	var d openCodePartTypeData
	if json.Unmarshal([]byte(data), &d) != nil {
		return ""
	}
	return d.Type
}

// openCodeTextData is the JSON structure for a text part's data.
type openCodeTextData struct {
	Synthetic bool   `json:"synthetic"`
	Content   string `json:"content"`
	Text      string `json:"text"`
}

func extractOpenCodeText(data string) string { return decodeOpenCodeText(data).Text }
func decodeOpenCodeText(data string) openCodeTextData {
	var d openCodeTextData
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return openCodeTextData{}
	}
	if d.Content != "" {
		d.Text = d.Content
	}
	return d
}

// openCodeToolData is the JSON structure for a tool part's data.
type openCodeToolData struct {
	ToolName string         `json:"tool"`
	CallID   string         `json:"callID"`
	State    jsontext.Value `json:"state"`
}

// openCodeToolState holds the nested state of a tool call.
type openCodeToolState struct {
	Input    jsontext.Value `json:"input"`
	Output   jsontext.Value `json:"output"`
	Error    jsontext.Value `json:"error"`
	Metadata jsontext.Value `json:"metadata"`
	Status   string         `json:"status"`
	Time     struct {
		Start int64 `json:"start"`
		End   int64 `json:"end"`
	} `json:"time"`
}

// openCodeToolMetadata holds the optional metadata from a tool state.
type openCodeToolMetadata struct {
	SessionID   string `json:"sessionId"`
	Exit        int    `json:"exit"`
	Interrupted bool   `json:"interrupted"`
}

func openCodeSubagentID(metadata []byte, key string) string {
	if id := gjson.GetBytes(metadata, key).Str; id != "" {
		return "opencode:" + id
	}
	return ""
}

func extractOpenCodeToolCall(ctx context.Context, data, cwd string) parser.ParsedToolCall {
	var d openCodeToolData
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return parser.ParsedToolCall{}
	}

	var (
		inputJSON     string
		isFailure     bool
		state         openCodeToolState
		stateValid    bool
		metadata      openCodeToolMetadata
		metadataValid bool
	)
	if len(d.State) > 0 {
		if err := json.Unmarshal(d.State, &state); err == nil {
			stateValid = true
			if len(state.Input) > 0 {
				inputJSON = string(state.Input)
			}
			// OpenCode records the shell exit code in the tool
			// state metadata. On Windows the output text carries
			// no "exit status N" marker, so metadata.exit is the
			// only reliable failure signal.
			if len(state.Metadata) > 0 {
				if err := json.Unmarshal(state.Metadata, &metadata); err == nil {
					metadataValid = true
					if d.ToolName == "bash" && metadata.Exit > 0 {
						isFailure = true
					}
				}
			}
		}
	}

	var skillName string
	switch d.ToolName {
	case "skill":
		skillName = gjson.Get(inputJSON, "skill").Str
		if skillName == "" {
			skillName = gjson.Get(inputJSON, "name").Str
		}
	default:
		skillName = inferOpenCodeSkillName(ctx, d.ToolName, inputJSON, cwd)
	}

	tc := parser.ParsedToolCall{
		ToolUseID: d.CallID,
		ToolName:  d.ToolName,
		Category:  parser.NormalizeToolCategory(d.ToolName),
		InputJSON: inputJSON,
		SkillName: skillName,
	}

	if d.ToolName == "task" && metadata.SessionID != "" {
		tc.SubagentSessionID = "opencode:" + metadata.SessionID
	}

	// OpenCode records model calls to unknown or malformed tools as a
	// synthetic "invalid" tool whose execute succeeds, so state.status
	// is "completed" and carries no error signal. Attach an errored
	// result event so tool health counts these as failures.
	if d.ToolName == "invalid" {
		isFailure = true
	}

	terminal := stateValid && (state.Status == "completed" || state.Status == "error")
	content := gjson.ParseBytes(state.Output).Str
	errorText := gjson.ParseBytes(state.Error).Str
	if errorText != "" {
		content = errorText
	}
	status := "completed"
	if state.Status == "error" || isFailure {
		status = "errored"
	}
	started := state.Time.Start > 0
	ordered := state.Time.End >= state.Time.Start
	interrupted := metadataValid && metadata.Interrupted
	if state.Status == "error" && gjson.ParseBytes(state.Output).Str == "" {
		// A failed or interrupted call keeps what it streamed in its metadata.
		if output := gjson.GetBytes(state.Metadata, "output").Str; output != "" {
			content = output
			if errorText != "" {
				content += "\n" + errorText
			}
		}
	}
	syntheticInterrupted := state.Status == "error" && interrupted && state.Time.Start == state.Time.End
	// Interrupted calls can carry equal synthetic bounds without running.
	if terminal && started && ordered && !syntheticInterrupted {
		tc.ResultEvents = append(tc.ResultEvents,
			parser.ParsedToolResultEvent{
				ToolUseID: d.CallID,
				Source:    "tool_execution",
				Status:    "started",
				Timestamp: parser.MillisToTime(state.Time.Start),
			},
			parser.ParsedToolResultEvent{
				ToolUseID: d.CallID,
				Source:    "tool_execution",
				Status:    status,
				Content:   content,
				Timestamp: parser.MillisToTime(state.Time.End),
			},
		)
	} else if isFailure || (terminal && content != "") {
		tc.ResultEvents = append(tc.ResultEvents, parser.ParsedToolResultEvent{
			ToolUseID: d.CallID,
			Status:    status,
			Content:   content,
		})
	}

	return tc
}

func inferOpenCodeSkillName(ctx context.Context, toolName, inputJSON, cwd string) string {
	if parser.IsCursorSkillReadTool(toolName) {
		// OpenCode's read-tool input carries no cwd/workdir key, so
		// InferSkillNameFromJSONPaths can't resolve relative SKILL.md
		// paths and falls back to the parent directory name. Try the
		// file_path directly against the session worktree first.
		if fp := gjson.Get(inputJSON, "file_path").Str; fp != "" && cwd != "" {
			if name := parser.SkillNameFromPath(ctx, fp, cwd); name != "" {
				return name
			}
		}
		return parser.InferSkillNameFromJSONPaths(ctx, inputJSON)
	}
	return parser.InferCodexSkillNameWithBase(ctx, toolName, inputJSON, cwd)
}

type openCodeStorageTime struct {
	Created int64 `json:"created"`
	Start   int64 `json:"start"`
	End     int64 `json:"end"`
	Updated int64 `json:"updated"`
}

func (t openCodeStorageTime) messageSortTime() int64 {
	switch {
	case t.Created != 0:
		return t.Created
	case t.Start != 0:
		return t.Start
	case t.End != 0:
		return t.End
	default:
		return t.Updated
	}
}

func (t openCodeStorageTime) partSortTime() int64 {
	switch {
	case t.Start != 0:
		return t.Start
	case t.Created != 0:
		return t.Created
	case t.End != 0:
		return t.End
	default:
		return t.Updated
	}
}

type openCodeStorageSessionFile struct {
	ID        string              `json:"id"`
	Directory string              `json:"directory"`
	ParentID  string              `json:"parentID"`
	Title     string              `json:"title"`
	Time      openCodeStorageTime `json:"time"`
}

type openCodeStorageSnapshot struct {
	sessionPath string
	fileSize    int64
	fileMtime   int64
	session     openCodeSessionRow
	directory   string
	worktree    string
	messages    []openCodeMessageRow
	parts       map[string][]openCodePartRow
}

func loadOpenCodeStorageSnapshot(ctx context.Context,
	sessionPath string,
	includeMtime bool,
) (openCodeStorageSnapshot, error) {
	raw, err := os.ReadFile(sessionPath)
	if err != nil {
		return openCodeStorageSnapshot{}, fmt.Errorf(
			"reading opencode session file %s: %w",
			sessionPath, err,
		)
	}

	var sf openCodeStorageSessionFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		return openCodeStorageSnapshot{}, fmt.Errorf(
			"decoding opencode session file %s: %w",
			sessionPath, err,
		)
	}
	if sf.ID == "" {
		return openCodeStorageSnapshot{}, fmt.Errorf(
			"opencode session file %s missing id",
			sessionPath,
		)
	}

	root := filepath.Dir(filepath.Dir(filepath.Dir(
		filepath.Dir(sessionPath),
	)))
	msgs, err := loadOpenCodeStorageMessages(root, sf.ID)
	if err != nil {
		return openCodeStorageSnapshot{}, err
	}
	parts, err := loadOpenCodeStorageParts(root, msgs)
	if err != nil {
		return openCodeStorageSnapshot{}, err
	}
	var fileMtime int64
	if includeMtime {
		fileMtime, err = OpenCodeSourceMtime(ctx, sessionPath)
		if err != nil {
			return openCodeStorageSnapshot{}, err
		}
	}
	worktree, err := resolveOpenCodeStorageWorktree(sessionPath, sf.Directory)
	if err != nil {
		return openCodeStorageSnapshot{}, err
	}

	return openCodeStorageSnapshot{
		sessionPath: sessionPath,
		fileSize:    int64(len(raw)),
		fileMtime:   fileMtime,
		session: openCodeSessionRow{
			id:          sf.ID,
			parentID:    sf.ParentID,
			title:       sf.Title,
			timeCreated: sf.Time.Created,
			timeUpdated: sf.Time.Updated,
		},
		directory: sf.Directory,
		worktree:  worktree,
		messages:  msgs,
		parts:     parts,
	}, nil
}

func (s openCodeStorageSnapshot) fingerprint() string {
	return buildOpenCodeSessionFingerprint(
		s.session,
		s.directory,
		s.worktree,
		s.messages,
		s.parts,
	)
}

func (s openCodeStorageSnapshot) hasMaterializedMessages() bool {
	for _, msg := range s.messages {
		var md openCodeMessageData
		if json.Unmarshal([]byte(msg.data), &md) != nil ||
			normalizeOpenCodeRole(md.Role) == "" {
			continue
		}
		for _, part := range s.parts[msg.id] {
			switch extractOpenCodePartType(part.data) {
			case "tool":
				return true
			case "text":
				if strings.TrimSpace(extractOpenCodeText(part.data)) != "" {
					return true
				}
			case "reasoning":
				if extractOpenCodeText(part.data) != "" {
					return true
				}
			}
		}
	}
	return false
}

type openCodeStorageMessageFile struct {
	ID         string `json:"id"`
	SessionID  string `json:"sessionID"`
	Role       string `json:"role"`
	ModelID    string `json:"modelID"`
	ProviderID string `json:"providerID"`
	Model      struct {
		ModelID    string `json:"modelID"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Time openCodeStorageTime `json:"time"`
}

type openCodeStoragePartFile struct {
	ID        string              `json:"id"`
	SessionID string              `json:"sessionID"`
	MessageID string              `json:"messageID"`
	Time      openCodeStorageTime `json:"time"`
}

func loadOpenCodeStorageMessages(
	root, sessionID string,
) ([]openCodeMessageRow, error) {
	dir := filepath.Join(root, "storage", "message", sessionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf(
			"reading opencode message dir %s: %w", dir, err,
		)
	}

	var msgs []openCodeMessageRow
	for _, entry := range entries {
		if entry.IsDir() ||
			!strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf(
				"reading opencode message file %s: %w",
				path, err,
			)
		}
		var mf openCodeStorageMessageFile
		if err := json.Unmarshal(raw, &mf); err != nil {
			return nil, fmt.Errorf(
				"decoding opencode message file %s: %w",
				path, err,
			)
		}
		if mf.ID == "" {
			return nil, fmt.Errorf(
				"opencode message file %s missing id",
				path,
			)
		}
		msgs = append(msgs, openCodeMessageRow{
			id:          mf.ID,
			data:        string(raw),
			timeCreated: mf.Time.messageSortTime(),
			fileMtime:   mustEntryMtime(entry),
		})
	}

	sort.Slice(msgs, func(i, j int) bool {
		if msgs[i].timeCreated == msgs[j].timeCreated {
			return msgs[i].id < msgs[j].id
		}
		return msgs[i].timeCreated < msgs[j].timeCreated
	})
	return msgs, nil
}

func loadOpenCodeStorageParts(
	root string, msgs []openCodeMessageRow,
) (map[string][]openCodePartRow, error) {
	parts := make(map[string][]openCodePartRow, len(msgs))
	for _, msg := range msgs {
		dir := filepath.Join(root, "storage", "part", msg.id)
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf(
				"reading opencode part dir %s: %w", dir, err,
			)
		}
		for _, entry := range entries {
			if entry.IsDir() ||
				!strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf(
					"reading opencode part file %s: %w",
					path, err,
				)
			}
			var pf openCodeStoragePartFile
			if err := json.Unmarshal(raw, &pf); err != nil {
				return nil, fmt.Errorf(
					"decoding opencode part file %s: %w",
					path, err,
				)
			}
			if pf.ID == "" {
				return nil, fmt.Errorf(
					"opencode part file %s missing id",
					path,
				)
			}
			if pf.MessageID == "" {
				pf.MessageID = msg.id
			}
			parts[msg.id] = append(parts[msg.id], openCodePartRow{
				id:          pf.ID,
				messageID:   pf.MessageID,
				data:        string(raw),
				timeCreated: pf.Time.partSortTime(),
				fileMtime:   mustEntryMtime(entry),
			})
		}
	}
	return parts, nil
}

// OpenCodeSourceMtime returns a composite mtime for either an
// OpenCode storage session JSON path or a legacy SQLite virtual
// path in the form opencode.db#<sessionID>.
func OpenCodeSourceMtime(ctx context.Context, sourcePath string) (int64, error) {
	if sourcePath == "" {
		return 0, nil
	}
	if dbPath, sessionID, ok := parser.ParseOpenCodeFormatVirtualPath(
		parser.OpenCodeFmt.DBName, sourcePath,
	); ok {
		return openCodeSQLiteSessionMtime(ctx, dbPath, sessionID)
	}
	return openCodeStorageSessionMtime(sourcePath)
}

func OpenCodeStorageFingerprintMissing(
	storedHash, currentHash string,
) bool {
	stored, ok := decodeOpenCodeStorageFingerprint(storedHash)
	if !ok {
		return false
	}
	current, ok := decodeOpenCodeStorageFingerprint(currentHash)
	if !ok {
		return false
	}
	if stored.Session != nil {
		if current.Session == nil ||
			*current.Session != *stored.Session {
			return true
		}
	}

	currentMsgs := make(map[string]openCodeStorageFingerprintMessage, len(current.Messages))
	for _, msg := range current.Messages {
		currentMsgs[msg.ID] = msg
	}
	for _, storedMsg := range stored.Messages {
		currentMsg, ok := currentMsgs[storedMsg.ID]
		if !ok || currentMsg.Time < storedMsg.Time ||
			currentMsg.Hash != storedMsg.Hash {
			return true
		}
		currentParts := make(map[string]openCodeStorageFingerprintPart, len(currentMsg.Parts))
		for _, part := range currentMsg.Parts {
			currentParts[part.ID] = part
		}
		for _, storedPart := range storedMsg.Parts {
			currentPart, ok := currentParts[storedPart.ID]
			if !ok || currentPart.Time < storedPart.Time ||
				currentPart.Hash != storedPart.Hash {
				return true
			}
		}
	}
	return false
}

func buildOpenCodeStorageFingerprint(
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
) string {
	return buildOpenCodeStorageFingerprintWithSession(nil, msgs, parts)
}

func buildOpenCodeSessionFingerprint(
	s openCodeSessionRow,
	directory, worktree string,
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
) string {
	return buildOpenCodeStorageFingerprintWithSession(
		&openCodeStorageFingerprintSession{
			ID:          s.id,
			ProjectID:   s.projectID,
			ParentID:    s.parentID,
			Title:       s.title,
			Directory:   directory,
			Worktree:    worktree,
			TimeCreated: s.timeCreated,
			TimeUpdated: s.timeUpdated,
		},
		msgs,
		parts,
	)
}

func buildOpenCodeStorageFingerprintWithSession(
	session *openCodeStorageFingerprintSession,
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
) string {
	fp := openCodeStorageFingerprint{
		Session: session,
		Messages: make(
			[]openCodeStorageFingerprintMessage,
			0, len(msgs),
		),
	}
	for _, msg := range msgs {
		partRows := append([]openCodePartRow(nil), parts[msg.id]...)
		sort.Slice(partRows, func(i, j int) bool {
			if partRows[i].timeCreated == partRows[j].timeCreated {
				return partRows[i].id < partRows[j].id
			}
			return partRows[i].timeCreated < partRows[j].timeCreated
		})
		fpMsg := openCodeStorageFingerprintMessage{
			ID:   msg.id,
			Time: msg.timeCreated,
			Hash: openCodeStorageFingerprintHash(msg.data),
		}
		for _, part := range partRows {
			fpMsg.Parts = append(fpMsg.Parts,
				openCodeStorageFingerprintPart{
					ID:   part.id,
					Time: part.timeCreated,
					Hash: openCodeStorageFingerprintHash(part.data),
				},
			)
		}
		fp.Messages = append(fp.Messages, fpMsg)
	}
	raw, err := json.Marshal(fp)
	if err != nil {
		return ""
	}
	return parser.OpenCodeStorageFingerprintPrefix + string(raw)
}

func decodeOpenCodeStorageFingerprint(
	hash string,
) (openCodeStorageFingerprint, bool) {
	if !strings.HasPrefix(hash, parser.OpenCodeStorageFingerprintPrefix) {
		return openCodeStorageFingerprint{}, false
	}
	raw := strings.TrimPrefix(hash, parser.OpenCodeStorageFingerprintPrefix)
	var fp openCodeStorageFingerprint
	if err := json.Unmarshal([]byte(raw), &fp); err != nil {
		return openCodeStorageFingerprint{}, false
	}
	return fp, true
}

func openCodeStorageFingerprintHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// openCodeSQLiteSessionMtimeComposite is openCodeSQLiteSessionMtime with the
// schema-support flag the fingerprint needs to decide whether the shared
// container's size still has to act as a fallback change signal.
func openCodeSQLiteSessionMtimeComposite(ctx context.Context,
	dbPath, sessionID string,
) (int64, string, bool, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return 0, "", false, nil
		}
		return 0, "", false, fmt.Errorf(
			"stat opencode db %s: %w", dbPath, err,
		)
	}

	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return 0, "", false, err
	}
	defer db.Close()

	timeUpdated, digest, composite, err := openCodeSessionCompositeMtime(ctx,
		db, dbPath, sessionID,
	)
	if err != nil {
		return 0, "", false, err
	}
	if timeUpdated == 0 {
		return 0, digest, composite, nil
	}
	return timeUpdated * 1_000_000, digest, composite, nil
}

func openCodeSQLiteSessionMtime(ctx context.Context,
	dbPath, sessionID string,
) (int64, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf(
			"stat opencode db %s: %w", dbPath, err,
		)
	}

	db, err := openOpenCodeDB(dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()

	timeUpdated, _, err := openCodeSessionWatermark(ctx, db, dbPath, sessionID)
	if err != nil {
		return 0, err
	}
	if timeUpdated == 0 {
		return 0, nil
	}
	return timeUpdated * 1_000_000, nil
}

func openCodeStorageSessionMtime(
	sessionPath string,
) (int64, error) {
	info, err := os.Stat(sessionPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf(
			"stat opencode session file %s: %w",
			sessionPath, err,
		)
	}

	root := filepath.Dir(filepath.Dir(filepath.Dir(
		filepath.Dir(sessionPath),
	)))
	messageRoot := filepath.Join(root, "storage", "message")
	partRoot := filepath.Join(root, "storage", "part")
	sessionID := strings.TrimSuffix(
		filepath.Base(sessionPath), filepath.Ext(sessionPath),
	)
	fileMtime := info.ModTime().UnixNano()

	messageDir := filepath.Join(root, "storage", "message", sessionID)
	fileMtime = max(fileMtime, statMtime(messageDir))
	var session struct {
		Directory string `json:"directory"`
	}
	if raw, readErr := os.ReadFile(sessionPath); readErr == nil {
		if json.Unmarshal(raw, &session) == nil &&
			!openCodeUsableWorktree(strings.TrimSpace(session.Directory)) {
			fileMtime = max(fileMtime, statMtime(openCodeProjectPath(sessionPath)))
		}
	}
	msgEntries, err := os.ReadDir(messageDir)
	if err != nil {
		if os.IsNotExist(err) {
			fileMtime = max(fileMtime, statMtime(messageRoot))
			return fileMtime, nil
		}
		return 0, fmt.Errorf(
			"reading opencode message dir %s: %w",
			messageDir, err,
		)
	}
	for _, entry := range msgEntries {
		if entry.IsDir() ||
			!strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		fileMtime = max(fileMtime, mustEntryMtime(entry))
		messageID := strings.TrimSuffix(
			entry.Name(), filepath.Ext(entry.Name()),
		)
		partDir := filepath.Join(root, "storage", "part", messageID)
		fileMtime = max(fileMtime, statMtime(partDir))
		partEntries, err := os.ReadDir(partDir)
		if err != nil {
			if os.IsNotExist(err) {
				fileMtime = max(fileMtime, statMtime(partRoot))
				continue
			}
			return 0, fmt.Errorf(
				"reading opencode part dir %s: %w",
				partDir, err,
			)
		}
		for _, partEntry := range partEntries {
			if partEntry.IsDir() ||
				!strings.HasSuffix(partEntry.Name(), ".json") {
				continue
			}
			fileMtime = max(fileMtime, mustEntryMtime(partEntry))
		}
	}

	return fileMtime, nil
}

func mustEntryMtime(entry os.DirEntry) int64 {
	info, err := entry.Info()
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}

func statMtime(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}
