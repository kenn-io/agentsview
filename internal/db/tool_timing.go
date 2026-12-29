package db

// SessionTiming is the payload of GET /api/v1/sessions/{id}/timing.
// All durations are in milliseconds. *int64 fields are null when the
// underlying execution interval is unknown or incomplete.
type SessionTiming struct {
	PromptSkills    []PromptSkills  `json:"prompt_skills,omitempty"`
	SessionID       string          `json:"session_id"`
	TotalDurationMs int64           `json:"total_duration_ms"`
	ToolDurationMs  int64           `json:"tool_duration_ms"`
	TurnCount       int             `json:"turn_count"`
	ToolCallCount   int             `json:"tool_call_count"`
	SubagentCount   int             `json:"subagent_count"`
	SlowestCall     *CallTiming     `json:"slowest_call"`
	ByCategory      []CategoryTotal `json:"by_category"`
	Turns           []TurnTiming    `json:"turns"`
	Running         bool            `json:"running"`
	Activity        []TurnActivity  `json:"activity"`
	ActivityTotals  ActivityTotals  `json:"activity_totals"`
}

type CategoryTotal struct {
	Category   string `json:"category"`
	DurationMs int64  `json:"duration_ms"`
	CallCount  int    `json:"call_count"`
}

type TurnTiming struct {
	MessageID       int64        `json:"message_id"`
	Ordinal         int          `json:"ordinal"` // for ui.scrollToOrdinal
	StartedAt       string       `json:"started_at"`
	DurationMs      *int64       `json:"duration_ms"`
	PrimaryCategory string       `json:"primary_category"`
	Calls           []CallTiming `json:"calls"`
}

type CallTiming struct {
	CallIndex         int     `json:"call_index"`
	ToolUseID         string  `json:"tool_use_id"`
	ToolName          string  `json:"tool_name"`
	Category          string  `json:"category"`
	SkillName         *string `json:"skill_name,omitempty"`
	SubagentSessionID *string `json:"subagent_session_id,omitempty"`
	DurationMs        *int64  `json:"duration_ms"`
	IsParallel        bool    `json:"is_parallel"`
	InputPreview      string  `json:"input_preview"`
}

// TurnRow is the per-message timing row returned by the per-turn SQL
// query. Both SQLite and PG mirrors scan into this shape and pass slices
// to AssembleTiming.
type TurnRow struct {
	DirectSkills     SkillInvocations
	MessageID        int64
	Ordinal          int64
	Timestamp        string
	HasToolUse       bool
	DurationMs       *int64
	Role             string
	IsSystem         bool
	IsSystemPrefixed bool
	SourceSubtype    string
	ContentLength    int
}

// CallRow is the per-tool_call row returned by the per-call SQL query.
// All backends pass raw execution evidence to AssembleTiming.
type CallRow struct {
	MessageID         int64
	CallIndex         int
	ToolUseID         string
	ToolName          string
	Category          string
	SkillName         *string
	SubagentSessionID *string
	InputJSON         string
	FilePath          string
	ExecutionStart    string
	ExecutionEnd      string
	SubagentStart     string
	SubagentEnd       string
}

// The first started and the last finished execution event of tool call tc on
// message m. Both are empty when the agent recorded no execution events.
const (
	ToolExecutionStartedSQL = `(
		    SELECT tre.timestamp
		    FROM tool_result_events tre
		    WHERE tre.session_id = tc.session_id
		      AND tre.tool_call_message_ordinal = m.ordinal
		      AND tre.call_index = tc.call_index
		      AND tre.source = 'tool_execution'
		      AND tre.status = 'started'
		      AND NULLIF(tre.timestamp, '') IS NOT NULL
		    ORDER BY tre.event_index ASC
		    LIMIT 1
		  )`
	ToolExecutionCompletedSQL = `(
		    SELECT tre.timestamp
		    FROM tool_result_events tre
		    WHERE tre.session_id = tc.session_id
		      AND tre.tool_call_message_ordinal = m.ordinal
		      AND tre.call_index = tc.call_index
		      AND tre.source = 'tool_execution'
		      AND tre.status IN ('completed', 'errored')
		      AND NULLIF(tre.timestamp, '') IS NOT NULL
		    ORDER BY tre.event_index DESC
		    LIMIT 1
		  )`
)
