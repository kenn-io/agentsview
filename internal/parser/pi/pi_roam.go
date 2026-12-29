package pi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	piRoamDBName = "store.sqlite"
	// piRoamRecordVersion is the version Pi Roam stamps on every row and record
	// this parser understands. Pi Roam raises it when it changes the shape.
	piRoamRecordVersion = 1
	piRoamBusyTimeoutMS = 3000
	// piRoamRootConversation is the conversation every session starts with.
	piRoamRootConversation = 1
)

// parsePiRoamStore parses one Pi Roam session store. The store holds the
// session's main conversation and one more conversation per subagent; each
// becomes a session. The caller stamps the file's freshness.
func parsePiRoamStore(ctx context.Context, path, machine string) ([]parser.ParseResult, error) {
	db, err := parser.OpenSQLiteReadOnly(path, piRoamBusyTimeoutMS)
	if err != nil {
		return nil, fmt.Errorf("opening pi-roam store: %w", err)
	}
	defer db.Close()
	// One transaction, so the conversations and entries come from one snapshot
	// while Pi Roam writes.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("reading pi-roam store: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Pi Roam creates the store when a session opens, and each table with the
	// first write to it.
	var table string
	err = tx.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE name = 'pi.harness.durable:entries'`,
	).Scan(&table)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading pi-roam schema: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT c.id, c.owner_conversation_id, e.id, e.record,
		       MAX(c."$v", c."record$v", e."$v", e."record$v")
		FROM "pi.harness.durable:entries" e
		JOIN "pi.harness.durable:conversations" c ON c.id = e.conversation_id
		ORDER BY c.id, e.id`)
	if err != nil {
		return nil, fmt.Errorf("querying pi-roam entries: %w", err)
	}
	defer rows.Close()

	storeID := filepath.Base(filepath.Dir(path))
	results := []parser.ParseResult{}
	var current int64
	for rows.Next() {
		var conversation, owner, entry, version int64
		var record string
		if err := rows.Scan(&conversation, &owner, &entry, &record, &version); err != nil {
			return nil, fmt.Errorf("scanning pi-roam entry: %w", err)
		}
		if version != piRoamRecordVersion {
			return nil, fmt.Errorf("unsupported pi-roam record version %d", version)
		}
		if conversation != current {
			current = conversation
			sess := parser.ParsedSession{
				ID:      piRoamSessionID(storeID, conversation),
				Project: "pi_roam",
				Machine: machine,
				Agent:   parser.AgentPiRoam,
			}
			if owner != 0 {
				sess.ParentSessionID = piRoamSessionID(storeID, owner)
				sess.RelationshipType = parser.RelSubagent
			}
			results = append(results, parser.ParseResult{Session: sess})
		}
		// Entry IDs start over in every store, and usage is deduplicated across
		// sessions by this ID.
		appendPiRoamEntry(ctx, &results[len(results)-1],
			storeID+":"+strconv.FormatInt(entry, 10), record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading pi-roam entries: %w", err)
	}

	parsed := results[:0]
	for _, result := range results {
		if len(result.Messages) == 0 {
			continue
		}
		result.Session.MessageCount = len(result.Messages)
		parser.AccumulateMessageTokenUsage(&result.Session, result.Messages)
		parsed = append(parsed, result)
	}
	return parsed, nil
}

func piRoamSessionID(storeID string, conversation int64) string {
	id := "pi-roam:" + storeID
	if conversation != piRoamRootConversation {
		id += "-" + strconv.FormatInt(conversation, 10)
	}
	return id
}

// appendPiRoamEntry adds the messages of one transcript entry. An entry's model
// messages have the shape of Pi's own session messages, so Pi's message parsers
// read them.
func appendPiRoamEntry(ctx context.Context, result *parser.ParseResult, id, record string) {
	kind := gjson.Get(record, "kind").Str
	if kind == "pi.system" {
		return
	}
	sess := &result.Session
	gjson.Get(record, "model").ForEach(func(_, message gjson.Result) bool {
		line := `{"message":` + message.Raw + `}`
		ordinal := len(result.Messages)
		var added []parser.ParsedMessage
		switch message.Get("role").Str {
		case "user":
			if kind == "pi.compaction" || kind == "pi.reset" {
				summary, _ := piUserText(line)
				boundary := parser.CompactBoundary(summary, piTimestamp(line))
				boundary.Ordinal, boundary.SourceUUID = ordinal, id
				added = []parser.ParsedMessage{boundary}
				break
			}
			author := piRoamAuthor(kind, record)
			if author != "" {
				line = piRoamDropPreamble(message, record)
			}
			added = parsePiUserMessages(line, ordinal, id, "")
			for i := range added {
				if added[i].IsSystem {
					continue
				}
				if author != "" && author != "person" {
					added[i].SourceSubtype = parser.SourceSubtypeHarnessMessage
				}
				sess.UserMessageCount++
				if sess.FirstMessage == "" {
					sess.FirstMessage = parser.Truncate(
						strings.ReplaceAll(added[i].Content, "\n", " "), 300,
					)
				}
			}
		case "assistant":
			added = []parser.ParsedMessage{*parsePiAssistantMessage(ctx, line, ordinal, "", "", id, "", "")}
		case "toolResult":
			added = []parser.ParsedMessage{*parsePiToolResultMessage(line, ordinal, id, "")}
		}
		for _, m := range added {
			if sess.StartedAt.IsZero() {
				sess.StartedAt = m.Timestamp
			}
			sess.EndedAt = m.Timestamp
		}
		result.Messages = append(result.Messages, added...)
		return true
	})
}

// piRoamAuthor returns the kind of author of an input Pi Roam placed: person,
// agent, subagent, conversation, or plugin. Inputs a plugin draws itself keep
// the plugin's entry kind and are marked "drawn". Other entries have no author.
func piRoamAuthor(kind, record string) string {
	if kind != "pi.harness.input" && gjson.Get(record, "data.harness").Str != "drawn" {
		return ""
	}
	return gjson.Get(record, "data.author.kind").Str
}

// piRoamDropPreamble returns an input's message as a Pi line without the blocks
// Pi Roam puts before the input's own text: the <sender> tag, then a digest of
// what people said to each other when the entry has data.chat.
func piRoamDropPreamble(message gjson.Result, record string) string {
	skip := 1
	if gjson.Get(record, "data.chat").Exists() {
		skip = 2
	}
	var kept []string
	for i, block := range message.Get("content").Array() {
		if i >= skip {
			kept = append(kept, block.Raw)
		}
	}
	return fmt.Sprintf(`{"message":{"timestamp":%d,"content":[%s]}}`,
		message.Get("timestamp").Int(), strings.Join(kept, ","))
}
