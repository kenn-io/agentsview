package db

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// ConversationToolSummary describes what a session's tool calls did, without
// their names, arguments or results. Calls overlap, so DurationMs merges them
// and the category durations do not add up to it.
type ConversationToolSummary struct {
	DurationMs int64                      `json:"duration_ms"`
	Categories []ConversationToolCategory `json:"categories"`
	Skills     []ConversationSkillUse     `json:"skills"`
}

// ConversationToolCategory totals one tool category. Observed counts the calls
// whose result was classified, and Errored the ones classified as an error.
// Timed counts the calls with a measured interval; DurationMs covers only
// those.
type ConversationToolCategory struct {
	Category   string `json:"category"`
	Calls      int    `json:"calls"`
	Observed   int    `json:"observed"`
	Errored    int    `json:"errored"`
	Timed      int    `json:"timed"`
	DurationMs int64  `json:"duration_ms"`
}

type ConversationSkillUse struct {
	Name  string `json:"name"`
	Calls int    `json:"calls"`
}

// ConversationToolRevisionKey counts tool journal entries. It is separate from
// the publication revision, so the journal changes no message or session
// revision and a listing without summaries reads exactly as before.
const ConversationToolRevisionKey = "conversation_tool_revision"

// The two statements that journal one session: advance the counter, then give
// the session the new revision.
const conversationToolAdvanceSQL = `INSERT INTO archive_metadata(key,value) VALUES ('` + ConversationToolRevisionKey + `','1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1`

func conversationToolJournalSQL(session string) string {
	return `INSERT INTO conversation_tool_changes(session_id,revision)
 SELECT ` + session + `,CAST(value AS INTEGER) FROM archive_metadata WHERE key='` + ConversationToolRevisionKey + `'
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision`
}

// journalConversationToolSessionTx journals a session whose tool call rows
// were rebuilt. A rewrite of an unchanged transcript leaves the transcript
// revision alone, and the rebuilt rows can carry a different classification,
// or none, so no trigger would see the change.
func journalConversationToolSessionTx(tx transactionQueries, sessionID string) error {
	active, err := ConversationExportActiveTx(tx)
	if err != nil || !active {
		return err
	}
	if _, err := tx.Exec(conversationToolAdvanceSQL); err != nil {
		return fmt.Errorf("advancing the session tool journal: %w", err)
	}
	if _, err := tx.Exec(conversationToolJournalSQL("?"), sessionID); err != nil {
		return fmt.Errorf("journaling session tool summary: %w", err)
	}
	return nil
}

// conversationToolSchemaSQL journals a session whenever an input of its tool
// summary changes:
//
//   - its tool calls: every write that adds, replaces or links them advances
//     the transcript revision, so the session row covers them and no row
//     trigger slows tool call inserts or deletes;
//   - the classification of a call's result, which is written later. A
//     write that rebuilds tool call rows journals the session itself
//     (journalConversationToolSessionTx);
//   - repository evidence saved after the transcript;
//   - its start and end, which clip measured time;
//   - the start, end and existence of a subagent session, which time the
//     parent's delegating call;
//   - its trash state and its usage policy gap.
var conversationToolSchemaSQL = conversationToolTriggersSQL()

func conversationToolTriggersSQL() string {
	const active = `EXISTS(SELECT 1 FROM archive_metadata WHERE key='` + ConversationExportInitializedKey + `')`
	journal := func(session string) string {
		return `
 ` + conversationToolAdvanceSQL + `;
 ` + conversationToolJournalSQL(session) + `;`
	}
	// The sessions that delegate to a subagent session, one revision each so
	// a walk can page between them. Their revisions follow the counter, so
	// the highest one journaled is the counter's next value.
	journalParents := func(subagent string) string {
		const parents = `FROM tool_calls WHERE subagent_session_id=`
		return `
 INSERT INTO conversation_tool_changes(session_id,revision)
 SELECT session_id,COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='` + ConversationToolRevisionKey + `'),0)
  +ROW_NUMBER() OVER (ORDER BY session_id)
 FROM (SELECT DISTINCT session_id ` + parents + subagent + `) WHERE true
 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision;
 INSERT INTO archive_metadata(key,value)
 SELECT '` + ConversationToolRevisionKey + `',CAST(revision AS TEXT) FROM conversation_tool_changes
 WHERE EXISTS(SELECT 1 ` + parents + subagent + `) ORDER BY revision DESC LIMIT 1
 ON CONFLICT(key) DO UPDATE SET value=excluded.value;`
	}
	changed := func(columns ...string) string {
		parts := make([]string, len(columns))
		for i, column := range columns {
			parts[i] = "OLD." + column + " IS NOT NEW." + column
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	var sb strings.Builder
	trigger := func(name, event, when, body string) {
		fmt.Fprintf(&sb, "DROP TRIGGER IF EXISTS %s;\nCREATE TRIGGER %s AFTER %s\nWHEN %s\nBEGIN%s\nEND;\n", name, name, event, when, body)
	}
	trigger("conversation_tool_session_insert", "INSERT ON sessions", active, journal("NEW.id")+journalParents("NEW.id"))
	// Trashing and restoring republish the summary, as they do each message.
	trigger("conversation_tool_session_update", "UPDATE OF transcript_revision,deleted_at,started_at,ended_at ON sessions",
		changed("transcript_revision", "deleted_at", "started_at", "ended_at")+" AND "+active, journal("NEW.id"))
	trigger("conversation_tool_subagent_timing", "UPDATE OF started_at,ended_at ON sessions",
		changed("started_at", "ended_at")+" AND "+active, journalParents("NEW.id"))
	trigger("conversation_tool_call_outcome", "UPDATE OF observed_outcome ON tool_calls",
		changed("observed_outcome")+" AND "+active, journal("NEW.session_id"))
	trigger("conversation_tool_call_touches", "UPDATE OF repository_touches ON tool_calls",
		changed("repository_touches")+" AND "+active, journal("NEW.session_id"))
	// The usage policy can settle a stored session without rewriting it. The
	// session's change row is created by its first session change.
	trigger("conversation_tool_session_gap_insert", "INSERT ON conversation_session_changes",
		"NEW.gap!='' AND "+active, journal("NEW.session_id"))
	trigger("conversation_tool_session_gap_update", "UPDATE OF gap ON conversation_session_changes",
		changed("gap")+" AND "+active, journal("NEW.session_id"))
	// A deleted session publishes its own deletion and has no summary left.
	trigger("conversation_tool_session_delete", "DELETE ON sessions", "1", `
 DELETE FROM conversation_tool_changes WHERE session_id=OLD.id;`)
	trigger("conversation_tool_subagent_delete", "DELETE ON sessions", active, journalParents("OLD.id"))
	return sb.String()
}

// ensureConversationToolSchema installs the tool change journal and, on an
// active archive that predates it, journals the sessions already stored.
func ensureConversationToolSchema(ctx context.Context, tx *sql.Tx, deferBackfills bool) error {
	if _, err := tx.ExecContext(ctx, conversationToolSchemaSQL); err != nil {
		return err
	}
	if deferBackfills {
		return nil
	}
	active, err := ConversationExportActiveTx(ContextTransaction{Ctx: ctx, Tx: tx})
	if err != nil || !active {
		return err
	}
	return JournalConversationToolSessionsTx(ctx, tx)
}

// JournalConversationToolSessionsTx gives every session without a journal row
// its own journal revision, so a walk can page between any two of them.
// The triggers journal every later session, so later opens find nothing to add.
func JournalConversationToolSessionsTx(ctx context.Context, tx *sql.Tx) error {
	base, err := ArchiveJournalRevision(ctx, tx, ConversationToolRevisionKey, "conversation tool")
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO conversation_tool_changes(session_id,revision)
	 SELECT id,?+ROW_NUMBER() OVER (ORDER BY id) FROM sessions s
	 WHERE NOT EXISTS(SELECT 1 FROM conversation_tool_changes t WHERE t.session_id=s.id)`, base)
	if err != nil {
		return fmt.Errorf("journaling session tool summaries: %w", err)
	}
	added, err := result.RowsAffected()
	if err != nil || added == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES(?,?)
	 ON CONFLICT(key) DO UPDATE SET value=excluded.value`, ConversationToolRevisionKey, strconv.FormatInt(base+added, 10))
	return err
}
