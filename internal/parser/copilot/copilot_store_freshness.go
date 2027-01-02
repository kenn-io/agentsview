package copilot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

var copilotTranscriptBytesRead atomic.Int64

// CopilotTranscriptBytesRead reports transcript payload work for sync scaling checks.
func CopilotTranscriptBytesRead() int64 { return copilotTranscriptBytesRead.Load() }

// Like the OpenCode factory index, this cache is shared by the short-lived
// providers of one engine. It caches producer inputs, never successful archive
// writes: only the engine's persisted fingerprint comparison permits a skip.
type copilotSourceCache struct {
	mu          sync.Mutex
	transcripts map[string]copilotTranscriptFingerprint
	stores      map[string]copilotStoreFingerprint
	// Work counters pin the amount of payload read by scaling regressions.
	transcriptBytes int64
	usageRows       int64
}

type copilotTranscriptFingerprint struct {
	Stat            uint64
	Size, Mtime     int64
	Hash, SessionID string
	UsesStore       bool
	LinkFiles       []string `json:"link_files,omitempty"`
}

func (f copilotTranscriptFingerprint) encode() (string, error) {
	data, err := json.Marshal(f)
	return base64.RawURLEncoding.EncodeToString(data), err
}

func decodeCopilotTranscriptFingerprint(value string) (copilotTranscriptFingerprint, bool) {
	parts := strings.SplitN(value, ":", 4)
	if len(parts) != 4 || parts[0] != "copilot-session" || parts[1] != "v5" {
		return copilotTranscriptFingerprint{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return copilotTranscriptFingerprint{}, false
	}
	var f copilotTranscriptFingerprint
	if json.Unmarshal(data, &f) != nil {
		return copilotTranscriptFingerprint{}, false
	}
	for _, name := range f.LinkFiles {
		if !validCopilotJournalFilename(name) {
			return copilotTranscriptFingerprint{}, false
		}
	}
	return f, true
}

func copilotStatPaths(path, workspace string, linkFiles []string) []string {
	paths := make([]string, 0, 2+len(linkFiles))
	paths = append(paths, path)
	if workspace != "" {
		paths = append(paths, workspace)
	}
	if len(linkFiles) > 0 {
		dir := filepath.Dir(path)
		for _, name := range linkFiles {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	return paths
}

type copilotStoreMember struct {
	lastID int64
	hash   string
}

type copilotStoreFingerprint struct {
	state   parser.SQLiteContainerState
	members map[string]copilotStoreMember
}

func newCopilotSourceCache() *copilotSourceCache {
	return &copilotSourceCache{
		transcripts: make(map[string]copilotTranscriptFingerprint),
		stores:      make(map[string]copilotStoreFingerprint),
	}
}

func (c *copilotSourceCache) transcript(ctx context.Context, path string, info os.FileInfo, load parser.StoredFingerprintLookup) (copilotTranscriptFingerprint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	workspace := copilotWorkspacePath(path)
	if prior, ok := c.transcripts[path]; ok {
		stat := parser.FileStatTupleDigest(0xC3, copilotStatPaths(path, workspace, prior.LinkFiles)...)
		if stat != 0 && prior.Stat == stat {
			return prior, nil
		}
	}
	if load != nil {
		if value, ok := load(path); ok {
			if prior, valid := decodeCopilotTranscriptFingerprint(value); valid {
				stat := parser.FileStatTupleDigest(0xC3, copilotStatPaths(path, workspace, prior.LinkFiles)...)
				if stat != 0 && prior.Stat == stat {
					c.transcripts[path] = prior
					return prior, nil
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return copilotTranscriptFingerprint{}, err
	}
	// Capture each file's stat tuple before reading it into a streaming digest
	// matching FileStatTupleDigest(0xC3, copilotStatPaths(path, workspace, linkFiles)...),
	// then verify once after all reads complete so no third unvalidated stat pass
	// can pair newer metadata with older hashed bytes.
	beforeDigest := parser.NewFileStatTupleHasher(0xC3)
	beforeDigest.AddPath(path)
	if workspace != "" {
		beforeDigest.AddPath(workspace)
	}
	h := sha256.New()
	started, sessionID, firstLink, firstLinkSessionID, err := c.hashTranscriptSegment(ctx, path, info.Size(), h)
	if err != nil {
		delete(c.transcripts, path)
		return copilotTranscriptFingerprint{}, err
	}

	expectedSessionID := parser.FirstNonEmptyJSONLString(sessionID, firstLinkSessionID)
	var linkFiles []string
	var existingPreds []string
	hadPredReadErr := false
	if filepath.Base(path) == "events.jsonl" && firstLink != "" {
		visited := map[string]bool{filepath.Clean(path): true}
		prevName := firstLink
		for prevName != "" && len(linkFiles)+1 < maxCopilotJournalChain {
			prevPath, ok := resolveCopilotJournalLink(path, prevName)
			if !ok {
				break
			}
			cleanPrev := filepath.Clean(prevPath)
			if visited[cleanPrev] {
				break
			}
			visited[cleanPrev] = true
			linkFiles = append(linkFiles, prevName)
			// Record pre-check stat even for a missing predecessor so a file
			// arriving before the post-read verification invalidates the cache.
			beforeDigest.AddPath(prevPath)
			prevInfo, err := os.Lstat(prevPath)
			if err != nil || !prevInfo.Mode().IsRegular() {
				if err != nil && !os.IsNotExist(err) {
					hadPredReadErr = true
				}
				break
			}
			segHash := sha256.New()
			segStarted, segSessionID, nextLink, nextLinkSessionID, err := c.hashTranscriptSegment(ctx, prevPath, prevInfo.Size(), segHash)
			if err != nil {
				if ctx.Err() != nil {
					delete(c.transcripts, path)
					return copilotTranscriptFingerprint{}, err
				}
				// Unreadable older predecessor: keep linkFiles tracking
				// prevName so permission recovery invalidates the stat tuple,
				// mark hadPredReadErr so the failure is never cached as
				// verified (ensuring recovery even with unchanged metadata),
				// and stop walking as incomplete history instead of failing.
				hadPredReadErr = true
				fmt.Fprintf(h, "\x00journal-unreadable:%s\x00", prevName)
				break
			}
			if !copilotJournalSessionIDMatches(expectedSessionID, segSessionID) ||
				!copilotJournalSessionIDMatches(expectedSessionID, nextLinkSessionID) {
				break
			}
			if expectedSessionID == "" {
				expectedSessionID = parser.FirstNonEmptyJSONLString(segSessionID, nextLinkSessionID)
			}
			fmt.Fprintf(h, "\x00journal:%s\x00", prevName)
			h.Write(segHash.Sum(nil))
			if !segStarted.IsZero() && (started.IsZero() || segStarted.Before(started)) {
				started = segStarted
			}
			if segSessionID != "" {
				sessionID = segSessionID
			}
			existingPreds = append(existingPreds, prevPath)
			prevName = nextLink
		}
	}

	if sessionID == "" {
		sessionID = sessionIDFromPath(path)
	}
	if workspace != "" {
		data, err := os.ReadFile(workspace)
		if err != nil && !os.IsNotExist(err) {
			return copilotTranscriptFingerprint{}, err
		}
		fmt.Fprintf(h, "\x00workspace:%d\x00", len(data))
		h.Write(data)
	}
	var stat uint64
	if !hadPredReadErr {
		if want := beforeDigest.Sum64(); want != 0 {
			if got := parser.FileStatTupleDigest(0xC3, copilotStatPaths(path, workspace, linkFiles)...); got == want {
				stat = want
			}
		}
	}
	size, mtime := copilotCompositeFileStat(path, info, existingPreds)
	result := copilotTranscriptFingerprint{
		Stat: stat, Size: size, Mtime: mtime,
		Hash: hex.EncodeToString(h.Sum(nil)), SessionID: sessionID,
		UsesStore: !started.Before(copilotUsageBasedPricingStartedAt) ||
			(started.IsZero() && (len(linkFiles) > 0 || hadPredReadErr)),
		LinkFiles: linkFiles,
	}
	if stat != 0 {
		c.transcripts[path] = result
	} else {
		delete(c.transcripts, path)
	}
	return result, nil
}

func (c *copilotSourceCache) hashTranscriptSegment(
	ctx context.Context, path string, statSize int64, h hash.Hash,
) (started time.Time, sessionID, prevLink, prevLinkSessionID string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return time.Time{}, "", "", "", err
	}
	defer file.Close()
	c.transcriptBytes += statSize
	copilotTranscriptBytesRead.Add(statSize)
	counted := &parser.CountingReader{R: file}
	defer func() { parser.RecordContentRead(ctx, counted.N) }()
	lr := parser.NewLineReaderContext(ctx, io.TeeReader(counted, h), parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		if err := ctx.Err(); err != nil {
			return time.Time{}, "", "", "", err
		}
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}
		parsed := gjson.Parse(line)
		typeRes := parsed.Get("type")
		if !parsed.IsObject() || typeRes.Type != gjson.String || typeRes.Str == "" {
			continue
		}
		kind := typeRes.Str
		if kind == copilotEventJournalLink {
			if prevLink == "" {
				if prev := parsed.Get("data.previousFile").Str; validCopilotJournalFilename(prev) {
					prevLink = prev
					prevLinkSessionID = parsed.Get("data.sessionId").Str
				}
			}
			continue
		}
		if ts := parser.ParseTimestamp(parsed.Get("timestamp").Str); !ts.IsZero() && (started.IsZero() || ts.Before(started)) {
			started = ts
		}
		if kind == copilotEventSessionStart {
			if id := parsed.Get("data.sessionId").Str; id != "" {
				sessionID = id
			}
		}
	}
	if err := lr.Err(); err != nil {
		return time.Time{}, "", "", "", err
	}
	return started, sessionID, prevLink, prevLinkSessionID, nil
}

func (c *copilotSourceCache) usageHash(ctx context.Context, path, sessionID string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, valid := parser.StatSQLiteContainerState(path)
	if !valid {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			delete(c.stores, path)
			return "", nil
		}
	}
	prior, exists := c.stores[path]
	full := !exists ||
		state.DBInode != prior.state.DBInode || state.DBDevice != prior.state.DBDevice
	if valid && exists && state == prior.state && !full {
		return prior.members[sessionID].hash, nil
	}
	store, err := parser.OpenSQLite(path, parser.SqliteReadOptions{BusyTimeoutMS: parser.LiveStoreBusyTimeoutMS})
	if err != nil {
		return "", err
	}
	defer store.Close()
	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	ownerColumn, err := copilotStoreUsageOwnerColumn(ctx, tx.QueryRowContext)
	if err != nil {
		return "", fmt.Errorf("checking copilot usage schema: %w", err)
	}
	// Missing or incomplete usage schemas are valid empty results. Cache them
	// with this SQLite state and check again only after the store changes.
	members := make(map[string]copilotStoreMember)
	if ownerColumn != "" && (full || !valid) {
		members, err = c.readUsageHashes(ctx, tx, ownerColumn, "", nil)
	} else if ownerColumn != "" {
		// sessions is small metadata. The producer's (session_id, id) index makes
		// each MAX lookup bounded; do not aggregate every usage row on a WAL event.
		var rows *sql.Rows
		rows, err = tx.QueryContext(ctx, `SELECT id,
   COALESCE((SELECT MAX(id) FROM assistant_usage_events WHERE session_id = sessions.id), 0)
   FROM sessions`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id string
				var lastID int64
				if err = rows.Scan(&id, &lastID); err != nil {
					break
				}
				if lastID != 0 {
					members[id] = copilotStoreMember{lastID: lastID}
				}
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
		}
		if err == nil {
			for id, member := range members {
				if old, ok := prior.members[id]; ok && old.lastID == member.lastID {
					members[id] = old
					continue
				}
				var changed map[string]copilotStoreMember
				changed, err = c.readUsageHashes(ctx, tx, ownerColumn, "WHERE session_id = ?", []any{id})
				if err != nil {
					break
				}
				members[id] = changed[id]
			}
		}
	}
	if err != nil {
		return "", fmt.Errorf("fingerprinting copilot usage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	// A failed or unreadable state is never trusted for an idle skip.
	if valid {
		c.stores[path] = copilotStoreFingerprint{state, members}
	}
	return members[sessionID].hash, nil
}

func (c *copilotSourceCache) readUsageHashes(ctx context.Context, tx *sql.Tx, ownerColumn, where string, args []any) (map[string]copilotStoreMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT session_id, id, model,
  COALESCE(input_tokens,0), COALESCE(output_tokens,0), COALESCE(cache_read_tokens,0),
  COALESCE(cache_write_tokens,0), COALESCE(reasoning_tokens,0), created_at, `+ownerColumn+`
  FROM assistant_usage_events `+where+` ORDER BY session_id, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]copilotStoreMember)
	var current string
	var h hash.Hash
	var lastID int64
	finish := func() {
		if h != nil {
			result[current] = copilotStoreMember{lastID, hex.EncodeToString(h.Sum(nil))}
		}
	}
	for rows.Next() {
		var id int64
		var sessionID, model, timestamp, agentID string
		var input, output, read, write, reasoning, nanoAIU int64
		if err := rows.Scan(&sessionID, &id, &model, &input, &output, &read, &write, &reasoning, &timestamp, &agentID, &nanoAIU); err != nil {
			return nil, err
		}
		c.usageRows++
		if h == nil || sessionID != current {
			finish()
			current = sessionID
			h = sha256.New()
		}
		lastID = id
		fmt.Fprintf(h, "%d:%q:%d:%d:%d:%d:%d:%q\n", id, model, input, output, read, write, reasoning, timestamp)
		if agentID != "" {
			fmt.Fprintf(h, "agent_id:%q:%d\n", agentID, nanoAIU)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	finish()
	return result, nil
}

// Prune transcript hash entries during authoritative discovery, not on each
// store event. Deleted transcripts must not accumulate in the factory cache.
func (c *copilotSourceCache) pruneTranscripts(root string, seen map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for path := range c.transcripts {
		if copilotRootForEventsPath(path) == filepath.Clean(root) && !seen[path] {
			delete(c.transcripts, path)
		}
	}
}
