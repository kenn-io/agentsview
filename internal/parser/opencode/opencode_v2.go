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
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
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
	// SourceVersionV1 marks a session parsed from OpenCode v1 SQLite tables.
	SourceVersionV1 = "opencode-v1"
	// SourceVersionV1Mixed marks a pre-session_v2 OpenCode 1.18.25 session
	// whose session row lives in the legacy session table and has direct
	// /api/session projections in session_message (with or without legacy
	// message/part rows), which OpenCode's loose_psylocke migration drops.
	SourceVersionV1Mixed = "opencode-v1+api"
	// SourceVersionV2 marks a session parsed solely from OpenCode v2
	// session_message tables (no legacy v1 rows contributed).
	SourceVersionV2 = "opencode-v2"
	// SourceVersionV2V1 marks an upgraded session_v2 session whose SQLite
	// database still contains retained legacy v1 rows for this session.
	SourceVersionV2V1 = "opencode-v2+v1"
)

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

func loadOpenCodeV2Messages(ctx context.Context, db *sql.DB, sessionID, cwd string, format openCodeProjectionFormat, partRows bool) ([]parser.ParsedMessage, map[string]struct{}, map[string]struct{}, string, error) {
	hash := sha256.New()
	var parts map[string][]openCodeV2Content
	if partRows {
		var err error
		if parts, err = loadOpenCodeV2Parts(ctx, db, sessionID, hash); err != nil {
			return nil, nil, nil, "", err
		}
	}
	order := "seq"
	if format == openCodeProjectionChronological {
		order = "time_created, id"
	}
	rows, err := db.QueryContext(ctx, `SELECT id, type, time_created, data FROM session_message WHERE session_id = ? ORDER BY `+order, sessionID)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("loading opencode v2 messages: %w", err)
	}
	defer rows.Close()
	var parsed []parser.ParsedMessage
	projectedIDs := make(map[string]struct{})
	var systemIDs map[string]struct{}
	for rows.Next() {
		var id, kind, raw string
		var created int64
		if err := rows.Scan(&id, &kind, &created, &raw); err != nil {
			return nil, nil, nil, "", fmt.Errorf("scanning opencode v2 message: %w", err)
		}
		projectedIDs[id] = struct{}{}
		fmt.Fprintf(hash, "%s\x00%s\x00%d\x00%s\x00", id, kind, created, raw)
		var data openCodeV2Message
		if err := json.Unmarshal([]byte(raw), &data, jsontext.AllowInvalidUTF8(true)); err != nil {
			return nil, projectedIDs, systemIDs, "", fmt.Errorf("decoding opencode v2 message %s: %w", id, err)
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
						return nil, projectedIDs, systemIDs, "", fmt.Errorf("decoding opencode v2 tool %s: %w", item.ID, err)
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
				return nil, projectedIDs, systemIDs, "", err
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
		if kind == "system" && pm.SourceUUID != "" {
			if systemIDs == nil {
				systemIDs = make(map[string]struct{})
			}
			systemIDs[pm.SourceUUID] = struct{}{}
		}
		pm.ContentLength = len(pm.Content)
		parsed = append(parsed, pm)
		if len(attached) > 0 {
			parsed = append(parsed, parser.AttachedText(pm, strings.Join(attached, "\n")))
		}
	}
	return parsed, projectedIDs, systemIDs, fmt.Sprintf("opencode-v2:%x", hash.Sum(nil)), rows.Err()
}

// openCodePartDataValid reports whether a legacy part row's JSON payload is a
// valid object with a non-empty string "type" field. Rows like "{}" or NULL
// (coalesced to "{}") are unreadable and must count as malformed rather than
// silently disappearing.
func openCodePartDataValid(data string) bool {
	if !gjson.Valid(data) {
		return false
	}
	root := gjson.Parse(data)
	if !root.IsObject() {
		return false
	}
	t := root.Get("type")
	return t.Type == gjson.String && t.Str != ""
}

// countOpenCodeMalformedLegacyRows counts unreadable message and part JSON
// rows across all retained v1 rows before revert trimming so corrupted parts
// on trailing turns cannot be hidden by revert detection. It also returns how
// many of those malformed rows lack a decoded v2 projection in session_message.
func countOpenCodeMalformedLegacyRows(
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
	decodedProjectedIDs map[string]struct{},
) (total, unrecovered int) {
	for _, m := range msgs {
		_, recovered := decodedProjectedIDs[m.id]
		var md openCodeMessageData
		if !gjson.Valid(m.data) || !gjson.Parse(m.data).IsObject() || json.Unmarshal([]byte(m.data), &md) != nil {
			total++
			if !recovered {
				unrecovered++
			}
			continue
		}
		if normalizeOpenCodeRole(md.Role) == "" {
			continue
		}
		for _, p := range parts[m.id] {
			if !openCodePartDataValid(p.data) {
				total++
				if !recovered {
					unrecovered++
				}
			}
		}
	}
	return total, unrecovered
}

// trimOpenCodeV1RevertedRows removes retained v1 message rows that OpenCode 2's
// committed revert projector deleted from session_message (seq >= boundary.seq).
// Rows that v1-migration itself skips (subtask turns, failed/incomplete
// compactions, or schema-invalid SessionV1 records), or rows whose parts are
// corrupted JSON, are not treated as reverts. When rows are trimmed, it returns
// the retained prefix and the trimmed suffix.
func trimOpenCodeV1RevertedRows(
	msgs []openCodeMessageRow,
	parts map[string][]openCodePartRow,
	projectedIDs map[string]struct{},
) (kept, trimmed []openCodeMessageRow) {
	if len(msgs) == 0 {
		return msgs, nil
	}
	hasSubtask := make(map[string]bool, len(msgs))
	hasCompaction := make(map[string]bool, len(msgs))
	hasVisibleUserPart := make(map[string]bool, len(msgs))
	hasMalformedPart := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		for _, p := range parts[m.id] {
			if !openCodePartDataValid(p.data) {
				hasMalformedPart[m.id] = true
				continue
			}
			switch extractOpenCodePartType(p.data) {
			case "subtask":
				hasSubtask[m.id] = true
			case "compaction":
				hasCompaction[m.id] = true
			case "text":
				if !gjson.Get(p.data, "ignored").Bool() {
					hasVisibleUserPart[m.id] = true
				}
			case "file", "agent":
				hasVisibleUserPart[m.id] = true
			}
		}
	}
	completedCompactionTriggers := make(map[string]bool)
	for _, m := range msgs {
		if !openCodeV1AssistantValid(m.id, m.data) {
			continue
		}
		if !gjson.Get(m.data, "summary").Bool() {
			continue
		}
		pid := gjson.Get(m.data, "parentID").Str
		if pid == "" || !hasCompaction[pid] {
			continue
		}
		if gjson.Get(m.data, "error").Exists() {
			continue
		}
		if !openCodeV1NonNegInt(gjson.Get(m.data, "time.completed")) {
			continue
		}
		completedCompactionTriggers[pid] = true
	}

	// A genuine revert truncates a trailing suffix of v1 rows, so no message
	// before the last surviving v2 row can be a revert boundary even if one of
	// its legacy parts (such as a /review task part) was later stripped.
	lastInV2 := -1
	for i, m := range msgs {
		if _, inV2 := projectedIDs[m.id]; inV2 {
			lastInV2 = i
		}
	}
	for i := lastInV2 + 1; i < len(msgs); i++ {
		if openCodeV1RowShouldMigrateToV2(
			msgs[i], hasSubtask, hasCompaction, hasVisibleUserPart, hasMalformedPart, completedCompactionTriggers,
		) {
			return msgs[:i], msgs[i:]
		}
	}
	return msgs, nil
}

func openCodeV1RowShouldMigrateToV2(
	m openCodeMessageRow,
	hasSubtask, hasCompaction, hasVisibleUserPart, hasMalformedPart, completedCompactionTriggers map[string]bool,
) bool {
	role := gjson.Get(m.data, "role").Str
	switch role {
	case "user":
		if hasMalformedPart[m.id] || !openCodeV1UserValid(m.id, m.data) {
			return false
		}
		if hasCompaction[m.id] {
			return completedCompactionTriggers[m.id]
		}
		if !hasVisibleUserPart[m.id] {
			return false
		}
		return true
	case "assistant":
		if hasMalformedPart[m.id] || !openCodeV1AssistantValid(m.id, m.data) {
			return false
		}
		if gjson.Get(m.data, "summary").Bool() {
			return false
		}
		pid := gjson.Get(m.data, "parentID").Str
		if hasMalformedPart[pid] || hasSubtask[pid] || !hasVisibleUserPart[pid] {
			return false
		}
		return true
	default:
		return false
	}
}

func openCodeV1NonNegInt(r gjson.Result) bool {
	if r.Type != gjson.Number {
		return false
	}
	v := r.Float()
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && math.Trunc(v) == v
}

func openCodeV1FiniteNum(r gjson.Result) bool {
	if r.Type != gjson.Number {
		return false
	}
	v := r.Float()
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func openCodeV1Bool(r gjson.Result) bool {
	return r.Type == gjson.True || r.Type == gjson.False
}

func openCodeV1StringRecord(r gjson.Result) bool {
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

func openCodeV1BoolRecord(r gjson.Result) bool {
	if !r.IsObject() {
		return false
	}
	valid := true
	r.ForEach(func(_, v gjson.Result) bool {
		if !openCodeV1Bool(v) {
			valid = false
			return false
		}
		return true
	})
	return valid
}

func openCodeV1OutputFormatValid(r gjson.Result) bool {
	if !r.IsObject() {
		return false
	}
	switch r.Get("type").Str {
	case "text":
		return true
	case "json_schema":
		if !r.Get("schema").IsObject() {
			return false
		}
		if rc := r.Get("retryCount"); rc.Exists() && !openCodeV1NonNegInt(rc) {
			return false
		}
		return true
	default:
		return false
	}
}

func openCodeV1UserSummaryValid(r gjson.Result) bool {
	if !r.IsObject() {
		return false
	}
	if title := r.Get("title"); title.Exists() && title.Type != gjson.String {
		return false
	}
	if body := r.Get("body"); body.Exists() && body.Type != gjson.String {
		return false
	}
	diffs := r.Get("diffs")
	if !diffs.IsArray() {
		return false
	}
	valid := true
	diffs.ForEach(func(_, d gjson.Result) bool {
		if !d.IsObject() {
			valid = false
			return false
		}
		if file := d.Get("file"); file.Exists() && file.Type != gjson.String {
			valid = false
			return false
		}
		if patch := d.Get("patch"); patch.Exists() && patch.Type != gjson.String {
			valid = false
			return false
		}
		if !openCodeV1FiniteNum(d.Get("additions")) || !openCodeV1FiniteNum(d.Get("deletions")) {
			valid = false
			return false
		}
		if status := d.Get("status"); status.Exists() {
			if status.Type != gjson.String ||
				(status.Str != "added" && status.Str != "deleted" && status.Str != "modified") {
				valid = false
				return false
			}
		}
		return true
	})
	return valid
}

func openCodeV1UserValid(id, data string) bool {
	root := gjson.Parse(data)
	if !root.IsObject() || !strings.HasPrefix(id, "msg") || root.Get("role").Str != "user" {
		return false
	}
	created := root.Get("time.created")
	if !openCodeV1FiniteNum(created) || created.Float() < 0 {
		return false
	}
	if root.Get("agent").Type != gjson.String ||
		root.Get("model.providerID").Type != gjson.String ||
		root.Get("model.modelID").Type != gjson.String {
		return false
	}
	if variant := root.Get("model.variant"); variant.Exists() && variant.Type != gjson.String {
		return false
	}
	if sys := root.Get("system"); sys.Exists() && sys.Type != gjson.String {
		return false
	}
	if tools := root.Get("tools"); tools.Exists() && !openCodeV1BoolRecord(tools) {
		return false
	}
	if format := root.Get("format"); format.Exists() && !openCodeV1OutputFormatValid(format) {
		return false
	}
	if summary := root.Get("summary"); summary.Exists() && !openCodeV1UserSummaryValid(summary) {
		return false
	}
	return true
}

func openCodeV1AssistantValid(id, data string) bool {
	root := gjson.Parse(data)
	if !root.IsObject() || !strings.HasPrefix(id, "msg") || root.Get("role").Str != "assistant" {
		return false
	}
	if !openCodeV1NonNegInt(root.Get("time.created")) {
		return false
	}
	if comp := root.Get("time.completed"); comp.Exists() && !openCodeV1NonNegInt(comp) {
		return false
	}
	pid := root.Get("parentID")
	if pid.Type != gjson.String || !strings.HasPrefix(pid.Str, "msg") {
		return false
	}
	for _, field := range []string{"modelID", "providerID", "mode", "agent", "path.cwd", "path.root"} {
		if root.Get(field).Type != gjson.String {
			return false
		}
	}
	for _, field := range []string{
		"cost", "tokens.input", "tokens.output", "tokens.reasoning",
		"tokens.cache.read", "tokens.cache.write",
	} {
		if !openCodeV1FiniteNum(root.Get(field)) {
			return false
		}
	}
	if total := root.Get("tokens.total"); total.Exists() && !openCodeV1FiniteNum(total) {
		return false
	}
	if summary := root.Get("summary"); summary.Exists() && !openCodeV1Bool(summary) {
		return false
	}
	if variant := root.Get("variant"); variant.Exists() && variant.Type != gjson.String {
		return false
	}
	if finish := root.Get("finish"); finish.Exists() && finish.Type != gjson.String {
		return false
	}
	if errVal := root.Get("error"); errVal.Exists() && !openCodeV1AssistantErrorValid(errVal) {
		return false
	}
	return true
}

func openCodeV1AssistantErrorValid(errVal gjson.Result) bool {
	if !errVal.IsObject() {
		return false
	}
	data := errVal.Get("data")
	if !data.IsObject() {
		return false
	}
	switch errVal.Get("name").Str {
	case "MessageOutputLengthError":
		return true
	case "ProviderAuthError":
		return data.Get("providerID").Type == gjson.String && data.Get("message").Type == gjson.String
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
		return data.Get("message").Type == gjson.String && openCodeV1NonNegInt(data.Get("retries"))
	case "APIError":
		if data.Get("message").Type != gjson.String {
			return false
		}
		if !openCodeV1Bool(data.Get("isRetryable")) {
			return false
		}
		if sc := data.Get("statusCode"); sc.Exists() && !openCodeV1NonNegInt(sc) {
			return false
		}
		if hdrs := data.Get("responseHeaders"); hdrs.Exists() && !openCodeV1StringRecord(hdrs) {
			return false
		}
		if body := data.Get("responseBody"); body.Exists() && body.Type != gjson.String {
			return false
		}
		if meta := data.Get("metadata"); meta.Exists() && !openCodeV1StringRecord(meta) {
			return false
		}
		return true
	default:
		return false
	}
}

type openCodeMessageGroupStats struct {
	mainText              string
	attachedText          string
	allText               string
	toolCalls             int
	outputTokens          int
	reasoningTokens       int
	costMicros            int64
	hasCost               bool
	hasThinking           bool
	hasCompactionBoundary bool
}

func summarizeOpenCodeMessageGroup(group []parser.ParsedMessage) openCodeMessageGroupStats {
	var st openCodeMessageGroupStats
	var mainParts, attachedParts, allParts []string
	for _, m := range group {
		trimmed := strings.TrimSpace(m.Content)
		if trimmed != "" {
			allParts = append(allParts, trimmed)
			if strings.HasSuffix(m.SourceUUID, ":attached") {
				attachedParts = append(attachedParts, trimmed)
			} else if !m.IsSystem {
				mainParts = append(mainParts, trimmed)
			}
		}
		st.toolCalls += len(m.ToolCalls)
		st.outputTokens += m.OutputTokens
		if m.HasThinking {
			st.hasThinking = true
		}
		if m.IsCompactBoundary {
			st.hasCompactionBoundary = true
		}
		if len(m.TokenUsage) > 0 {
			u := usagefacts.ParseTokenUsage(string(m.TokenUsage))
			st.reasoningTokens += int(u.ReasoningTokens)
			if u.RecordedCostMicrodollars != nil {
				st.hasCost = true
				st.costMicros += *u.RecordedCostMicrodollars
			}
		}
	}
	st.mainText = strings.Join(mainParts, "\n")
	st.attachedText = strings.Join(attachedParts, "\n")
	st.allText = strings.Join(allParts, "\n")
	return st
}

func openCodeLinesSubset(needle, haystack string) bool {
	var needed map[string]int
	for line := range strings.SplitSeq(needle, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if needed == nil {
			needed = make(map[string]int)
		}
		needed[trimmed]++
	}
	if len(needed) == 0 {
		return true
	}
	for line := range strings.SplitSeq(haystack, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if count := needed[trimmed]; count > 0 {
			if count == 1 {
				delete(needed, trimmed)
				if len(needed) == 0 {
					return true
				}
			} else {
				needed[trimmed] = count - 1
			}
		}
	}
	return false
}

// openCodeProjectedRicherThanLegacy reports whether the v2 projected rows for
// a shared base message ID carry content, attachments, tool calls, tokens, or
// recorded cost missing from a damaged or part-stripped legacy v1 decode.
func openCodeProjectedRicherThanLegacy(projGroup, legacyGroup []parser.ParsedMessage, projectedSystemAtTS string) bool {
	p := summarizeOpenCodeMessageGroup(projGroup)
	l := summarizeOpenCodeMessageGroup(legacyGroup)
	if l.hasCompactionBoundary {
		return false
	}
	if l.outputTokens > p.outputTokens || l.toolCalls > p.toolCalls {
		return false
	}
	if l.costMicros > 0 && (!p.hasCost || l.costMicros > p.costMicros) {
		return false
	}
	if l.mainText == "" && p.mainText != "" {
		return true
	}
	if l.mainText != "" && p.mainText != "" &&
		openCodeLinesSubset(l.mainText, p.allText) &&
		!openCodeLinesSubset(p.mainText, l.allText) {
		return true
	}
	if p.attachedText != "" &&
		openCodeLinesSubset(l.mainText, p.allText) &&
		openCodeLinesSubset(l.attachedText, p.allText+"\n"+projectedSystemAtTS) &&
		!openCodeLinesSubset(p.attachedText, l.allText) {
		return true
	}
	if p.hasThinking && !l.hasThinking {
		return true
	}
	if p.toolCalls > l.toolCalls {
		return true
	}
	// Do not prefer v2 solely because projection decoding adds reasoning onto
	// older v1 records whose tokens.output already included reasoning.
	if (l.outputTokens == 0 && p.outputTokens > 0) ||
		p.outputTokens-p.reasoningTokens > l.outputTokens {
		return true
	}
	if p.hasCost && p.costMicros > l.costMicros {
		return true
	}
	return false
}

// mergeOpenCodeV2WithLegacy combines retained v1 messages with v2 projected
// rows, preferring intact v2 copies over damaged/part-stripped legacy decodes
// while preserving migration-omitted v1 turns, compaction usage/cost, and
// distinct v2 system notices.
func mergeOpenCodeV2WithLegacy(
	legacy, projected []parser.ParsedMessage,
	msgs []openCodeMessageRow,
	v2SystemIDs map[string]struct{},
) ([]parser.ParsedMessage, map[string]struct{}) {
	var noticeIDs map[string]struct{}
	if len(v2SystemIDs) > 0 {
		noticeIDs = make(map[string]struct{}, len(v2SystemIDs))
		for id := range v2SystemIDs {
			noticeIDs[id] = struct{}{}
		}
	}
	rawMsgIDs := make(map[string]struct{}, len(msgs))
	for _, rm := range msgs {
		rawMsgIDs[rm.id] = struct{}{}
	}
	legacyByBase := make(map[string][]parser.ParsedMessage, len(legacy))
	for _, pm := range legacy {
		if base := openCodeV2MessageBaseID(pm.SourceUUID); base != "" {
			legacyByBase[base] = append(legacyByBase[base], pm)
		}
	}
	projectedByBase := make(map[string][]parser.ParsedMessage, len(projected))
	projectedSystemByTS := make(map[int64][]string)
	for _, pm := range projected {
		if base := openCodeV2MessageBaseID(pm.SourceUUID); base != "" {
			projectedByBase[base] = append(projectedByBase[base], pm)
		}
		if pm.Role == parser.RoleUser && pm.IsSystem && !pm.IsCompactBoundary && !pm.Timestamp.IsZero() {
			if txt := strings.TrimSpace(pm.Content); txt != "" {
				ts := pm.Timestamp.UnixMilli()
				projectedSystemByTS[ts] = append(projectedSystemByTS[ts], txt)
			}
		}
	}
	preferProjected := make(map[string]struct{})
	legacyUsageOverride := make(map[string]parser.ParsedMessage)
	for base, projGroup := range projectedByBase {
		legacyGroup, ok := legacyByBase[base]
		if !ok {
			continue
		}
		var projSysAtTS string
		for _, pm := range projGroup {
			if !pm.Timestamp.IsZero() {
				if lines := projectedSystemByTS[pm.Timestamp.UnixMilli()]; len(lines) > 0 {
					projSysAtTS = strings.Join(lines, "\n")
					break
				}
			}
		}
		if openCodeProjectedRicherThanLegacy(projGroup, legacyGroup, projSysAtTS) {
			preferProjected[base] = struct{}{}
			p := summarizeOpenCodeMessageGroup(projGroup)
			l := summarizeOpenCodeMessageGroup(legacyGroup)
			// Older OpenCode v1 records store tokens.output inclusive of
			// reasoning, whereas v2 decoding adds output+reasoning. Keep v1's
			// token counters when recovering missing text from v2 so reasoning
			// is not double-counted.
			if l.outputTokens > 0 && l.reasoningTokens > 0 &&
				p.outputTokens > l.outputTokens &&
				p.outputTokens-p.reasoningTokens == l.outputTokens {
				for _, lm := range legacyGroup {
					if lm.OutputTokens > 0 || len(lm.TokenUsage) > 0 {
						legacyUsageOverride[base] = lm
						break
					}
				}
			}
		}
	}

	retainedLegacy := make([]parser.ParsedMessage, 0, len(legacy))
	representedV1IDs := make(map[string]struct{}, len(legacy)+4)
	attachedTextsByTS := make(map[int64][]string)
	for _, pm := range legacy {
		base := openCodeV2MessageBaseID(pm.SourceUUID)
		if _, drop := preferProjected[base]; drop {
			continue
		}
		retainedLegacy = append(retainedLegacy, pm)
		if base != "" {
			representedV1IDs[base] = struct{}{}
		}
		if (strings.HasSuffix(pm.SourceUUID, ":attached") || pm.IsSystem) && !pm.Timestamp.IsZero() {
			if txt := strings.TrimSpace(pm.Content); txt != "" {
				ts := pm.Timestamp.UnixMilli()
				attachedTextsByTS[ts] = append(attachedTextsByTS[ts], txt)
			}
		}
	}

	parentByID := make(map[string]string, len(msgs))
	for _, m := range msgs {
		if pid := gjson.Get(m.data, "parentID").Str; pid != "" {
			parentByID[m.id] = pid
		}
	}
	for _, pm := range retainedLegacy {
		if pm.IsCompactBoundary {
			if pid := parentByID[openCodeV2MessageBaseID(pm.SourceUUID)]; pid != "" {
				representedV1IDs[pid] = struct{}{}
			}
		}
	}

	parsed := make([]parser.ParsedMessage, 0, len(retainedLegacy)+len(projected))
	for _, message := range projected {
		baseID := openCodeV2MessageBaseID(message.SourceUUID)
		if baseID != "" {
			if _, migrated := representedV1IDs[baseID]; migrated {
				continue
			}
			if leg, ok := legacyUsageOverride[baseID]; ok && (message.OutputTokens > 0 || len(message.TokenUsage) > 0) {
				projCost, hasProjCost := message.RecordedCost()
				legCost, hasLegCost := leg.RecordedCost()
				message.OutputTokens = leg.OutputTokens
				message.HasOutputTokens = leg.HasOutputTokens
				message.ContextTokens = leg.ContextTokens
				message.HasContextTokens = leg.HasContextTokens
				message.TokenUsage = leg.TokenUsage
				message.TokenPresenceKnown = leg.TokenPresenceKnown
				if hasProjCost && (!hasLegCost || projCost.Microdollars > legCost.Microdollars) {
					message.SetRecordedCost(projCost)
				}
			}
		}
		// OpenCode's v1-to-v2 migration splits synthetic parts out of v1 user
		// messages into standalone synthetic rows with new IDs at the parent
		// user message's timestamp, and may also emit a distinct tool-migration
		// system notice at the last message's timestamp. Deduplicate only when
		// the text is already carried in a retained legacy attached/system row
		// at the same timestamp.
		if message.Role == parser.RoleUser &&
			message.IsSystem &&
			!message.IsCompactBoundary &&
			len(message.ToolCalls) == 0 &&
			len(message.TokenUsage) == 0 &&
			!message.Timestamp.IsZero() {
			if trimmed := strings.TrimSpace(message.Content); trimmed != "" {
				dup := false
				for _, legacyText := range attachedTextsByTS[message.Timestamp.UnixMilli()] {
					if openCodeLinesSubset(trimmed, legacyText) {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
				if message.SourceUUID != "" {
					if _, inLegacy := rawMsgIDs[openCodeV2MessageBaseID(message.SourceUUID)]; !inLegacy {
						if noticeIDs == nil {
							noticeIDs = make(map[string]struct{})
						}
						noticeIDs[message.SourceUUID] = struct{}{}
					}
				}
			}
		}
		for len(retainedLegacy) > 0 && !retainedLegacy[0].Timestamp.After(message.Timestamp) {
			parsed = append(parsed, retainedLegacy[0])
			retainedLegacy = retainedLegacy[1:]
		}
		parsed = append(parsed, message)
	}
	parsed = append(parsed, retainedLegacy...)
	return parsed, noticeIDs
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
