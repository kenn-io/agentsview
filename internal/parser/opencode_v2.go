package parser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Upgrades retain v1 tables and copy one complete session at a time. Prefer
// session_v2 only for IDs already copied; legacy-only IDs remain discoverable.
func openCodeSessionTablesCached(ctx context.Context, db *sql.DB, dbPath string) ([]string, bool, bool, error) {
	state, cacheable := StatSQLiteContainerState(dbPath)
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

const openCodeV2BaseCountsExpr = `s.time_updated, COALESCE(pr.time_updated, 0), 0, 0, '', ''`

type openCodeProjectionFormat uint8

const (
	openCodeProjectionAbsent openCodeProjectionFormat = iota
	openCodeProjectionChronological
	openCodeProjectionSequenced
)

type openCodeProjectionPartsSchema struct {
	hasParts       bool
	hasOrdinal     bool
	hasType        bool
	hasTimeUpdated bool
	hasTimeCreated bool
	hasID          bool
}

func openCodeProjectionPartsCached(ctx context.Context, db *sql.DB, dbPath string) (openCodeProjectionPartsSchema, error) {
	state, cacheable := StatSQLiteContainerState(dbPath)
	openCodeSessionSchemaCacheMu.Lock()
	entry, hit := openCodeSessionSchemaCache[dbPath]
	openCodeSessionSchemaCacheMu.Unlock()
	if cacheable && hit && entry.state == state && entry.projectionPartsOnce {
		return entry.projectionParts, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('session_part')`)
	if err != nil {
		return openCodeProjectionPartsSchema{}, fmt.Errorf("listing opencode session_part table info: %w", err)
	}
	defer rows.Close()
	var schema openCodeProjectionPartsSchema
	var hasData, hasMessageID bool
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return openCodeProjectionPartsSchema{}, fmt.Errorf("scanning opencode session_part column: %w", err)
		}
		switch name {
		case "data":
			hasData = true
		case "message_id":
			hasMessageID = true
		case "ordinal":
			schema.hasOrdinal = true
		case "type":
			schema.hasType = true
		case "time_updated":
			schema.hasTimeUpdated = true
		case "time_created":
			schema.hasTimeCreated = true
		case "id":
			schema.hasID = true
		}
	}
	if err := rows.Err(); err != nil {
		return openCodeProjectionPartsSchema{}, err
	}
	schema.hasParts = hasData && hasMessageID
	if !cacheable {
		return schema, nil
	}
	openCodeSessionSchemaCacheMu.Lock()
	previous := openCodeSessionSchemaCache[dbPath]
	if previous.state != state {
		previous = openCodeSessionSchemaCacheEntry{state: state}
	}
	previous.projectionParts, previous.projectionPartsOnce = schema, true
	openCodeSessionSchemaCache[dbPath] = previous
	openCodeSessionSchemaCacheMu.Unlock()
	return schema, nil
}

// OpenCode v2 stores complete message states, updated in place. Released Kilo
// databases order them by creation time and ID; newer schemas add event seq.
func openCodeProjectionFormatCached(ctx context.Context, db *sql.DB, dbPath string) (openCodeProjectionFormat, error) {
	state, cacheable := StatSQLiteContainerState(dbPath)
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

// Full discovery groups the projection table once. Polls and single-session
// fingerprints use the producer's session_id index and never read other sessions.
// Include the ordering column in the identity to detect transcript reordering.
func openCodeV2AggregateSQL(format openCodeProjectionFormat, parts openCodeProjectionPartsSchema, single bool) (columns, joins string) {
	if format == openCodeProjectionAbsent {
		return ", 0, 0, ''", ""
	}
	orderColumn := "seq"
	if format == openCodeProjectionChronological {
		orderColumn = "time_created"
	}
	if !parts.hasParts {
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
	partMaxAgg := "0"
	singlePartMax := "0"
	partTimeExpr := "hex(COALESCE(data, ''))"
	if parts.hasType {
		partTimeExpr = "hex(COALESCE(type, '')) || ':' || hex(COALESCE(data, ''))"
	}
	if parts.hasTimeUpdated {
		partMaxAgg = "COALESCE(MAX(ptime), 0)"
		singlePartMax = "COALESCE((SELECT MAX(time_updated) FROM session_part WHERE session_id = s.id), 0)"
		partTimeExpr = "time_updated"
	}
	partIDExpr := "CAST(rowid AS TEXT)"
	if parts.hasID {
		partIDExpr = "id"
	} else if parts.hasOrdinal {
		partIDExpr = "message_id || ':' || ordinal"
	}
	partOrderExpr := "rowid"
	if parts.hasOrdinal {
		partOrderExpr = "ordinal"
	} else if parts.hasTimeCreated {
		partOrderExpr = "time_created"
	}
	if single {
		return fmt.Sprintf(`, MAX(
		COALESCE((SELECT MAX(time_updated) FROM session_message WHERE session_id = s.id), 0),
		%s
	),
	(SELECT COUNT(*) FROM session_message WHERE session_id = s.id) + (SELECT COUNT(*) FROM session_part WHERE session_id = s.id),
	(SELECT COALESCE(group_concat(id || ':' || ordering || ':' || time_updated), '')
	 FROM (SELECT id, %s AS ordering, time_updated FROM session_message WHERE session_id = s.id ORDER BY id)) ||
	CASE WHEN (SELECT COUNT(*) FROM session_part WHERE session_id = s.id) > 0
		THEN '|parts:' || (SELECT COALESCE(group_concat(pid || ':' || pord || ':' || ptime), '')
		 FROM (SELECT %s AS pid, %s AS pord, %s AS ptime FROM session_part WHERE session_id = s.id ORDER BY pid, pord))
		ELSE ''
	END`, singlePartMax, orderColumn, partIDExpr, partOrderExpr, partTimeExpr), ""
	}
	return `, MAX(COALESCE(v.mx, 0), COALESCE(vp.pmx, 0)), COALESCE(v.n, 0) + COALESCE(vp.pn, 0), COALESCE(v.ident, '') || CASE WHEN COALESCE(vp.pn, 0) > 0 THEN '|parts:' || COALESCE(vp.pident, '') ELSE '' END`, fmt.Sprintf(`
	LEFT JOIN (
		SELECT session_id, MAX(time_updated) mx, COUNT(*) n,
		       group_concat(id || ':' || ordering || ':' || time_updated) ident
		FROM (SELECT session_id, id, %s AS ordering, time_updated FROM session_message ORDER BY session_id, id)
		GROUP BY session_id
	) v ON v.session_id = s.id
	LEFT JOIN (
		SELECT session_id, COUNT(*) pn, %s pmx,
		       group_concat(pid || ':' || pord || ':' || ptime) pident
		FROM (SELECT session_id, %s AS pid, %s AS pord, %s AS ptime FROM session_part ORDER BY session_id, pid, pord)
		GROUP BY session_id
	) vp ON vp.session_id = s.id`, orderColumn, partMaxAgg, partIDExpr, partOrderExpr, partTimeExpr)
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
	Type    string         `json:"type"`
	ID      string         `json:"id"`
	CallID  string         `json:"callID"`
	Text    string         `json:"text"`
	Content string         `json:"content"`
	Name    string         `json:"name"`
	Tool    string         `json:"tool"`
	Time    openCodeV2Time `json:"time"`
	State   struct {
		Structured jsontext.Value               `json:"structured"`
		Metadata   jsontext.Value               `json:"metadata"`
		Status     string                       `json:"status"`
		Input      jsontext.Value               `json:"input"`
		Output     string                       `json:"output"`
		Content    []openCodeV2ToolContentBlock `json:"content"`
		Error      jsontext.Value               `json:"error"`
		Time       struct {
			Start int64 `json:"start"`
			End   int64 `json:"end"`
		} `json:"time"`
	} `json:"state"`
}

type openCodeV2ToolContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	URI  string `json:"uri"`
}

func normalizeOpenCodeV2Content(item *openCodeV2Content, fallbackType string) {
	if item.Type == "" {
		item.Type = fallbackType
	}
	if item.ID == "" {
		item.ID = item.CallID
	}
	if item.Name == "" {
		item.Name = item.Tool
	}
	if item.Text == "" {
		item.Text = item.Content
	}
	if item.Time.Ran == 0 && item.State.Time.Start > 0 {
		item.Time.Ran = item.State.Time.Start
	}
	if item.Time.Completed == 0 && item.State.Time.End > 0 {
		item.Time.Completed = item.State.Time.End
	}
	if len(item.State.Content) == 0 && item.State.Output != "" {
		item.State.Content = []openCodeV2ToolContentBlock{{
			Type: "text",
			Text: item.State.Output,
		}}
	}
}

func openCodeV2ErrorMessage(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	if msg := gjson.GetBytes(raw, "message").Str; msg != "" {
		return msg
	}
	parsed := gjson.ParseBytes(raw)
	if parsed.Type == gjson.String {
		return parsed.Str
	}
	return ""
}

func ensureOpenCodePartType(raw, partType string) string {
	if extractOpenCodePartType(raw) == partType {
		return raw
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal([]byte(raw), &obj, jsontext.AllowInvalidUTF8(true)); err != nil || obj == nil {
		return raw
	}
	encodedType, err := json.Marshal(partType)
	if err != nil {
		return raw
	}
	obj["type"] = jsontext.Value(encodedType)
	updated, err := json.Marshal(obj, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return raw
	}
	return string(updated)
}

func loadOpenCodeV2Parts(
	ctx context.Context,
	db *sql.DB,
	sessionID string,
	schema openCodeProjectionPartsSchema,
	hash ioWriter,
) (map[string][]openCodeV2Content, map[string][]openCodePartRow, error) {
	if !schema.hasParts {
		return nil, nil, nil
	}
	ordinalSelect := "0"
	if schema.hasOrdinal {
		ordinalSelect = "COALESCE(ordinal, 0)"
	}
	typeSelect := "''"
	if schema.hasType {
		typeSelect = "COALESCE(type, '')"
	}
	order := "message_id, rowid"
	if schema.hasOrdinal {
		order = "message_id, ordinal, rowid"
	} else if schema.hasTimeCreated && schema.hasID {
		order = "message_id, time_created, id"
	}
	rows, err := db.QueryContext(
		ctx,
		fmt.Sprintf(`SELECT message_id, %s, %s, data FROM session_part WHERE session_id = ? ORDER BY %s`, ordinalSelect, typeSelect, order),
		sessionID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("loading opencode v2 parts: %w", err)
	}
	defer rows.Close()
	partsByMsg := make(map[string][]openCodeV2Content)
	rawByMsg := make(map[string][]openCodePartRow)
	for rows.Next() {
		var msgID, partType, raw string
		var ordinal int64
		if err := rows.Scan(&msgID, &ordinal, &partType, &raw); err != nil {
			return nil, nil, fmt.Errorf("scanning opencode v2 part: %w", err)
		}
		fmt.Fprintf(hash, "part\x00%s\x00%d\x00%s\x00%s\x00", msgID, ordinal, partType, raw)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var item openCodeV2Content
		if err := json.Unmarshal([]byte(raw), &item, jsontext.AllowInvalidUTF8(true)); err != nil {
			return nil, nil, fmt.Errorf("decoding opencode v2 part for %s: %w", msgID, err)
		}
		normalizeOpenCodeV2Content(&item, partType)
		partsByMsg[msgID] = append(partsByMsg[msgID], item)
		if item.Type == "step-finish" {
			rawByMsg[msgID] = append(rawByMsg[msgID], openCodePartRow{
				messageID: msgID,
				data:      ensureOpenCodePartType(raw, "step-finish"),
			})
		}
	}
	return partsByMsg, rawByMsg, rows.Err()
}

type ioWriter interface {
	Write(p []byte) (int, error)
}

func loadOpenCodeV2Messages(ctx context.Context, db *sql.DB, sessionID, cwd string, format openCodeProjectionFormat, partsSchema openCodeProjectionPartsSchema) ([]ParsedMessage, bool, string, error) {
	hash := sha256.New()
	partsByMsg, stepFinishByMsg, err := loadOpenCodeV2Parts(ctx, db, sessionID, partsSchema, hash)
	if err != nil {
		return nil, false, "", err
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
	var parsed []ParsedMessage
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
		pm := ParsedMessage{Ordinal: len(parsed), Timestamp: millisToTime(created), SourceUUID: id}
		switch kind {
		case "user":
			pm.Role, pm.Content = RoleUser, data.Text
			for _, file := range data.Files {
				name := file.Name
				if name == "" {
					name = file.MIME
				}
				attachment := "[Attachment: " + name + "]"
				if strings.HasPrefix(file.MIME, "text/") {
					decoded, err := base64.StdEncoding.DecodeString(file.Data)
					if err == nil && utf8.Valid(decoded) && len(decoded) != 0 {
						attachment += "\n" + string(decoded)
					}
				}
				if pm.Content != "" {
					pm.Content += "\n"
				}
				pm.Content += attachment
			}
		case "assistant":
			pm.Role = RoleAssistant
			items := data.Content
			if len(items) == 0 {
				items = partsByMsg[id]
			}
			var texts []string
			for _, item := range items {
				switch item.Type {
				case "text":
					if item.Text != "" {
						texts = append(texts, item.Text)
					}
				case "reasoning":
					if item.Text != "" {
						pm.HasThinking = true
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
			pm.Content = strings.Join(texts, "\n")
			stepParts := stepFinishByMsg[id]
			applyOpenCodeTokenUsage(&pm, openCodeMessageData{ModelID: data.Model.ID}, raw, stepParts, true)
			applyOpenCodeRecordedCost(&pm, stepParts)
		case "system", "synthetic", "skill", "compaction":
			pm.Role, pm.IsSystem, pm.Content = RoleUser, true, data.Text
			if kind == "compaction" {
				pm.IsCompactBoundary = data.Status == "completed" || data.Status == ""
				pm.Content = data.Summary
			}
		case "shell":
			pm.Role, pm.HasToolUse = RoleUser, true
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
			call := ParsedToolCall{ToolUseID: id, ToolName: name, Category: NormalizeToolCategory(name), InputJSON: string(input)}
			if data.Time.Completed != 0 {
				status := "completed"
				if data.Exit != 0 {
					status = "errored"
				}
				call.ResultEvents = []ParsedToolResultEvent{{ToolUseID: id, Status: status, Content: output, Timestamp: millisToTime(data.Time.Completed)}}
			}
			pm.ToolCalls = []ParsedToolCall{call}
		default:
			// Agent/model switches are session controls, not transcript messages.
			continue
		}
		if strings.TrimSpace(pm.Content) == "" && !pm.HasToolUse && !pm.IsCompactBoundary && len(pm.TokenUsage) == 0 {
			continue
		}
		pm.ContentLength = len(pm.Content)
		parsed = append(parsed, pm)
	}
	return parsed, present, fmt.Sprintf("opencode-v2:%x", hash.Sum(nil)), rows.Err()
}

func openCodeV2ToolCall(ctx context.Context, item openCodeV2Content, cwd string) (ParsedToolCall, error) {
	call := ParsedToolCall{
		ToolUseID: item.ID, ToolName: item.Name, Category: NormalizeToolCategory(item.Name),
		InputJSON: string(item.State.Input),
	}
	if item.State.Status == "pending" || item.State.Status == "streaming" {
		call.InputJSON = ""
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
			if errMsg := openCodeV2ErrorMessage(item.State.Error); errMsg != "" {
				appendText(errMsg)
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
		call.ResultEvents = []ParsedToolResultEvent{{
			ToolUseID: item.ID, Status: status, Content: content,
			Timestamp: millisToTime(item.Time.Completed),
		}}
		if item.Time.Ran > 0 && item.Time.Completed >= item.Time.Ran {
			call.ResultEvents = append([]ParsedToolResultEvent{{
				ToolUseID: item.ID,
				Source:    "tool_execution",
				Status:    "started",
				Timestamp: millisToTime(item.Time.Ran),
			}}, call.ResultEvents...)
			call.ResultEvents[1].Source = "tool_execution"
		}
	}
	return call, nil
}
