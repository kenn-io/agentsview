package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// SkillInvocations preserves provider order and repeated uses. The archive
// stores direct uses on messages and tool-backed uses on their original calls.
type SkillInvocations []parser.SkillInvocation

func (s *SkillInvocations) Encode() string {
	if len(*s) == 0 {
		return ""
	}
	// Only strings and integers are encoded. Allow replacement of invalid
	// UTF-8 in provider text, as for other transcript fields.
	data, _ := json.Marshal(*s, jsontext.AllowInvalidUTF8(true)) //nolint:errchkjson // The type holds only strings and integers, and invalid UTF-8 is allowed, so this cannot fail; the linter cannot judge calls with options.
	return string(data)
}

func (s *SkillInvocations) Scan(src any) error {
	*s = nil
	var raw string
	switch v := src.(type) {
	case string:
		raw = v
	case []byte:
		raw = string(v)
	default:
		return fmt.Errorf("unexpected direct skills column %T", src)
	}
	if raw == "" {
		return nil
	}
	return json.Unmarshal([]byte(raw), s)
}

// PromptSkills groups each invocation with its user prompt, including
// prompts without timestamps. A session can start with an agent action.
type PromptSkills struct {
	PromptOrdinal *int             `json:"prompt_ordinal"`
	Skills        SkillInvocations `json:"skills"`
}

func promptSkills(turns []TurnRow, calls map[int64][]CallTiming) []PromptSkills {
	var groups []PromptSkills
	var group *PromptSkills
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
				groups = append(groups, PromptSkills{})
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
func DirectSkillAnalytics(ctx context.Context, q messageRowsQuerier, f AnalyticsFilter, sessions string, args []any) ([]SkillAnalyticsRow, error) {
	if len(CSVFilterValues(f.Model)) > 0 {
		return nil, nil
	}
	query := `SELECT m.session_id, m.direct_skills, m.timestamp, s.ts, s.agent, s.project
   FROM messages m JOIN (` + sessions + `) s ON s.id = m.session_id
   WHERE m.direct_skills <> '' AND ` + NotWithdrawnSQL("m")
	observeAnalyticsQuery(query)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying direct skills: %w", err)
	}
	defer rows.Close()
	var out []SkillAnalyticsRow
	for rows.Next() {
		var row SkillAnalyticsRow
		var skills SkillInvocations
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
