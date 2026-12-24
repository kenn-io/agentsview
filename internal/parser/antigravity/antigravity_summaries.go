package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// Besides titles, a root's conversation_summaries.db records two facts that
// the transcript does not: each conversation's workspace folders, and the
// conversation that started a sub-agent conversation. Both providers read
// them through loadAntigravitySummaries. Discovery turns the workspace into
// source CWD authority and parsing applies the parent. Each source's
// fingerprint covers both, so a store-only change reparses only the affected
// conversations on changed-path syncs and on the next full sync.

// antigravitySummary is what one conversation's summary row says outside its
// transcript.
type antigravitySummary struct {
	// workspace is the first workspace folder as a local path, or "" when
	// that folder is not local. hasWorkspace reports whether any folder is
	// named.
	workspace    string
	hasWorkspace bool
	// workspaceRecorded reports whether the store records workspaces at all.
	workspaceRecorded bool
	// parentID is the canonical ID of the conversation that started this
	// one, or "".
	parentID string
}

// antigravitySummaries is one read of a root's summary store. err is set when
// the store exists but cannot be read.
type antigravitySummaries struct {
	byID map[string]antigravitySummary
	err  error
}

// cwdResolution describes what the store knows about a conversation's local
// working directory. A conversation the store does not list, or lists with no
// workspace folder, leaves the parsed value. An unreadable store keeps the
// stored value until a later read succeeds.
func (s antigravitySummaries) cwdResolution(id string) parser.SourceCwdResolution {
	if s.err != nil {
		return parser.SourceCwdResolution{State: parser.SourceCwdUnavailable}
	}
	summary := s.byID[id]
	switch {
	case !summary.workspaceRecorded:
		return parser.SourceCwdResolution{}
	case !summary.hasWorkspace:
		// The row names no folder, so the conversation has none. This
		// clears a stored cwd even when a cwd allow-list filters the parse.
		return parser.SourceCwdResolution{State: parser.SourceCwdNone}
	case summary.workspace == "":
		return parser.SourceCwdResolution{State: parser.SourceCwdAmbiguous}
	}
	return parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: summary.workspace}
}

// parent returns the conversation that started id, or "".
func (s antigravitySummaries) parent(id string) string {
	parent := s.byID[id].parentID
	if strings.EqualFold(parent, id) {
		return ""
	}
	return parent
}

// fingerprintDigest condenses what the store says about id. A source
// fingerprint ends with it, so a parse can check that it read the same values
// the fingerprint covered.
// A conversation the store does not list adds nothing, so roots without a
// store keep their fingerprints. An unreadable store lists nothing, so the
// conversation reparses again once the store reads.
func (s antigravitySummaries) fingerprintDigest(id string) string {
	summary, ok := s.byID[id]
	if !ok {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%t\x00%t\x00%d\x00%s\x00%s\x00", summary.workspaceRecorded,
		summary.hasWorkspace, len(summary.workspace), summary.workspace, s.parent(id))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// antigravityHashWithSummary appends a summary digest to a source hash.
func antigravityHashWithSummary(hash, digest string) string {
	return hash + "." + digest
}

// antigravityHashCoversSummary reports whether a source hash was taken with
// the summary values a parse read. When it was not, for example because the
// store became unreadable, disappeared, or changed between fingerprint and
// parse, the parse leaves its source hash unset and the next sync reparses.
// A store unreadable at both points matches, so it does not reparse every
// sync.
func antigravityHashCoversSummary(hash, digest string) bool {
	return hash != "" && strings.HasSuffix(hash, "."+digest)
}

// AntigravityHashCoversSummary reports whether a stored session hash already
// reflects digest (workspace and parent summary values).
func AntigravityHashCoversSummary(hash, digest string) bool {
	return antigravityHashCoversSummary(hash, digest)
}

// AntigravityCLISummaryID maps a raw Antigravity CLI session ID (including
// implicit- prefixed IDs) to its conversation_summaries.conversation_id key.
func AntigravityCLISummaryID(rawID string) string {
	return strings.TrimPrefix(rawID, antigravityImplicitTag)
}

// InvalidateAntigravitySummaries expires the cached summary read for root.
func InvalidateAntigravitySummaries(root string) {
	path := filepath.Join(filepath.Clean(root), parser.AntigravitySummariesDBName)
	antigravitySummariesCache.Lock()
	defer antigravitySummariesCache.Unlock()
	delete(antigravitySummariesCache.stores, path)
	if read := antigravitySummariesCache.loading[path]; read != nil {
		read.invalidated = true
	}
}

// AntigravitySummaryDigests returns the non-title summary fingerprint digest
// (workspace and parent) for every conversation in root's summary store.
func AntigravitySummaryDigests(ctx context.Context, root string) (map[string]string, error) {
	summaries := loadAntigravitySummaries(ctx, root)
	if summaries.err != nil {
		return nil, summaries.err
	}
	digests := make(map[string]string, len(summaries.byID))
	for id := range summaries.byID {
		digests[id] = summaries.fingerprintDigest(id)
	}
	return digests, nil
}

type antigravitySummariesSnapshot struct {
	state     parser.SQLiteContainerState
	summaries antigravitySummaries
	readAt    time.Time
}

var antigravitySummariesNow = time.Now

// antigravitySummariesFailureRetry is how long a failed read stands for the
// same store. It spans the reads of one sync pass, so a locked store is not
// waited on once per conversation, and is short enough that the next pass
// reads again.
const antigravitySummariesFailureRetry = 15 * time.Second

// Discovery, fingerprints, and parsing all ask for the same store, so one
// read serves them while the store's container state holds. Matching markers
// can hide a write, so a cached read expires, and a failed read expires
// sooner.
var antigravitySummariesCache = struct {
	sync.Mutex
	stores  map[string]antigravitySummariesSnapshot
	loading map[string]*summaryRead
}{stores: make(map[string]antigravitySummariesSnapshot), loading: make(map[string]*summaryRead)}

type summaryRead struct {
	done        chan struct{}
	invalidated bool
}

// loadAntigravitySummaries reads the summary store under root.
func loadAntigravitySummaries(ctx context.Context, root string) antigravitySummaries {
	path := filepath.Join(root, parser.AntigravitySummariesDBName)
	cache := &antigravitySummariesCache
	// Coalesce reads per store. Neither stat nor SQLite may hold the lock
	// needed by a different root (notably the editor and CLI stores).
	var state parser.SQLiteContainerState
	var exists bool
	for {
		state, exists = parser.StatSQLiteContainerState(path)
		cache.Lock()
		pending := cache.loading[path]
		if pending == nil {
			break
		}
		cache.Unlock()
		select {
		case <-pending.done:
		case <-ctx.Done():
			return antigravitySummaries{err: ctx.Err()}
		}
	}
	now := antigravitySummariesNow()
	if prior, ok := cache.stores[path]; ok && prior.state == state {
		ttl := parser.SQLiteContainerDigestVerifyInterval
		if prior.summaries.err != nil {
			ttl = antigravitySummariesFailureRetry
		}
		if now.Sub(prior.readAt) < ttl {
			cache.Unlock()
			return prior.summaries
		}
	}
	read := &summaryRead{done: make(chan struct{})}
	cache.loading[path] = read
	cache.Unlock()
	summaries := readAntigravitySummaries(ctx, path)
	cache.Lock()
	defer cache.Unlock()
	delete(cache.loading, path)
	close(read.done)
	if read.invalidated || ctx.Err() != nil {
		return summaries
	}
	if !exists && summaries.err == nil {
		delete(cache.stores, path)
		return summaries
	}
	// Remote imports extract stores into fresh temp roots; bound what stays cached.
	if _, ok := cache.stores[path]; !ok && len(cache.stores) >= 16 {
		clear(cache.stores)
	}
	cache.stores[path] = antigravitySummariesSnapshot{
		state: state, summaries: summaries, readAt: now,
	}
	return summaries
}

// readAntigravitySummaries reads every conversation row. A missing store or
// table yields no rows, and a missing workspace or parent column yields rows
// without that value: builds that predate the columns record neither.
func readAntigravitySummaries(ctx context.Context, path string) antigravitySummaries {
	summaries := antigravitySummaries{byID: make(map[string]antigravitySummary)}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return summaries
	}
	if err != nil {
		return antigravitySummaries{err: err}
	}
	if !info.Mode().IsRegular() {
		return summaries
	}
	parser.ObserveSharedContainerScan(ctx)
	db, err := parser.OpenSQLite(path, parser.SqliteReadOptions{BusyTimeoutMS: parser.LiveStoreBusyTimeoutMS})
	if err != nil {
		return antigravitySummaries{err: err}
	}
	defer db.Close()
	var hasID, hasWorkspaces, hasParent bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'conversation_id'),
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'workspace_uris'),
		EXISTS(SELECT 1 FROM pragma_table_info('conversation_summaries') WHERE name = 'parent_conversation_id')`,
	).Scan(&hasID, &hasWorkspaces, &hasParent); err != nil {
		return antigravitySummaries{err: err}
	}
	if !hasID || !hasWorkspaces && !hasParent {
		return summaries
	}
	workspaceColumn, parentColumn := "''", "''"
	if hasWorkspaces {
		workspaceColumn = "workspace_uris"
	}
	if hasParent {
		parentColumn = "parent_conversation_id"
	}
	rows, err := db.QueryContext(ctx, "SELECT conversation_id, COALESCE("+workspaceColumn+
		", ''), COALESCE("+parentColumn+", '') FROM conversation_summaries")
	if err != nil {
		return antigravitySummaries{err: err}
	}
	defer rows.Close()
	for rows.Next() {
		var id, uris, parentID string
		if err := rows.Scan(&id, &uris, &parentID); err != nil {
			return antigravitySummaries{err: err}
		}
		if id == "" {
			continue
		}
		summary := antigravitySummary{
			parentID:          canonicalAgyCascadeID(strings.TrimSpace(parentID)),
			workspaceRecorded: hasWorkspaces,
		}
		if first := gjson.Get(uris, "0"); first.Type == gjson.String {
			summary.workspace = antigravityWorkspacePath(first.Str)
			summary.hasWorkspace = true
		}
		summaries.byID[id] = summary
	}
	if err := rows.Err(); err != nil {
		return antigravitySummaries{err: err}
	}
	return summaries
}

// FileURIPath converts a file:// URI to a local filesystem path, or returns ""
// when uri is not a file URI naming a local path.
func FileURIPath(uri string) string {
	return antigravityWorkspacePath(uri)
}

// antigravityWorkspacePath converts a recorded workspace URI to a local
// folder path, or returns "" when the URI does not name a local folder.
// Windows drive folders come back with backslashes, as Windows tools report
// them; a URI with a host names a UNC share.
func antigravityWorkspacePath(uri string) string {
	u, err := url.Parse(strings.TrimSpace(uri))
	if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Path == "" {
		return ""
	}
	path := u.Path
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	if host := u.Host; host != "" && !strings.EqualFold(host, "localhost") {
		return `\\` + host + strings.ReplaceAll(path, "/", `\`)
	}
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' && parser.IsASCIILetter(path[1]) {
		drive := path[1:]
		if len(drive) == 2 {
			drive += "/"
		}
		return strings.ReplaceAll(drive, "/", `\`)
	}
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	return path
}
