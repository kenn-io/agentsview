package conversationdb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/signals"
)

const ConversationToolChangeType = "tool_summary"

// conversationToolChangesTx lists the sessions journaled in (after, through],
// oldest first, up to limit, and reports whether more remain. Each change
// takes the session's current trash state and usage policy gap; the summary
// is attached afterwards from the same snapshot.
func conversationToolChangesTx(ctx context.Context, tx *sql.Tx, after, through int64, limit int) ([]db.ConversationChange, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.session_id,CAST(t.revision AS TEXT),s.deleted_at IS NOT NULL,
		 CASE WHEN EXISTS(SELECT 1 FROM conversation_session_changes c WHERE c.session_id=t.session_id AND c.gap='archive_content_excluded')
		  THEN 'archive_content_excluded' ELSE '' END
		FROM conversation_tool_changes t JOIN sessions s ON s.id=t.session_id
		WHERE t.revision > ? AND t.revision <= ? ORDER BY t.revision LIMIT ?`, after, through, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("reading session tool changes: %w", err)
	}
	defer rows.Close()
	var changes []db.ConversationChange
	for rows.Next() {
		change := db.ConversationChange{Type: ConversationToolChangeType}
		if err := rows.Scan(&change.SessionID, &change.Revision, &change.Deleted, &change.Gap); err != nil {
			return nil, false, err
		}
		changes = append(changes, change)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, err
	}
	if len(changes) > limit {
		return changes[:limit], true, nil
	}
	return changes, false, nil
}

// A read-only open does not migrate, so an archive last written by an older
// version has no journal to read.
func RequireConversationToolSchema(ctx context.Context, tx *sql.Tx) error {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='conversation_tool_changes')`).Scan(&present); err != nil {
		return err
	}
	if !present {
		return &db.SchemaUpgradeRequiredError{Table: "conversation_tool_changes", Column: "session_id"}
	}
	return nil
}

// AttachConversationToolSummaries computes the summary of each live tool
// summary change from the stored calls. A session under the usage storage
// policy keeps its gap and gets no summary: its calls were removed, so their
// absence is not a count of zero.
func AttachConversationToolSummaries(ctx context.Context, tx *sql.Tx, changes []db.ConversationChange, now time.Time, repositories bool) error {
	var ids []string
	for _, change := range changes {
		if change.Type == ConversationToolChangeType && !change.Deleted && change.Gap == "" {
			ids = append(ids, change.SessionID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	sessions := make(map[string]*db.Session, len(ids))
	rows, err := tx.QueryContext(ctx, `SELECT id,started_at,ended_at FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var session db.Session
		if err := rows.Scan(&session.ID, &session.StartedAt, &session.EndedAt); err != nil {
			return err
		}
		sessions[session.ID] = &session
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	direct := make(map[string][]string)
	rows, err = tx.QueryContext(ctx, `SELECT session_id, direct_skills FROM messages
 WHERE direct_skills <> '' AND session_id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var uses db.SkillInvocations
		if err := rows.Scan(&id, &uses); err != nil {
			return err
		}
		for _, use := range uses {
			if name := strings.TrimSpace(use.SkillName); name != "" {
				direct[id] = append(direct[id], name)
			}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	type call struct {
		row     db.CallRow
		outcome string
	}
	calls := make(map[string][]call, len(ids))
	allRefs := make(map[string][]export.ProjectReference)
	refsBySession := make(map[string][]export.ProjectReference)
	touchColumn, order := "NULL", ""
	if repositories {
		touchColumn = "tc.repository_touches"
		order = " ORDER BY " + projectdb.RepositoryTouchOrderSQL("tc")
	}
	rows, err = tx.QueryContext(ctx, `SELECT tc.session_id,tc.category,
		 CASE WHEN `+db.NotWithdrawnSQL("m")+` THEN TRIM(COALESCE(tc.skill_name,'')) ELSE '' END,
		 COALESCE(tc.observed_outcome,''),
		 tc.message_id,tc.tool_name,COALESCE(tc.tool_use_id,''),
		 tc.subagent_session_id,`+db.ToolExecutionStartedSQL+`,`+db.ToolExecutionCompletedSQL+`,s_sub.started_at,s_sub.ended_at,`+touchColumn+`
		FROM tool_calls tc
		JOIN messages m ON m.id = tc.message_id
		LEFT JOIN sessions s_sub ON s_sub.id = tc.subagent_session_id
		WHERE tc.session_id IN (SELECT value FROM json_each(?))`+order, string(encoded))
	if err != nil {
		return fmt.Errorf("reading session tool calls: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c call
		var sessionID, skill string
		var executionStart, executionEnd, subagentStart, subagentEnd, touches sql.NullString
		if err := rows.Scan(&sessionID, &c.row.Category, &skill, &c.outcome,
			&c.row.MessageID, &c.row.ToolName, &c.row.ToolUseID, &c.row.SubagentSessionID,
			&executionStart, &executionEnd, &subagentStart, &subagentEnd, &touches); err != nil {
			return err
		}
		if skill != "" {
			c.row.SkillName = &skill
		}
		c.row.ExecutionStart, c.row.ExecutionEnd = executionStart.String, executionEnd.String
		c.row.SubagentStart, c.row.SubagentEnd = subagentStart.String, subagentEnd.String
		calls[sessionID] = append(calls[sessionID], c)
		if touches.Valid {
			refs, err := projectdb.DecodeArtifactRepositoryTouches(touches.String)
			if err != nil {
				return err
			}
			allRefs[sessionID] = append(allRefs[sessionID], refs...)
		}
	}
	for sessionID, refs := range allRefs {
		seen := map[string]bool{}
		for _, shell := range []bool{false, true} {
			for _, ref := range refs {
				if ref.Shell != shell || ref.Identity == nil || seen[ref.Identity.Key] {
					continue
				}
				seen[ref.Identity.Key] = true
				if shell {
					// Command text names a repository without proving work there.
					ref.Resolution = export.ProjectResolutionAmbiguous
				}
				ref.ReadOnly, ref.Shell = false, false
				refsBySession[sessionID] = append(refsBySession[sessionID], ref)
			}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for i := range changes {
		change := &changes[i]
		session := sessions[change.SessionID]
		if change.Type != ConversationToolChangeType || change.Deleted || change.Gap != "" || session == nil {
			continue
		}
		sessionCalls := calls[change.SessionID]
		callRows := make([]db.CallRow, len(sessionCalls))
		for j, c := range sessionCalls {
			callRows[j] = c.row
		}
		// Session timing measures the intervals, so these durations match the
		// session's timing view.
		timing := &db.SessionTiming{Running: session.EndedAt == nil || *session.EndedAt == ""}
		intervals := db.AssembleTurnActivity(timing, session, nil, callRows, now)
		summary := &db.ConversationToolSummary{DurationMs: timing.ToolDurationMs, Categories: []db.ConversationToolCategory{}, Skills: []db.ConversationSkillUse{}}
		categories := map[string]db.ConversationToolCategory{}
		skills := map[string]int{}
		for _, name := range direct[change.SessionID] {
			skills[name]++
		}
		for _, total := range timing.ByCategory {
			categories[total.Category] = db.ConversationToolCategory{Category: total.Category, Calls: total.CallCount, DurationMs: total.DurationMs}
		}
		observed, errored, timed := signals.SeenPatches{}, signals.SeenPatches{}, signals.SeenPatches{}
		for j, c := range sessionCalls {
			row := c.row
			category := categories[row.Category]
			if c.outcome == "errored" && !errored.Duplicate(row.MessageID, row.ToolName, row.ToolUseID) {
				category.Errored++
			}
			switch c.outcome {
			case "errored", "empty", "content":
				if !observed.Duplicate(row.MessageID, row.ToolName, row.ToolUseID) {
					category.Observed++
				}
			}
			if intervals[j] != nil && !timed.Duplicate(row.MessageID, row.ToolName, row.ToolUseID) {
				category.Timed++
			}
			categories[row.Category] = category
			if row.SkillName != nil {
				skills[*row.SkillName]++
			}
		}
		for _, category := range categories {
			summary.Categories = append(summary.Categories, category)
		}
		slices.SortFunc(summary.Categories, func(a, b db.ConversationToolCategory) int { return strings.Compare(a.Category, b.Category) })
		for name, count := range skills {
			summary.Skills = append(summary.Skills, db.ConversationSkillUse{Name: name, Calls: count})
		}
		slices.SortFunc(summary.Skills, func(a, b db.ConversationSkillUse) int { return strings.Compare(a.Name, b.Name) })
		change.ToolSummary = summary
		if repositories {
			change.Repositories = append([]export.ProjectReference{}, refsBySession[change.SessionID]...)
		}
	}
	return nil
}
