package opencode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// Upgrades retain v1 tables and copy one complete session at a time. Prefer
// session_v2 only for IDs already copied; legacy-only IDs remain discoverable.
func openCodeSessionTablesCached(ctx context.Context, db *sql.DB, dbPath string) ([]string, bool, bool, error) {
	state, cacheable := parser.StatSQLiteContainerState(dbPath)
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if cacheable && hit && entry.state == state && entry.sessionTables != nil {
		return entry.sessionTables, entry.hasTimeIdle, entry.hasMigrationState, nil
	}
	var tables []string
	for _, table := range []string{"session_v2", "session"} {
		has, err := openCodeTableHasColumn(ctx, db, table, "id")
		if err != nil {
			return nil, false, false, err
		}
		if has {
			tables = append(tables, table)
		}
	}
	idle, err := openCodeTableHasColumn(ctx, db, "session_v2", "time_idle")
	if err != nil {
		return nil, false, false, err
	}
	migration, err := openCodeTableHasColumn(ctx, db, "kv", "value")
	if err != nil {
		return nil, false, false, err
	}
	if len(tables) == 0 {
		tables = []string{"session"}
	}
	if cacheable {
		openCodeSessionSchemaCacheMu.Lock()
		previous := openCodeSessionSchemaCache[dbPath]
		if previous.state != state {
			previous = openCodeSessionSchemaCacheEntry{state: state}
		}
		previous.sessionTables, previous.hasTimeIdle, previous.hasMigrationState = tables, idle, migration
		openCodeSessionSchemaCache[dbPath] = previous
		openCodeSessionSchemaCacheMu.Unlock()
	}
	return tables, idle, migration, nil
}

func openCodeSessionTableCached(ctx context.Context, db *sql.DB, dbPath, sessionID string) (string, error) {
	tables, _, _, err := openCodeSessionTablesCached(ctx, db, dbPath)
	if err != nil {
		return "", err
	}
	if len(tables) == 2 {
		var found bool
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM session_v2 WHERE id = ?)", sessionID).Scan(&found); err != nil {
			return "", err
		}
		if !found {
			return "session", nil
		}
	}
	return tables[0], nil
}

// Fold terminal activity into the metadata watermark as well as EndedAt. The
// beta deliberately leaves time_updated unchanged when execution becomes idle.
func openCodeSessionFrom(table string, idle, migration bool) string {
	if table == "session" && migration {
		// Migration walks IDs descending and commits its cursor with each copy.
		// Retained v1 rows at/above it are backups, even after a v2 deletion.
		return `(SELECT * FROM session WHERE NOT EXISTS (
 SELECT 1 FROM kv WHERE key = 'migration.v1-v2' AND (
 json_extract(value, '$.phase') = 'completed' OR
 (json_extract(value, '$.phase') = 'sessions' AND session.id >= json_extract(value, '$.cursor')))))`
	}
	if table != "session_v2" || !idle {
		return table
	}
	return `(SELECT id, project_id, parent_id, title, directory, time_created,
  MAX(time_updated, COALESCE(time_idle, 0)) time_updated FROM session_v2)`
}

func openCodeSessionFromCached(ctx context.Context, db *sql.DB, dbPath, table string) (string, error) {
	_, idle, migration, err := openCodeSessionTablesCached(ctx, db, dbPath)
	return openCodeSessionFrom(table, idle, migration), err
}

const openCodeV2BaseCountsExpr = `s.time_updated, 0, 0, 0, '|' || COALESCE(pr.worktree, ''), ''`

type openCodeProjectionFormat uint8

const (
	openCodeProjectionAbsent openCodeProjectionFormat = iota
	openCodeProjectionChronological
	openCodeProjectionSequenced
)

// OpenCode v2 stores complete message states, updated in place. Released Kilo
// databases order them by creation time and ID; newer schemas add event seq.
func openCodeProjectionFormatCached(ctx context.Context, db *sql.DB, dbPath string) (openCodeProjectionFormat, error) {
	state, cacheable := parser.StatSQLiteContainerState(dbPath)
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if cacheable && hit && entry.state == state && entry.v2Once {
		return entry.projectionFormat, nil
	}
	has, err := openCodeTableHasColumn(ctx, db, "session_message", "data")
	if err != nil {
		return openCodeProjectionAbsent, err
	}
	format := openCodeProjectionAbsent
	if has {
		format = openCodeProjectionChronological
		seq, err := openCodeTableHasColumn(ctx, db, "session_message", "seq")
		if err != nil {
			return openCodeProjectionAbsent, err
		}
		if seq {
			format = openCodeProjectionSequenced
		}
	}
	if !cacheable {
		return format, nil
	}
	openCodeSessionSchemaCacheMu.Lock()
	previous := openCodeSessionSchemaCache[dbPath]
	if previous.state != state {
		previous = openCodeSessionSchemaCacheEntry{state: state}
	}
	previous.projectionFormat, previous.v2Once = format, true
	openCodeSessionSchemaCache[dbPath] = previous
	openCodeSessionSchemaCacheMu.Unlock()
	return format, nil
}

// OpenCode 2.4 adds session_part: each assistant content item is its own row,
// and the message's inline content is left empty.
func openCodePartRowsCached(ctx context.Context, db *sql.DB, dbPath string) (bool, error) {
	state, cacheable := parser.StatSQLiteContainerState(dbPath)
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if cacheable && hit && entry.state == state && entry.partRowsOnce {
		return entry.hasPartRows, nil
	}
	has, err := openCodeTableHasColumn(ctx, db, "session_part", "data")
	if err != nil || !cacheable {
		return has, err
	}
	openCodeSessionSchemaCacheMu.Lock()
	previous := openCodeSessionSchemaCache[dbPath]
	if previous.state != state {
		previous = openCodeSessionSchemaCacheEntry{state: state}
	}
	previous.hasPartRows, previous.partRowsOnce = has, true
	openCodeSessionSchemaCache[dbPath] = previous
	openCodeSessionSchemaCacheMu.Unlock()
	return has, nil
}

// openCodeHasLegacyTablesCached reports whether the SQLite database still
// contains the v1 message and part tables alongside session_v2. Fresh OpenCode
// 2 databases omit both tables; upgraded databases keep them as backups.
func openCodeHasLegacyTablesCached(ctx context.Context, db *sql.DB, dbPath string) (bool, error) {
	state, cacheable := parser.StatSQLiteContainerState(dbPath)
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if cacheable && hit && entry.state == state && entry.legacyTablesOnce {
		return entry.hasLegacyTables, nil
	}
	hasMessages, err := openCodeTableHasColumn(ctx, db, "message", "id")
	if err != nil {
		return false, err
	}
	hasParts := false
	if hasMessages {
		hasParts, err = openCodeTableHasColumn(ctx, db, "part", "message_id")
		if err != nil {
			return false, err
		}
	}
	has := hasMessages && hasParts
	if !cacheable {
		return has, nil
	}
	openCodeSessionSchemaCacheMu.Lock()
	previous := openCodeSessionSchemaCache[dbPath]
	if previous.state != state {
		previous = openCodeSessionSchemaCacheEntry{state: state}
	}
	previous.hasLegacyTables, previous.legacyTablesOnce = has, true
	openCodeSessionSchemaCache[dbPath] = previous
	openCodeSessionSchemaCacheMu.Unlock()
	return has, nil
}

const (
	// SourceVersionV2 marks a session parsed solely from OpenCode v2
	// session_message tables (no legacy v1 rows contributed).
	SourceVersionV2 = "opencode-v2"
	// SourceVersionV2V1Prefix marks a session whose v1 rows were preserved
	// alongside OpenCode v2 tables. An optional ":<unix_ms>" suffix records
	// the timestamp of the last preserved v1 message so subsequent v2 syncs
	// can distinguish post-upgrade v2 reverts from migration-dropped v1 rows.
	SourceVersionV2V1Prefix = "opencode-v2+v1"
)

// SourceVersionV2WithV1 formats the provenance tag for an upgraded OpenCode
// session that retains v1 history up through v1MaxMs, along with the v1
// message and user-message counts so usage-only archives keep exact counts
// across repeated syncs and post-upgrade reverts.
func SourceVersionV2WithV1(v1MaxMs int64, v1Messages, v1Users int) string {
	if v1MaxMs > 0 {
		return fmt.Sprintf("%s:%d:%d:%d", SourceVersionV2V1Prefix, v1MaxMs, v1Messages, v1Users)
	}
	return SourceVersionV2V1Prefix
}

// ParseSourceVersionV2WithV1 parses a v2+v1 provenance tag and returns its
// recorded v1 timestamp watermark in Unix milliseconds and optional v1 message
// and user-message counts.
func ParseSourceVersionV2WithV1(sourceVersion string) (v1MaxMs int64, v1Messages, v1Users int, hasCounts, ok bool) {
	if sourceVersion == SourceVersionV2V1Prefix {
		return 0, 0, 0, false, true
	}
	rest, matched := strings.CutPrefix(sourceVersion, SourceVersionV2V1Prefix+":")
	if !matched {
		return 0, 0, 0, false, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 1 && len(parts) != 3 {
		return 0, 0, 0, false, false
	}
	ms, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || ms < 0 {
		return 0, 0, 0, false, false
	}
	if len(parts) == 1 {
		return ms, 0, 0, false, true
	}
	msgs, err := strconv.Atoi(parts[1])
	if err != nil || msgs < 0 {
		return 0, 0, 0, false, false
	}
	users, err := strconv.Atoi(parts[2])
	if err != nil || users < 0 {
		return 0, 0, 0, false, false
	}
	return ms, msgs, users, true, true
}

func openCodeV1IsNonNegativeInt(r gjson.Result) bool {
	if r.Type != gjson.Number {
		return false
	}
	f := r.Float()
	return !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && math.Trunc(f) == f
}

func openCodeV1IsStringRecord(r gjson.Result) bool {
	if !r.IsObject() {
		return false
	}
	valid := true
	r.ForEach(func(_, v gjson.Result) bool {
		if v.Type != gjson.String {
			valid = false
			return false
		}
		return true
	})
	return valid
}

func openCodeV1AssistantErrorValid(errField gjson.Result) bool {
	if !errField.IsObject() {
		return false
	}
	name := errField.Get("name")
	data := errField.Get("data")
	if name.Type != gjson.String || !data.IsObject() {
		return false
	}
	switch name.Str {
	case "MessageOutputLengthError":
		return true
	case "ProviderAuthError":
		return data.Get("providerID").Type == gjson.String &&
			data.Get("message").Type == gjson.String
	case "UnknownError":
		if data.Get("message").Type != gjson.String {
			return false
		}
		if ref := data.Get("ref"); ref.Exists() && ref.Type != gjson.String {
			return false
		}
		return true
	case "MessageAbortedError", "ContentFilterError":
		return data.Get("message").Type == gjson.String
	case "ContextOverflowError":
		if data.Get("message").Type != gjson.String {
			return false
		}
		if body := data.Get("responseBody"); body.Exists() && body.Type != gjson.String {
			return false
		}
		return true
	case "StructuredOutputError":
		return data.Get("message").Type == gjson.String &&
			openCodeV1IsNonNegativeInt(data.Get("retries"))
	case "APIError":
		if data.Get("message").Type != gjson.String ||
			(data.Get("isRetryable").Type != gjson.True && data.Get("isRetryable").Type != gjson.False) {
			return false
		}
		if code := data.Get("statusCode"); code.Exists() && !openCodeV1IsNonNegativeInt(code) {
			return false
		}
		if headers := data.Get("responseHeaders"); headers.Exists() && !openCodeV1IsStringRecord(headers) {
			return false
		}
		if body := data.Get("responseBody"); body.Exists() && body.Type != gjson.String {
			return false
		}
		if meta := data.Get("metadata"); meta.Exists() && !openCodeV1IsStringRecord(meta) {
			return false
		}
		return true
	default:
		return false
	}
}

// openCodeV1IsBareStub reports whether a v1 message JSON carries only a role
// stub (no timestamp, model, tokens, path, cost, agent, or error fields). Real
// OpenCode v1 releases from v1.0.0 onward always write time.created and schema
// metadata; bare stubs exist only in minimal synthetic fixtures.
func openCodeV1IsBareStub(root gjson.Result) bool {
	for _, field := range []string{
		"time", "agent", "model", "modelID", "providerID",
		"mode", "path", "cost", "tokens", "error", "parentID",
	} {
		if root.Get(field).Exists() {
			return false
		}
	}
	return true
}

// openCodeV1MatchesStrictSchema reports whether row m satisfies the required
// fields of OpenCode's SessionV1.User / SessionV1.Assistant decoder in
// packages/schema/src/v1/session.ts. OpenCode's v1-to-v2 migration drops any
// message that fails this schema check ("invalid-message"), including older
// OpenCode 1.0.x sessions that omitted User.agent/User.model/Assistant.agent
// and rows with malformed error objects, so a row failing it is a migration
// omission rather than a committed v2 revert.
func openCodeV1MatchesStrictSchema(m openCodeMessageRow) bool {
	if !strings.HasPrefix(m.id, "msg") || !gjson.Valid(m.data) {
		return false
	}
	root := gjson.Parse(m.data)
	if !root.IsObject() {
		return false
	}
	created := root.Get("time.created")
	if !created.Exists() || created.Type != gjson.Number || created.Float() < 0 {
		return false
	}
	switch root.Get("role").Str {
	case "user":
		if root.Get("agent").Type != gjson.String {
			return false
		}
		if root.Get("model.providerID").Type != gjson.String ||
			root.Get("model.modelID").Type != gjson.String {
			return false
		}
		return true
	case "assistant":
		if !openCodeV1IsNonNegativeInt(created) {
			return false
		}
		if completed := root.Get("time.completed"); completed.Exists() &&
			!openCodeV1IsNonNegativeInt(completed) {
			return false
		}
		parentID := root.Get("parentID")
		if parentID.Type != gjson.String || !strings.HasPrefix(parentID.Str, "msg") {
			return false
		}
		for _, field := range []string{"modelID", "providerID", "mode", "agent", "path.cwd", "path.root"} {
			if root.Get(field).Type != gjson.String {
				return false
			}
		}
		for _, field := range []string{
			"cost",
			"tokens.input", "tokens.output", "tokens.reasoning",
			"tokens.cache.read", "tokens.cache.write",
		} {
			if root.Get(field).Type != gjson.Number {
				return false
			}
		}
		if errField := root.Get("error"); errField.Exists() {
			if !openCodeV1AssistantErrorValid(errField) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// openCodeV1KeepUnrevertedMessages trims v1 rows that OpenCode's v1-to-v2
// migration would have copied into session_message and that a committed v2
// revert (DELETE FROM session_message WHERE seq >= boundary.seq) subsequently
// removed. Rows that v1-migration always omits (subtask prompts and their
// paired task answers, paired compaction summaries, compactions without
// time.completed, and schema-invalid rows including OpenCode 1.0.x messages)
// as well as any row before the last surviving migrated v1 row are preserved.
func openCodeV1KeepUnrevertedMessages(
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
	projected []parser.ParsedMessage,
) []openCodeMessageRow {
	if len(msgs) == 0 {
		return nil
	}
	projectedIDs := make(map[string]struct{}, len(projected))
	for _, pm := range projected {
		if base := openCodeV2MessageBaseID(pm.SourceUUID); base != "" {
			projectedIDs[base] = struct{}{}
		}
	}

	// Identify v1 compaction pairs and subtask parents using the same pairing
	// rules as OpenCode's v1-migration.bun.ts.
	compactionCompleted := make(map[string]bool)
	compactionPaired := make(map[string]struct{})
	subtaskUserIDs := make(map[string]struct{})
	for _, m := range msgs {
		if !gjson.Valid(m.data) || gjson.Get(m.data, "role").Str != "user" {
			continue
		}
		var hasCompaction, hasSubtask bool
		for _, p := range parts[m.id] {
			switch extractOpenCodePartType(p.data) {
			case "compaction":
				hasCompaction = true
			case "subtask":
				hasSubtask = true
			}
		}
		if hasSubtask {
			subtaskUserIDs[m.id] = struct{}{}
		}
		if !hasCompaction {
			continue
		}
		for _, cand := range msgs {
			if !gjson.Valid(cand.data) {
				continue
			}
			if gjson.Get(cand.data, "role").Str == "assistant" &&
				gjson.Get(cand.data, "parentID").Str == m.id &&
				gjson.Get(cand.data, "summary").Type == gjson.True {
				compactionPaired[cand.id] = struct{}{}
				// OpenCode's v1-migration.bun.ts drops any compaction whose
				// paired summary has error set, lacks time.completed (even if
				// finish is present), or fails SessionV1 schema decoding.
				completed := gjson.Get(cand.data, "time.completed").Type == gjson.Number &&
					!gjson.Get(cand.data, "error").Exists() &&
					openCodeV1MatchesStrictSchema(cand)
				compactionCompleted[m.id] = completed
				break
			}
		}
	}

	expectedInV2 := make([]bool, len(msgs))
	lastPresentIdx := -1
	for i, m := range msgs {
		if _, ok := projectedIDs[m.id]; ok {
			lastPresentIdx = i
		}
		if !gjson.Valid(m.data) {
			continue
		}
		root := gjson.Parse(m.data)
		if !root.IsObject() {
			continue
		}
		if !openCodeV1IsBareStub(root) && !openCodeV1MatchesStrictSchema(m) {
			continue
		}
		switch root.Get("role").Str {
		case "user":
			var hasCompaction, hasSubtask, hasVisible bool
			for _, p := range parts[m.id] {
				switch extractOpenCodePartType(p.data) {
				case "compaction":
					hasCompaction = true
				case "subtask":
					hasSubtask = true
				case "text":
					if !gjson.Get(p.data, "ignored").Bool() {
						hasVisible = true
					}
				case "file", "agent":
					hasVisible = true
				}
			}
			if hasCompaction {
				expectedInV2[i] = compactionCompleted[m.id]
			} else if hasSubtask && !hasVisible {
				expectedInV2[i] = false
			} else {
				expectedInV2[i] = hasVisible
			}
		case "assistant":
			if _, paired := compactionPaired[m.id]; paired {
				expectedInV2[i] = false
				continue
			}
			parentID := gjson.Get(m.data, "parentID").Str
			if _, fromSubtask := subtaskUserIDs[parentID]; fromSubtask {
				hasTaskTool := false
				for _, p := range parts[m.id] {
					if extractOpenCodePartType(p.data) == "tool" &&
						gjson.Get(p.data, "tool").Str == "task" {
						hasTaskTool = true
						break
					}
				}
				if hasTaskTool {
					expectedInV2[i] = false
					continue
				}
			}
			expectedInV2[i] = true
		}
	}

	cutoff := len(msgs)
	for i := lastPresentIdx + 1; i < len(msgs); i++ {
		if expectedInV2[i] {
			cutoff = i
			break
		}
	}
	return msgs[:cutoff]
}

// openCodeV1MigratedIDs returns every session_message.id that OpenCode's
// v1-to-v2 migration can produce from msgs and parts: each original v1
// message.id (including user compaction triggers reused as v2 compaction IDs)
// plus the deterministic syntheticID emitted when a v1 user message carries
// both ordinary and synthetic parts.
func openCodeV1MigratedIDs(msgs []openCodeMessageRow, parts map[string][]openCodePartRow) map[string]struct{} {
	used := make(map[string]struct{}, len(msgs))
	for _, m := range msgs {
		used[m.id] = struct{}{}
	}
	for _, m := range msgs {
		if gjson.Get(m.data, "role").Str != "user" {
			continue
		}
		var hasCompaction, hasSubtask, hasOrdinary, hasSynthetic bool
		for _, p := range parts[m.id] {
			switch extractOpenCodePartType(p.data) {
			case "compaction":
				hasCompaction = true
			case "subtask":
				hasSubtask = true
			case "text":
				if gjson.Get(p.data, "ignored").Bool() {
					continue
				}
				if gjson.Get(p.data, "synthetic").Bool() {
					hasSynthetic = true
				} else {
					hasOrdinary = true
				}
			case "file", "agent":
				hasOrdinary = true
			}
		}
		if hasCompaction || (hasSubtask && !hasOrdinary && !hasSynthetic) {
			continue
		}
		if hasOrdinary && hasSynthetic {
			V1SyntheticID(m.id, used)
		}
	}
	return used
}

// V1SyntheticID matches OpenCode's v1-migration.bun.ts syntheticID generator
// so a split v2 synthetic row for an already-read or archived v1 user message
// is recognized deterministically by ID rather than fragile text equality.
func V1SyntheticID(source string, used map[string]struct{}) string {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	prefix := source
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	base := big.NewInt(62)
	rem := new(big.Int)
	for salt := 0; ; salt++ {
		input := "v1-synthetic:" + source
		if salt > 0 {
			input = fmt.Sprintf("%s:%d", input, salt)
		}
		sum := sha256.Sum256([]byte(input))
		val := new(big.Int).SetBytes(sum[:])
		var suffix [14]byte
		for i := 13; i >= 0; i-- {
			val.QuoRem(val, base, rem)
			suffix[i] = alphabet[rem.Int64()]
		}
		id := prefix + string(suffix[:])
		if _, exists := used[id]; exists {
			continue
		}
		used[id] = struct{}{}
		return id
	}
}

func openCodeV2MessageBaseID(sourceUUID string) string {
	if base, ok := strings.CutSuffix(sourceUUID, ":attached"); ok {
		return base
	}
	if base, ok := strings.CutSuffix(sourceUUID, ":reasoning"); ok {
		return base
	}
	return sourceUUID
}

// Full discovery groups the projection table once. Polls and single-session
// fingerprints use the producer's session_id index and never read other sessions.
// Include the ordering column in the identity to detect transcript reordering.
func openCodeV2AggregateSQL(format openCodeProjectionFormat, partRows, single bool) (columns, joins string) {
	if format == openCodeProjectionAbsent {
		return ", 0, 0, ''", ""
	}
	orderColumn := "seq"
	if format == openCodeProjectionChronological {
		orderColumn = "time_created"
	}
	if !partRows {
		if single {
			return fmt.Sprintf(`, COALESCE((SELECT MAX(time_updated) FROM session_message WHERE session_id = s.id), 0),
		(SELECT COUNT(*) FROM session_message WHERE session_id = s.id),
		(SELECT COALESCE(group_concat(id || ':' || ordering || ':' || time_updated), '')
		 FROM (SELECT id, %s AS ordering, time_updated FROM session_message WHERE session_id = s.id ORDER BY id))`, orderColumn), ""
		}
		return ", COALESCE(v.mx, 0), COALESCE(v.n, 0), COALESCE(v.ident, '')", fmt.Sprintf(`
	LEFT JOIN (
		SELECT session_id, MAX(time_updated) mx, COUNT(*) n,
		       group_concat(id || ':' || ordering || ':' || time_updated) ident
		FROM (SELECT session_id, id, %s AS ordering, time_updated FROM session_message ORDER BY session_id, id)
		GROUP BY session_id
	) v ON v.session_id = s.id`, orderColumn)
	}
	// Part rows are keyed by (message_id, ordinal), and OpenCode stamps
	// time_updated on every insert and rewrite. A session without parts keeps
	// the digest it had before part rows existed.
	if single {
		return fmt.Sprintf(`, MAX(COALESCE((SELECT MAX(time_updated) FROM session_message WHERE session_id = s.id), 0),
		    COALESCE((SELECT MAX(time_updated) FROM session_part WHERE session_id = s.id), 0)),
		(SELECT COUNT(*) FROM session_message WHERE session_id = s.id) +
		    (SELECT COUNT(*) FROM session_part WHERE session_id = s.id),
		(SELECT COALESCE(group_concat(id || ':' || ordering || ':' || time_updated), '')
		 FROM (SELECT id, %s AS ordering, time_updated FROM session_message WHERE session_id = s.id ORDER BY id)) ||
		COALESCE('|parts:' || (SELECT group_concat(message_id || ':' || ordinal || ':' || time_updated)
		 FROM (SELECT message_id, ordinal, time_updated FROM session_part WHERE session_id = s.id ORDER BY message_id, ordinal)), '')`, orderColumn), ""
	}
	return ", MAX(COALESCE(v.mx, 0), COALESCE(vp.mx, 0)), COALESCE(v.n, 0) + COALESCE(vp.n, 0), COALESCE(v.ident, '') || COALESCE('|parts:' || vp.ident, '')", fmt.Sprintf(`
	LEFT JOIN (
		SELECT session_id, MAX(time_updated) mx, COUNT(*) n,
		       group_concat(id || ':' || ordering || ':' || time_updated) ident
		FROM (SELECT session_id, id, %s AS ordering, time_updated FROM session_message ORDER BY session_id, id)
		GROUP BY session_id
	) v ON v.session_id = s.id
	LEFT JOIN (
		SELECT session_id, MAX(time_updated) mx, COUNT(*) n,
		       group_concat(message_id || ':' || ordinal || ':' || time_updated) ident
		FROM (SELECT session_id, message_id, ordinal, time_updated FROM session_part ORDER BY session_id, message_id, ordinal)
		GROUP BY session_id
	) vp ON vp.session_id = s.id`, orderColumn)
}

type openCodeV2Message struct {
	Text    string         `json:"text"`
	Summary string         `json:"summary"`
	Command string         `json:"command"`
	Output  jsontext.Value `json:"output"`
	CallID  string         `json:"callID"`
	ShellID string         `json:"shellID"`
	Exit    int            `json:"exit"`
	Status  string         `json:"status"`
	Files   []struct {
		Name string `json:"name"`
		MIME string `json:"mime"`
		Data string `json:"data"`
	} `json:"files"`
	Model struct {
		ID string `json:"id"`
	} `json:"model"`
	Content []openCodeV2Content `json:"content"`
	Time    openCodeV2Time      `json:"time"`
}

type openCodeV2Time struct {
	Created   int64 `json:"created"`
	Ran       int64 `json:"ran"`
	Completed int64 `json:"completed"`
}

type openCodeV2Content struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Text  string         `json:"text"`
	Name  string         `json:"name"`
	Time  openCodeV2Time `json:"time"`
	State struct {
		Structured jsontext.Value `json:"structured"`
		Metadata   jsontext.Value `json:"metadata"`
		Status     string         `json:"status"`
		Input      jsontext.Value `json:"input"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Name string `json:"name"`
			MIME string `json:"mime"`
			URI  string `json:"uri"`
		} `json:"content"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"state"`
}

// loadOpenCodeV2Parts returns a session's part rows in OpenCode's read order,
// grouped by message.
func loadOpenCodeV2Parts(ctx context.Context, db *sql.DB, sessionID string, hash io.Writer) (map[string][]openCodeV2Content, error) {
	rows, err := db.QueryContext(ctx, `SELECT message_id, ordinal, data FROM session_part WHERE session_id = ? ORDER BY message_id, ordinal`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("loading opencode v2 parts: %w", err)
	}
	defer rows.Close()
	parts := make(map[string][]openCodeV2Content)
	for rows.Next() {
		var messageID, raw string
		var ordinal int64
		if err := rows.Scan(&messageID, &ordinal, &raw); err != nil {
			return nil, fmt.Errorf("scanning opencode v2 part: %w", err)
		}
		fmt.Fprintf(hash, "part\x00%s\x00%d\x00%s\x00", messageID, ordinal, raw)
		var item openCodeV2Content
		if err := json.Unmarshal([]byte(raw), &item, jsontext.AllowInvalidUTF8(true)); err != nil {
			return nil, fmt.Errorf("decoding opencode v2 part %s/%d: %w", messageID, ordinal, err)
		}
		parts[messageID] = append(parts[messageID], item)
	}
	return parts, rows.Err()
}

func loadOpenCodeV2Messages(ctx context.Context, db *sql.DB, sessionID, cwd string, format openCodeProjectionFormat, partRows bool) ([]parser.ParsedMessage, bool, string, error) {
	hash := sha256.New()
	var parts map[string][]openCodeV2Content
	if partRows {
		var err error
		if parts, err = loadOpenCodeV2Parts(ctx, db, sessionID, hash); err != nil {
			return nil, false, "", err
		}
	}
	order := "seq"
	if format == openCodeProjectionChronological {
		order = "time_created, id"
	}
	rows, err := db.QueryContext(ctx, `SELECT id, type, time_created, data FROM session_message WHERE session_id = ? ORDER BY `+order, sessionID)
	if err != nil {
		return nil, false, "", fmt.Errorf("loading opencode v2 messages: %w", err)
	}
	defer rows.Close()
	var parsed []parser.ParsedMessage
	present := false
	for rows.Next() {
		var id, kind, raw string
		var created int64
		if err := rows.Scan(&id, &kind, &created, &raw); err != nil {
			return nil, false, "", fmt.Errorf("scanning opencode v2 message: %w", err)
		}
		present = true
		fmt.Fprintf(hash, "%s\x00%s\x00%d\x00%s\x00", id, kind, created, raw)
		var data openCodeV2Message
		if err := json.Unmarshal([]byte(raw), &data, jsontext.AllowInvalidUTF8(true)); err != nil {
			return nil, true, "", fmt.Errorf("decoding opencode v2 message %s: %w", id, err)
		}
		pm := parser.ParsedMessage{Ordinal: len(parsed), Timestamp: parser.MillisToTime(created), SourceUUID: id}
		var attached []string
		switch kind {
		case "user":
			pm.Role, pm.Content = parser.RoleUser, data.Text
			for _, file := range data.Files {
				attachment := openCodeAttachment(file.Name, file.MIME)
				if strings.HasPrefix(file.MIME, "text/") {
					decoded, err := base64.StdEncoding.DecodeString(file.Data)
					if err == nil && utf8.Valid(decoded) && len(decoded) != 0 {
						attached = append(attached, attachment+"\n"+string(decoded))
						continue
					}
				}
				if pm.Content != "" {
					pm.Content += "\n"
				}
				pm.Content += attachment
			}
			if len(attached) > 0 && strings.TrimSpace(pm.Content) == "" {
				labels := make([]string, len(attached))
				for i, file := range attached {
					labels[i], _, _ = strings.Cut(file, "\n")
				}
				pm.Content = strings.Join(labels, "\n")
			}
		case "assistant":
			pm.Role = parser.RoleAssistant
			// OpenCode reads part rows first, then inline content. A message an
			// older build rewrote after its parts moved has both.
			var texts []string
			var thinking []string
			for _, item := range slices.Concat(parts[id], data.Content) {
				switch item.Type {
				case "text":
					if item.Text != "" {
						texts = append(texts, item.Text)
					}
				case "reasoning":
					if item.Text != "" {
						pm.HasThinking = true
						thinking = append(thinking, item.Text)
						texts = append(texts, "[Thinking]\n"+item.Text+"\n[/Thinking]")
					}
				case "tool":
					pm.HasToolUse = true
					call, err := openCodeV2ToolCall(ctx, item, cwd)
					if err != nil {
						return nil, true, "", fmt.Errorf("decoding opencode v2 tool %s: %w", item.ID, err)
					}
					pm.ToolCalls = append(pm.ToolCalls, call)
				}
			}
			pm.ToolCalls = parser.ExpandPatchCalls(pm.ToolCalls, "patchText")
			pm.Content = strings.Join(texts, "\n")
			pm.ThinkingText = strings.Join(thinking, "\n\n")
			applyOpenCodeTokenUsage(&pm, openCodeMessageData{ModelID: data.Model.ID}, raw, nil, true)
			applyOpenCodeV2RecordedCost(&pm, raw)
		case "system", "synthetic", "skill", "compaction":
			pm.Role, pm.IsSystem, pm.Content = parser.RoleUser, true, data.Text
			if kind == "compaction" {
				pm.IsCompactBoundary = data.Status == "completed" || data.Status == ""
				pm.Content = data.Summary
				// The summary request ran before the boundary it produced.
				if usage, ok := openCodeV2CompactionUsage(pm, data, raw); ok {
					parsed = append(parsed, usage)
					pm.Ordinal = len(parsed)
				}
			}
		case "shell":
			pm.Role, pm.HasToolUse = parser.RoleUser, true
			pm.Content = data.Command
			input, err := json.Marshal(
				map[string]string{"command": data.Command},
				jsontext.AllowInvalidUTF8(true),
			)
			if err != nil {
				return nil, true, "", err
			}
			id, name := data.CallID, "bash"
			output := gjson.ParseBytes(data.Output).Str
			if data.ShellID != "" {
				id, name = data.ShellID, "shell"
				output = gjson.GetBytes(data.Output, "output").Str
			}
			call := parser.ParsedToolCall{ToolUseID: id, ToolName: name, Category: parser.NormalizeToolCategory(name), InputJSON: string(input)}
			if data.Time.Completed != 0 {
				status := "completed"
				if data.Exit != 0 {
					status = "errored"
				}
				call.ResultEvents = []parser.ParsedToolResultEvent{{ToolUseID: id, Status: status, Content: output, Timestamp: parser.MillisToTime(data.Time.Completed)}}
			}
			pm.ToolCalls = []parser.ParsedToolCall{call}
		default:
			// Agent/model switches are session controls, not transcript messages.
			continue
		}
		if strings.TrimSpace(pm.Content) == "" && !pm.HasToolUse && !pm.IsCompactBoundary && len(pm.TokenUsage) == 0 {
			continue
		}
		pm.ContentLength = len(pm.Content)
		parsed = append(parsed, pm)
		if len(attached) > 0 {
			parsed = append(parsed, parser.AttachedText(pm, strings.Join(attached, "\n")))
		}
	}
	return parsed, present, fmt.Sprintf("opencode-v2:%x", hash.Sum(nil)), rows.Err()
}

// applyOpenCodeV2RecordedCost keeps the cost an OpenCode v2 assistant row
// records for its one model request: the provider's reported charge when the
// endpoint sends one (a reported $0 included), else OpenCode's catalog
// estimate, which is $0 for ChatGPT subscription models. Writers before the v2
// runtime reached OpenCode's dev branch (v2.0.27), and Kilo's current v2
// writer, publish a hardcoded cost of 0. Those writers never set time.streamed,
// which every cost-computing writer stamps on a streamed step, so a $0 counts
// only on a row that has it.
func applyOpenCodeV2RecordedCost(pm *parser.ParsedMessage, raw string) {
	cost, ok := parser.RecordedCostDollars(gjson.Get(raw, "cost"))
	if !ok {
		return
	}
	if cost.Microdollars == 0 && !gjson.Get(raw, "time.streamed").Exists() {
		return
	}
	pm.SetRecordedCost(cost)
}

// openCodeV2CompactionUsage returns a hidden usage row for the model request
// a completed compaction made. OpenCode stores that request's model, tokens,
// and cost on the compaction row and adds them to no assistant message. A
// failed compaction names no model, so its usage cannot be priced or
// attributed and is left out.
func openCodeV2CompactionUsage(boundary parser.ParsedMessage, data openCodeV2Message, raw string) (parser.ParsedMessage, bool) {
	if data.Status != "completed" || data.Model.ID == "" {
		return parser.ParsedMessage{}, false
	}
	usage := parser.ParsedMessage{
		Ordinal:    boundary.Ordinal,
		Timestamp:  boundary.Timestamp,
		SourceUUID: boundary.SourceUUID,
	}
	applyOpenCodeTokenUsage(&usage, openCodeMessageData{ModelID: data.Model.ID}, raw, nil, true)
	if cost, ok := parser.RecordedCostDollars(gjson.Get(raw, "cost")); ok {
		usage.SetRecordedCost(cost)
	}
	return parser.UsageOnlyMessage(usage)
}

func openCodeV2ToolCall(ctx context.Context, item openCodeV2Content, cwd string) (parser.ParsedToolCall, error) {
	call := parser.ParsedToolCall{
		ToolUseID: item.ID, ToolName: item.Name, Category: parser.NormalizeToolCategory(item.Name),
		InputJSON: string(item.State.Input),
	}
	if item.State.Status == "pending" || item.State.Status == "streaming" {
		call.InputJSON = ""
	}
	switch item.Name {
	case "subagent":
		call.SubagentSessionID = openCodeSubagentID(item.State.Metadata, "sessionID")
	case "task":
		call.SubagentSessionID = openCodeSubagentID(item.State.Metadata, "sessionId")
	}
	if item.Name == "skill" {
		call.SkillName = gjson.Get(call.InputJSON, "name").Str
	} else {
		call.SkillName = inferOpenCodeSkillName(ctx, item.Name, call.InputJSON, cwd)
	}
	if item.State.Status == "completed" || item.State.Status == "error" {
		var texts []string
		var blocks []map[string]string
		hasFiles := false
		for _, content := range item.State.Content {
			if content.Type == "file" {
				hasFiles = true
				break
			}
		}
		appendText := func(text string) {
			if hasFiles {
				blocks = append(blocks, map[string]string{"type": "text", "text": text})
			} else {
				texts = append(texts, text)
			}
		}
		for _, content := range item.State.Content {
			switch content.Type {
			case "text":
				appendText(content.Text)
			case "file":
				block := map[string]string{"type": "file", "uri": content.URI, "mime": content.MIME}
				if content.Name != "" {
					block["name"] = content.Name
				}
				// Use the shared image representation so storage's keep/drop
				// policy owns the payload. Other files retain the producer URI,
				// including inline PDFs; external references are never fetched.
				const imagePrefix = "data:image/"
				if len(content.URI) >= len(imagePrefix) && strings.EqualFold(content.URI[:len(imagePrefix)], imagePrefix) {
					block["type"], block["image_url"] = "input_image", content.URI
					delete(block, "uri")
				}
				blocks = append(blocks, block)
			}
		}
		// The v2 read tool returns text files as structured UTF-8 attachments.
		structured := string(item.State.Structured)
		if item.Name == "read" && gjson.Get(structured, "encoding").Str == "utf8" {
			if content := gjson.Get(structured, "content").Str; content != "" {
				appendText(content)
			}
		}
		status := "completed"
		shellFailed := (item.Name == "shell" || item.Name == "bash") &&
			(gjson.Get(string(item.State.Metadata), "exit").Int() != 0 || gjson.Get(structured, "exit").Int() != 0)
		if item.State.Status == "error" || shellFailed {
			status = "errored"
			if item.State.Error.Message != "" {
				appendText(item.State.Error.Message)
			}
		}
		content := strings.Join(texts, "\n")
		if hasFiles {
			encoded, err := json.Marshal(
				blocks,
				json.Deterministic(true),
				jsontext.AllowInvalidUTF8(true),
			)
			if err != nil {
				return call, err
			}
			content = string(encoded)
		}
		call.ResultEvents = []parser.ParsedToolResultEvent{{
			ToolUseID: item.ID, Status: status, Content: content,
			Timestamp: parser.MillisToTime(item.Time.Completed),
		}}
		if item.Time.Ran > 0 && item.Time.Completed >= item.Time.Ran {
			call.ResultEvents = append([]parser.ParsedToolResultEvent{{
				ToolUseID: item.ID,
				Source:    "tool_execution",
				Status:    "started",
				Timestamp: parser.MillisToTime(item.Time.Ran),
			}}, call.ResultEvents...)
			call.ResultEvents[1].Source = "tool_execution"
		}
	}
	return call, nil
}
