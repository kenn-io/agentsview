package analyticsdb

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func promptSkills(turns []db.TurnRow, calls map[int64][]db.CallTiming) []db.PromptSkills {
	var groups []db.PromptSkills
	var group *db.PromptSkills
	promptOrdinal := -1
	for _, m := range turns {
		if m.Role == "user" && !m.IsSystem && !m.IsSystemPrefixed && m.ContentLength > 0 &&
			m.SourceSubtype != parser.SourceSubtypeToolResult && m.SourceSubtype != parser.SourceSubtypeHarnessMessage {
			promptOrdinal = int(m.Ordinal)
			group = nil
		}
		add := func(skill parser.SkillInvocation) {
			skill.SkillName = strings.TrimSpace(skill.SkillName)
			if skill.SkillName == "" {
				return
			}
			if skill.Timestamp == "" {
				skill.Timestamp = m.Timestamp
			}
			if group == nil {
				groups = append(groups, db.PromptSkills{})
				group = &groups[len(groups)-1]
				if promptOrdinal >= 0 {
					group.PromptOrdinal = new(promptOrdinal)
				}
			}
			group.Skills = append(group.Skills, skill)
		}
		// A trailing command can share the preceding assistant message.
		// Keep provider order, placing only later uses after its calls.
		trailing := len(m.DirectSkills)
		for i, skill := range m.DirectSkills {
			if m.Timestamp != "" && timestampAfter(skill.Timestamp, m.Timestamp) {
				trailing = i
				break
			}
			add(skill)
		}
		for _, call := range calls[m.MessageID] {
			if call.SkillName != nil {
				add(parser.SkillInvocation{
					SkillName: *call.SkillName,
					ToolCall: &parser.SkillToolCall{
						MessageOrdinal: int(m.Ordinal),
						CallIndex:      call.CallIndex,
						ToolUseID:      call.ToolUseID,
					},
				})
			}
		}
		for _, skill := range m.DirectSkills[trailing:] {
			add(skill)
		}
	}
	return groups
}

// DirectSkillAnalytics reads only messages with direct invocations. Filter
// their recorded times independently of the prompt, which can arrive later.
// Direct invocations have no model, even when attached to an agent reply.
func DirectSkillAnalytics(ctx context.Context, q db.MessageRowsQuerier, f db.AnalyticsFilter, sessions string, args []any) ([]SkillAnalyticsRow, error) {
	if len(db.CSVFilterValues(f.Model)) > 0 {
		return nil, nil
	}
	query := `SELECT m.session_id, m.direct_skills, m.timestamp, s.ts, s.agent, s.project
   FROM messages m JOIN (` + sessions + `) s ON s.id = m.session_id
   WHERE m.direct_skills <> '' AND ` + db.NotWithdrawnSQL("m")
	observeAnalyticsQuery(query)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying direct skills: %w", err)
	}
	defer rows.Close()
	var out []SkillAnalyticsRow
	for rows.Next() {
		var row SkillAnalyticsRow
		var skills db.SkillInvocations
		var ts, start sql.NullString
		if err := rows.Scan(&row.SessionID, &skills, &ts, &start, &row.Agent, &row.Project); err != nil {
			return nil, err
		}
		for _, skill := range skills {
			row.SkillName = strings.TrimSpace(skill.SkillName)
			if row.SkillName == "" {
				continue
			}
			var keep bool
			row.LastUsedAt, row.Date, keep = f.ResolveSkillRowTime(cmp.Or(skill.Timestamp, ts.String), start.String)
			if keep {
				row.Count = 1
				out = append(out, row)
			}
		}
	}
	return out, rows.Err()
}
