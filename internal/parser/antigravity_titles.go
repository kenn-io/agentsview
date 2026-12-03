package parser

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/stringutil"
)

// AntigravitySummariesDBName is the per-root store where Antigravity keeps
// conversation titles, apart from each conversation's transcript.
const AntigravitySummariesDBName = "conversation_summaries.db"

// T3CodeStateDBName is the T3 Code state database that stores thread titles
// for provider sessions launched under a T3 Code userdata directory.
const T3CodeStateDBName = "statev2.sqlite"

// maxAntigravityAnnotationBytes caps how much of an annotations/<uuid>.pbtxt
// sidecar is read when extracting a title. Real files are a few dozen bytes.
const maxAntigravityAnnotationBytes = 64 << 10

// T3CodeTitleCacheMinRefreshInterval bounds how often a continuously-written
// T3 Code statev2.sqlite WAL is re-queried during normal sync passes.
const T3CodeTitleCacheMinRefreshInterval = 30 * time.Second

const antigravityTitleQuery = "SELECT conversation_id, title FROM conversation_summaries"

// AntigravityAnnotationsState captures lightweight change markers for a root's
// annotations directory so unchanged roots skip rescanning every .pbtxt file.
type AntigravityAnnotationsState struct {
	Exists   bool
	MtimeSec int64
	MtimeNS  int64
}

// StatAntigravityAnnotationsState returns the directory stat markers for
// <root>/annotations.
func StatAntigravityAnnotationsState(root string) AntigravityAnnotationsState {
	info, err := os.Stat(filepath.Join(root, "annotations"))
	if err != nil || !info.IsDir() {
		return AntigravityAnnotationsState{}
	}
	mt := info.ModTime()
	return AntigravityAnnotationsState{
		Exists:   true,
		MtimeSec: mt.Unix(),
		MtimeNS:  int64(mt.Nanosecond()),
	}
}

// Matching markers can hide writes, so cached titles expire.
func AntigravityStoreTitles(ctx context.Context, path string) (map[string]string, SQLiteContainerState, error) {
	return sqliteStoreTitles(ctx, path, "conversation_summaries", "conversation_id", antigravityTitleQuery)
}

// AntigravityResolvedTitles resolves conversation titles for one Antigravity
// root with precedence:
//  1. conversation_summaries.db non-empty title,
//  2. annotations/<uuid>.pbtxt title,
//  3. T3 Code <stateDir>/statev2.sqlite thread title (antigravity-cli under a
//     T3 Code provider container only).
//
// An unreadable primary store returns err so callers preserve archived titles.
// An unreadable fallback store is reported in fallbackErr and suppresses blank
// clears so a transient fallback error never wipes a previously imported title.
func AntigravityResolvedTitles(
	ctx context.Context, agent AgentType, storePath string,
) (titles map[string]string, state SQLiteContainerState, fallbackErr, err error) {
	storeTitles, state, err := AntigravityStoreTitles(ctx, storePath)
	if err != nil {
		return nil, state, nil, err
	}
	if len(storeTitles) > 0 {
		titles = make(map[string]string, len(storeTitles))
		maps.Copy(titles, storeTitles)
	}
	root := filepath.Dir(storePath)
	annTitles, annErr := readAntigravityAnnotationTitles(root)
	if annErr != nil {
		fallbackErr = errors.Join(fallbackErr, annErr)
	} else {
		titles = mergeFallbackTitles(titles, annTitles)
	}
	if agent == AgentAntigravityCLI {
		if t3Path, ok := T3CodeStateDBForAntigravityCLIRoot(root); ok {
			t3Titles, _, t3Err := T3CodeAntigravityTitles(ctx, t3Path)
			if t3Err != nil {
				fallbackErr = errors.Join(fallbackErr, t3Err)
			} else {
				titles = mergeFallbackTitles(titles, t3Titles)
			}
		}
	}
	if fallbackErr != nil && len(titles) > 0 {
		for id, title := range titles {
			if title == "" {
				delete(titles, id)
			}
		}
	}
	return titles, state, fallbackErr, nil
}

func mergeFallbackTitles(dst, fallback map[string]string) map[string]string {
	if len(fallback) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]string, len(fallback))
	}
	for id, title := range fallback {
		if title != "" && dst[id] == "" {
			dst[id] = title
		}
	}
	return dst
}

// AntigravitySessionRoot returns the Antigravity root that owns a stored
// conversation database or brain transcript path, even after it was deleted.
func AntigravitySessionRoot(path string) (string, bool) {
	path = filepath.Clean(path)
	if root, _, ok := antigravityBrainTranscriptConversation(path); ok {
		return root, true
	}
	root := filepath.Dir(filepath.Dir(path))
	if _, _, ok := antigravityConversationDBForPath(root, path); ok {
		return root, true
	}
	return "", false
}

// AntigravityCLISessionRoot returns the Antigravity CLI root that owns a
// stored conversation path, even after it was deleted.
func AntigravityCLISessionRoot(path string) (string, bool) {
	path = filepath.Clean(path)
	root := filepath.Dir(filepath.Dir(path))
	if _, ok := antigravityCLISessionIDForPath(root, path); ok {
		return root, true
	}
	return "", false
}

// AntigravityCLITitleStoreOwner reports whether store is the
// conversation_summaries.db of root or of an instance beneath root.
func AntigravityCLITitleStoreOwner(root, store string) bool {
	cleanRoot := filepath.Clean(root)
	cleanStore := filepath.Clean(store)
	if filepath.Base(cleanStore) != AntigravitySummariesDBName {
		return false
	}
	if samePath(filepath.Dir(cleanStore), cleanRoot) {
		return true
	}
	instanceRoot, ok := antigravityCLIContainerSpec.InstanceRootForPath(cleanRoot, cleanStore)
	return ok && samePath(filepath.Dir(cleanStore), instanceRoot)
}

// AntigravityAnnotationTitleStore maps an annotations/<uuid>.pbtxt path beneath
// configuredRoot to the owning root's conversation_summaries.db path used as
// the native-title cache key.
func AntigravityAnnotationTitleStore(agent AgentType, configuredRoot, path string) (string, bool) {
	cleanPath := filepath.Clean(path)
	annDir := filepath.Dir(cleanPath)
	if filepath.Base(annDir) != "annotations" {
		return "", false
	}
	leafRoot := filepath.Dir(annDir)
	if _, ok := antigravityAnnotationID(leafRoot, cleanPath); !ok {
		return "", false
	}
	store := filepath.Join(leafRoot, AntigravitySummariesDBName)
	switch agent {
	case AgentAntigravity:
		if samePath(leafRoot, filepath.Clean(configuredRoot)) {
			return store, true
		}
	case AgentAntigravityCLI:
		if AntigravityCLITitleStoreOwner(configuredRoot, store) {
			return store, true
		}
	}
	return "", false
}

// T3CodeStateDBForAntigravityCLIRoot returns the sibling T3 Code
// statev2.sqlite path when root is a leaf Antigravity CLI root inside a T3
// Code provider container (<stateDir>/providers/antigravity/...).
func T3CodeStateDBForAntigravityCLIRoot(root string) (string, bool) {
	clean := filepath.Clean(root)
	parent := filepath.Dir(clean)
	if isKnownAntigravityCLIContainer(parent) {
		stateDir := filepath.Dir(filepath.Dir(parent))
		return filepath.Join(stateDir, T3CodeStateDBName), true
	}
	if slices.Contains(antigravityCLIContainerSpec.AppDataDirs, filepath.Base(clean)) {
		container := filepath.Dir(parent)
		if isKnownAntigravityCLIContainer(container) {
			stateDir := filepath.Dir(filepath.Dir(container))
			return filepath.Join(stateDir, T3CodeStateDBName), true
		}
	}
	return "", false
}

// applyAntigravityTitle sets the session's title from its root's summary store,
// falling back to annotations/<uuid>.pbtxt and (for T3 Code Antigravity CLI
// profiles) T3 Code's statev2.sqlite. An unreadable store or missing entry
// leaves no title signal, so the stored name survives the write.
func applyAntigravityTitle(ctx context.Context, sess *ParsedSession, root, id string) {
	titles, _, err := AntigravityStoreTitles(ctx, filepath.Join(root, AntigravitySummariesDBName))
	if err != nil {
		return
	}
	summaryTitle, hasSummary := titles[id]
	if summaryTitle != "" {
		sess.SessionName = summaryTitle
		sess.SessionNamePresent = true
		return
	}
	annTitle, annOK, annErr := readAntigravityAnnotationTitle(
		filepath.Join(root, "annotations", id+".pbtxt"),
	)
	if annErr != nil {
		return
	}
	if annOK {
		sess.SessionName = annTitle
		sess.SessionNamePresent = true
		return
	}
	if sess.Agent == AgentAntigravityCLI {
		if t3Path, ok := T3CodeStateDBForAntigravityCLIRoot(root); ok {
			t3Title, t3Err := t3CodeAntigravityTitleForID(ctx, t3Path, id)
			if t3Err != nil {
				return
			}
			if t3Title != "" {
				sess.SessionName = t3Title
				sess.SessionNamePresent = true
				return
			}
		}
	}
	if hasSummary {
		sess.SessionName = ""
		sess.SessionNamePresent = true
	}
}

// PreservesStoredSessionName reports whether a parse carries no title signal
// for an agent whose titles live outside the transcript.
func PreservesStoredSessionName(sess ParsedSession) bool {
	return (sess.Agent == AgentCodex ||
		sess.Agent == AgentAntigravity ||
		sess.Agent == AgentAntigravityCLI ||
		sess.Agent == AgentQoder) && !sess.SessionNamePresent
}

func readAntigravityAnnotationTitles(root string) (map[string]string, error) {
	dir := filepath.Join(root, "annotations")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var titles map[string]string
	var readErrs error
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".pbtxt") {
			continue
		}
		id := strings.TrimSuffix(name, ".pbtxt")
		if !IsValidSessionID(id) {
			continue
		}
		title, ok, readErr := readAntigravityAnnotationTitle(filepath.Join(dir, name))
		if readErr != nil {
			readErrs = errors.Join(readErrs, readErr)
			continue
		}
		if !ok {
			continue
		}
		if titles == nil {
			titles = make(map[string]string)
		}
		titles[id] = title
	}
	return titles, readErrs
}

func readAntigravityAnnotationTitle(path string) (string, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAntigravityAnnotationBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(data) > maxAntigravityAnnotationBytes {
		return "", false, nil
	}
	title, ok := parseAntigravityAnnotationTitle(string(data))
	return title, ok, nil
}

// parseAntigravityAnnotationTitle extracts a top-level `title:"..."` string
// field from a protobuf text format annotation file.
func parseAntigravityAnnotationTitle(text string) (string, bool) {
	i := 0
	depth := 0
	n := len(text)
	for i < n {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' || c == ';':
			i++
		case c == '#':
			for i < n && text[i] != '\n' {
				i++
			}
		case c == '{' || c == '<':
			depth++
			i++
		case c == '}' || c == '>':
			if depth > 0 {
				depth--
			}
			i++
		case c == '"' || c == '\'':
			_, next, ok := parseProtoTextString(text, i)
			if !ok {
				return "", false
			}
			i = next
		case isProtoIdentStart(c):
			start := i
			for i < n && isProtoIdentChar(text[i]) {
				i++
			}
			ident := text[start:i]
			if depth != 0 || ident != "title" {
				continue
			}
			j := skipProtoTextSpace(text, i)
			if j >= n || text[j] != ':' {
				continue
			}
			j = skipProtoTextSpace(text, j+1)
			if j >= n || (text[j] != '"' && text[j] != '\'') {
				continue
			}
			var combined strings.Builder
			for j < n && (text[j] == '"' || text[j] == '\'') {
				part, next, ok := parseProtoTextString(text, j)
				if !ok {
					return "", false
				}
				combined.WriteString(part)
				j = skipProtoTextSpace(text, next)
			}
			cleaned := strings.TrimSpace(stringutil.SanitizeUTF8(combined.String()))
			if cleaned == "" {
				return "", false
			}
			return cleaned, true
		default:
			i++
		}
	}
	return "", false
}

func skipProtoTextSpace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		default:
			return i
		}
	}
	return i
}

func isProtoIdentStart(b byte) bool {
	return b == '_' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

func isProtoIdentChar(b byte) bool {
	return isProtoIdentStart(b) || b >= '0' && b <= '9'
}

// parseProtoTextString parses a single- or double-quoted protobuf text format
// string literal starting at s[start], returning the decoded value and the
// index immediately after the closing quote.
func parseProtoTextString(s string, start int) (string, int, bool) {
	if start >= len(s) {
		return "", start, false
	}
	quote := s[start]
	if quote != '"' && quote != '\'' {
		return "", start, false
	}
	var out []byte
	i := start + 1
	for i < len(s) {
		c := s[i]
		if c == quote {
			return string(out), i + 1, true
		}
		if c == '\n' || c == '\r' {
			return "", start, false
		}
		if c != '\\' {
			out = append(out, c)
			i++
			continue
		}
		i++
		if i >= len(s) {
			return "", start, false
		}
		switch esc := s[i]; esc {
		case 'a':
			out = append(out, '\a')
			i++
		case 'b':
			out = append(out, '\b')
			i++
		case 'f':
			out = append(out, '\f')
			i++
		case 'n':
			out = append(out, '\n')
			i++
		case 'r':
			out = append(out, '\r')
			i++
		case 't':
			out = append(out, '\t')
			i++
		case 'v':
			out = append(out, '\v')
			i++
		case '\\', '\'', '"', '?':
			out = append(out, esc)
			i++
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(esc - '0')
			i++
			for digits := 1; digits < 3 && i < len(s) && s[i] >= '0' && s[i] <= '7'; digits++ {
				val = val*8 + int(s[i]-'0')
				i++
			}
			out = append(out, byte(val))
		case 'x', 'X':
			i++
			hexStart := i
			for digits := 0; digits < 2 && i < len(s) && isHexDigit(s[i]); digits++ {
				i++
			}
			if i == hexStart {
				return "", start, false
			}
			v, err := strconv.ParseUint(s[hexStart:i], 16, 8)
			if err != nil {
				return "", start, false
			}
			out = append(out, byte(v))
		case 'u':
			if i+5 > len(s) {
				return "", start, false
			}
			v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
			if err != nil {
				return "", start, false
			}
			r := rune(v)
			i += 5
			if utf16.IsSurrogate(r) && i+6 <= len(s) && s[i] == '\\' && s[i+1] == 'u' {
				if low, err := strconv.ParseUint(s[i+2:i+6], 16, 32); err == nil {
					if combined := utf16.DecodeRune(r, rune(low)); combined != utf8.RuneError {
						r = combined
						i += 6
					}
				}
			}
			out = utf8.AppendRune(out, r)
		case 'U':
			if i+9 > len(s) {
				return "", start, false
			}
			v, err := strconv.ParseUint(s[i+1:i+9], 16, 32)
			if err != nil || v > utf8.MaxRune {
				return "", start, false
			}
			out = utf8.AppendRune(out, rune(v))
			i += 9
		default:
			return "", start, false
		}
	}
	return "", start, false
}

func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

var t3CodeTitleNow = time.Now

var t3CodeTitleCache = struct {
	sync.Mutex
	stores map[string]sqliteTitleSnapshot
}{stores: make(map[string]sqliteTitleSnapshot)}

// InvalidateT3CodeTitles expires cached reads of T3 Code's statev2.sqlite.
// Passing an empty path expires all cached entries.
func InvalidateT3CodeTitles(path string) {
	t3CodeTitleCache.Lock()
	defer t3CodeTitleCache.Unlock()
	if path == "" {
		for k, prior := range t3CodeTitleCache.stores {
			prior.readAt = time.Time{}
			t3CodeTitleCache.stores[k] = prior
		}
		return
	}
	if prior, cached := t3CodeTitleCache.stores[path]; cached {
		prior.readAt = time.Time{}
		t3CodeTitleCache.stores[path] = prior
	}
}

// T3CodeAntigravityTitles reads Antigravity thread titles from a T3 Code
// statev2.sqlite database. Cached results are reused while the container state
// matches (up to SQLiteContainerDigestVerifyInterval) and during a short
// cooldown window even when the WAL advances, because T3 Code writes unrelated
// orchestration events to statev2.sqlite-wal continuously.
func T3CodeAntigravityTitles(ctx context.Context, path string) (map[string]string, SQLiteContainerState, error) {
	return t3CodeAntigravityTitles(ctx, path, "")
}

func t3CodeAntigravityTitleForID(ctx context.Context, path, id string) (string, error) {
	titles, _, err := t3CodeAntigravityTitles(ctx, path, id)
	if err != nil {
		return "", err
	}
	return titles[id], nil
}

func t3CodeAntigravityTitles(
	ctx context.Context, path, missRefreshID string,
) (map[string]string, SQLiteContainerState, error) {
	state, ok := StatSQLiteContainerState(path)
	t3CodeTitleCache.Lock()
	defer t3CodeTitleCache.Unlock()
	now := t3CodeTitleNow()
	prior, cached := t3CodeTitleCache.stores[path]
	if ok && cached && !prior.readAt.IsZero() {
		if prior.state == state && now.Sub(prior.readAt) < SQLiteContainerDigestVerifyInterval {
			return prior.titles, prior.state, prior.err
		}
		// When the WAL moved, reuse a recent clean read unless a parse lookup
		// specifically missed an ID that may have been created since the read.
		if prior.err == nil && now.Sub(prior.readAt) < T3CodeTitleCacheMinRefreshInterval {
			if missRefreshID == "" || prior.titles[missRefreshID] != "" {
				return prior.titles, prior.state, nil
			}
		}
	}
	titles, err := readT3CodeAntigravityTitles(ctx, path)
	if ctx.Err() != nil {
		return nil, state, ctx.Err()
	}
	if ok {
		if _, cached := t3CodeTitleCache.stores[path]; !cached && len(t3CodeTitleCache.stores) >= 16 {
			clear(t3CodeTitleCache.stores)
		}
		t3CodeTitleCache.stores[path] = sqliteTitleSnapshot{
			state: state, titles: titles, err: err, readAt: now,
		}
	} else {
		delete(t3CodeTitleCache.stores, path)
	}
	return titles, state, err
}

func readT3CodeAntigravityTitles(ctx context.Context, path string) (map[string]string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	observeSharedContainerScan(ctx)
	db, err := openSQLiteReadOnly(path, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var (
		hasThreadsTable, hasProviderThreadsTable                                        bool
		hasThreadID, hasTitle, hasDeletedAt                                             bool
		hasPTThreadID, hasPTProviderThreadID, hasPTDriver, hasPTUpdatedAt, hasPTPayload bool
	)
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'orchestration_v2_projection_threads'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'orchestration_v2_projection_provider_threads'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_threads') WHERE name = 'thread_id'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_threads') WHERE name = 'title'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_threads') WHERE name = 'deleted_at'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_provider_threads') WHERE name = 'thread_id'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_provider_threads') WHERE name = 'provider_thread_id'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_provider_threads') WHERE name = 'driver'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_provider_threads') WHERE name = 'updated_at'),
		EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_provider_threads') WHERE name = 'payload_json')`,
	).Scan(
		&hasThreadsTable, &hasProviderThreadsTable,
		&hasThreadID, &hasTitle, &hasDeletedAt,
		&hasPTThreadID, &hasPTProviderThreadID, &hasPTDriver, &hasPTUpdatedAt, &hasPTPayload,
	); err != nil {
		return nil, err
	}
	if !hasThreadsTable || !hasProviderThreadsTable ||
		!hasThreadID || !hasTitle ||
		!hasPTThreadID || !hasPTProviderThreadID || !hasPTDriver || !hasPTUpdatedAt || !hasPTPayload {
		return nil, nil
	}
	orderBy := "pt.updated_at ASC, pt.provider_thread_id ASC"
	if hasDeletedAt {
		orderBy = "(t.deleted_at IS NOT NULL) DESC, " + orderBy
	}
	rows, err := db.QueryContext(ctx, `SELECT
		json_extract(pt.payload_json, '$.nativeThreadRef.nativeId'),
		t.title
	FROM orchestration_v2_projection_provider_threads pt
	JOIN orchestration_v2_projection_threads t ON t.thread_id = pt.thread_id
	WHERE pt.driver = 'antigravity'
		AND json_valid(pt.payload_json)
		AND json_extract(pt.payload_json, '$.nativeThreadRef.nativeId') IS NOT NULL
	ORDER BY `+orderBy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := make(map[string]string)
	for rows.Next() {
		var id, title sql.NullString
		if err := rows.Scan(&id, &title); err != nil {
			return nil, err
		}
		if !id.Valid || !title.Valid {
			continue
		}
		cleanID := strings.TrimSpace(id.String)
		if !IsValidSessionID(cleanID) {
			continue
		}
		cleanTitle := strings.TrimSpace(stringutil.SanitizeUTF8(title.String))
		if cleanTitle == "" {
			continue
		}
		titles[cleanID] = cleanTitle
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return titles, nil
}
