package db

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/searchtext"

	"golang.org/x/sync/errgroup"

	"go.kenn.io/agentsview/internal/lockctx"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

// ErrInvalidCursor is returned when a cursor cannot be decoded or verified.
var ErrInvalidCursor = errors.New("invalid cursor")

// ErrSessionExcluded is returned by UpsertSession when the
// session was permanently deleted by the user. Callers should
// skip any follow-up writes (messages, tool_calls) for this session.
var ErrSessionExcluded = errors.New("session excluded")

// ErrSessionTrashed reports an exact session ID currently in the trash.
// Upload/import callers should surface a conflict instead of overwriting it.
var ErrSessionTrashed = errors.New("session trashed")

// legacyDeletionCauseSourceMissing identifies rows written before source
// availability was separated from user deletion. It is used only to migrate
// or copy an older archive without preserving the accidental trash state.
const legacyDeletionCauseSourceMissing = "source_missing"

// subagentParentRepairQueueStateKey is the temporary JSON queue used by early
// builds of the nested-hierarchy change. RepairQueuedSubagentParents migrates
// it into subagent_parent_repair_queue before processing queued children.
const subagentParentRepairQueueStateKey = "subagent_parent_repair_queue_v1"

// sessionBaseCols is the column list for standard session queries
// (list, get). Keep in sync with scanSessionRow.
const sessionBaseCols = `id, project, machine, agent,
	agent_label, entrypoint, session_kind,
	first_message, COALESCE(display_name, session_name) AS display_name, started_at, ended_at,
	message_count, user_message_count,
	parent_session_id, relationship_type,
	total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens,
	is_automated,
	tool_failure_signal_count, tool_retry_count,
	edit_churn_count, consecutive_failure_max,
	outcome, outcome_confidence,
	ended_with_role, final_failure_streak,
	signals_pending_since,
	compaction_count, mid_task_compaction_count,
	context_pressure_max,
	health_score, health_grade,
	has_tool_calls, has_context_data,
	secret_leak_count, secrets_rules_version,
	friction_count, friction_rules_version, friction_hash,
	quality_signal_version,
	short_prompt_count, unstructured_start,
	missing_success_criteria_count,
	missing_verification_count, duplicate_prompt_count,
	no_code_context_count, runaway_tool_loop_count,
	data_version,
	cwd, git_branch, source_session_id, forked_from_session_id, source_version,
	group_key, transcript_fidelity,
	parser_malformed_lines, is_truncated,
	deleted_at, termination_status, transcript_revision, created_at,
	EXISTS (
		SELECT 1 FROM session_project_assignments spa
		WHERE spa.session_id = sessions.id AND spa.inherited = 0
	) AS project_assigned,
	pr_links, ` + sessionLabelsSelectSQL + `,
	spawn_linked`

// sessionLabelsSelectSQL reads a session's labels as a sorted JSON array.
// The correlated lookup seeks the session_labels primary key.
const sessionLabelsSelectSQL = `(
		SELECT json_group_array(label) FROM (
			SELECT sl.label FROM session_labels sl
			WHERE sl.session_id = sessions.id ORDER BY sl.label
		)
	) AS labels`

// sessionPruneCols extends sessionBaseCols with file metadata
// needed by FindPruneCandidates.
const sessionPruneCols = `id, project, machine, agent,
	agent_label, entrypoint, session_kind,
	first_message, COALESCE(display_name, session_name) AS display_name, started_at, ended_at,
	message_count, user_message_count,
	parent_session_id, relationship_type,
	total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens,
	is_automated,
	tool_failure_signal_count, tool_retry_count,
	edit_churn_count, consecutive_failure_max,
	outcome, outcome_confidence,
	ended_with_role, final_failure_streak,
	signals_pending_since,
	compaction_count, mid_task_compaction_count,
	context_pressure_max,
	health_score, health_grade,
	has_tool_calls, has_context_data,
	secret_leak_count, secrets_rules_version,
	friction_count, friction_rules_version, friction_hash,
	quality_signal_version,
	short_prompt_count, unstructured_start,
	missing_success_criteria_count,
	missing_verification_count, duplicate_prompt_count,
	no_code_context_count, runaway_tool_loop_count,
	data_version,
	cwd, git_branch, source_session_id, forked_from_session_id, source_version,
	group_key, transcript_fidelity,
	parser_malformed_lines, is_truncated,
	deleted_at, termination_status, transcript_revision,
	file_path, file_size, file_mtime, created_at,
	pr_links, ` + sessionLabelsSelectSQL

// sessionFullCols includes all columns for a complete session record.
const sessionFullCols = sessionFullColsBeforeParent + "parent_session_id" + sessionFullColsAfterParent

const sessionFullColsBeforeParent = `id, project, machine, agent,
	agent_label, entrypoint, session_kind,
	first_message, display_name, session_name, started_at, ended_at,
	message_count, user_message_count,
`

const sessionFullColsAfterParent = `, parser_parent_session_id, ` + "relationship_type" + sessionFullColsAfterRelationship

const sessionFullColsAfterRelationship = `,
	total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens,
	is_automated,
	tool_failure_signal_count, tool_retry_count,
	edit_churn_count, consecutive_failure_max,
	outcome, outcome_confidence,
	ended_with_role, final_failure_streak,
	signals_pending_since,
	compaction_count, mid_task_compaction_count,
	context_pressure_max,
	health_score, health_grade,
	has_tool_calls, has_context_data,
	secret_leak_count, secrets_rules_version,
	friction_count, friction_rules_version, friction_hash,
	quality_signal_version,
	short_prompt_count, unstructured_start,
	missing_success_criteria_count,
	missing_verification_count, duplicate_prompt_count,
	no_code_context_count, runaway_tool_loop_count,
	data_version,
	cwd, git_branch, source_session_id, forked_from_session_id, source_version,
	group_key, transcript_fidelity,
	parser_malformed_lines, is_truncated,
	last_write_incremental, grok_legacy_turns,
	deleted_at, deletion_cause, source_missing_at, trash_includes_codex_pages,
	termination_status, file_path, file_size, file_mtime,
	next_ordinal, last_entry_uuid,
	file_inode, file_device,
	file_hash, local_modified_at, transcript_revision, created_at,
	EXISTS (
		SELECT 1 FROM session_project_assignments spa
		WHERE spa.session_id = sessions.id AND spa.inherited = 0
	) AS project_assigned,
	pr_links, ` + sessionLabelsSelectSQL + `,
	parser_relationship_type, relationship_inferred, spawn_linked`

// sessionMirrorCols also marks sessions that follow a parent's project as
// assigned, because mirrors use the mark to exclude them from folder rules.
var sessionMirrorCols = strings.Replace(sessionFullCols, " AND spa.inherited = 0", "", 1)

const (
	// DefaultSessionLimit is the default number of sessions returned.
	DefaultSessionLimit = 200
	// MaxSessionLimit is the maximum number of sessions returned.
	MaxSessionLimit = 500
)

// rowScanner is satisfied by both *sql.Row and *sql.Rows,
// allowing a single scan helper for both.
type rowScanner = interface {
	Scan(dest ...any) error
}

// scanSessionRow scans sessionBaseCols into a Session.
func scanSessionRow(rs rowScanner) (Session, error) {
	return scanSessionRowWithSource(rs, false)
}

// scanSessionRowWithSource scans sessionBaseCols and an optional trailing
// source metadata into a Session.
func scanSessionRowWithSource(rs rowScanner, includeSource bool) (Session, error) {
	var s Session
	targets := []any{
		&s.ID, &s.Project, &s.Machine, &s.Agent,
		&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
		&s.FirstMessage, &s.DisplayName, &s.StartedAt, &s.EndedAt,
		&s.MessageCount, &s.UserMessageCount,
		&s.ParentSessionID, &s.RelationshipType,
		&s.TotalOutputTokens, &s.PeakContextTokens,
		&s.HasTotalOutputTokens, &s.HasPeakContextTokens,
		&s.IsAutomated,
		&s.ToolFailureSignalCount, &s.ToolRetryCount,
		&s.EditChurnCount, &s.ConsecutiveFailureMax,
		&s.Outcome, &s.OutcomeConfidence,
		&s.EndedWithRole, &s.FinalFailureStreak,
		&s.SignalsPendingSince,
		&s.CompactionCount, &s.MidTaskCompactionCount,
		&s.ContextPressureMax,
		&s.HealthScore, &s.HealthGrade,
		&s.HasToolCalls, &s.HasContextData,
		&s.SecretLeakCount, &s.SecretsRulesVersion,
		&s.FrictionCount, &s.FrictionRulesVersion, &s.FrictionHash,
		&s.QualitySignalVersion,
		&s.ShortPromptCount, &s.UnstructuredStart,
		&s.MissingSuccessCriteriaCount,
		&s.MissingVerificationCount, &s.DuplicatePromptCount,
		&s.NoCodeContextCount, &s.RunawayToolLoopCount,
		&s.DataVersion,
		&s.Cwd, &s.GitBranch,
		&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion,
		&s.GroupKey, &s.TranscriptFidelity,
		&s.ParserMalformedLines, &s.IsTruncated,
		&s.DeletedAt, &s.TerminationStatus,
		&s.TranscriptRevision, &s.CreatedAt, &s.ProjectAssigned,
		prLinksColumn{&s.PRLinks},
		labelsColumn{&s.Labels},
		&s.spawnLinked,
	}
	if includeSource {
		targets = append(targets, &s.FilePath, &s.FileSize, &s.LocalModifiedAt)
	}
	err := rs.Scan(targets...)
	return s, err
}

// Version 6 stores per-call tool observations for effectiveness rates.
// Version 7 stops calls without retained input from counting as retries.
// Version 8 skips token-drop compaction heuristics on stateless direct-api
// sessions and adds 2026 model context windows.
// Version 9 excludes Codex patch presentation rows from compaction windows.
// Version 10 stops session commands and ticket lookups from counting as short
// task starts.
// Version 11 counts each multi-file patch once in health and tool observations.
// Version 12 counts a failed agent in a mixed Codex wait reply.
// Version 13 counts OpenCode multi-file patches once and recognizes shell reads.
// Version 14 updates context windows, tool failures, compactions, and recoveries.
// Version 15 excludes tool calls from rewound turns.
const CurrentQualitySignalVersion = 15

// QualitySignals groups persisted deterministic quality-signal
// columns for API callers while keeping the database representation
// scalar and aggregation-friendly.
type QualitySignals struct {
	Version                     int  `json:"version"`
	ShortPromptCount            int  `json:"short_prompt_count"`
	UnstructuredStart           bool `json:"unstructured_start"`
	MissingSuccessCriteriaCount int  `json:"missing_success_criteria_count"`
	MissingVerificationCount    int  `json:"missing_verification_count"`
	DuplicatePromptCount        int  `json:"duplicate_prompt_count"`
	NoCodeContextCount          int  `json:"no_code_context_count"`
	RunawayToolLoopCount        int  `json:"runaway_tool_loop_count"`
}

// StoredQualitySignals returns the grouped API view of persisted
// deterministic quality-signal columns. Version 0 means the row has
// not gone through the Phase 3 signal write/backfill path yet.
func (s Session) StoredQualitySignals() *QualitySignals {
	if s.QualitySignals != nil {
		return s.QualitySignals
	}
	if s.QualitySignalVersion <= 0 {
		return nil
	}
	return &QualitySignals{
		Version:                     s.QualitySignalVersion,
		ShortPromptCount:            s.ShortPromptCount,
		UnstructuredStart:           s.UnstructuredStart,
		MissingSuccessCriteriaCount: s.MissingSuccessCriteriaCount,
		MissingVerificationCount:    s.MissingVerificationCount,
		DuplicatePromptCount:        s.DuplicatePromptCount,
		NoCodeContextCount:          s.NoCodeContextCount,
		RunawayToolLoopCount:        s.RunawayToolLoopCount,
	}
}

// ApplyQualitySignals maps the grouped API representation back to the
// scalar persistence fields used internally.
func (s *Session) ApplyQualitySignals(qs *QualitySignals) {
	s.QualitySignals = qs
	if qs == nil {
		s.QualitySignalVersion = 0
		s.ShortPromptCount = 0
		s.UnstructuredStart = false
		s.MissingSuccessCriteriaCount = 0
		s.MissingVerificationCount = 0
		s.DuplicatePromptCount = 0
		s.NoCodeContextCount = 0
		s.RunawayToolLoopCount = 0
		return
	}
	s.QualitySignalVersion = qs.Version
	s.ShortPromptCount = qs.ShortPromptCount
	s.UnstructuredStart = qs.UnstructuredStart
	s.MissingSuccessCriteriaCount = qs.MissingSuccessCriteriaCount
	s.MissingVerificationCount = qs.MissingVerificationCount
	s.DuplicatePromptCount = qs.DuplicatePromptCount
	s.NoCodeContextCount = qs.NoCodeContextCount
	s.RunawayToolLoopCount = qs.RunawayToolLoopCount
}

// MarshalJSON exposes quality signals as a grouped optional object
// without leaking the scalar persistence columns into the API.
func (s Session) MarshalJSON() ([]byte, error) {
	type sessionAlias Session
	return json.Marshal(struct {
		sessionAlias   `json:",inline"`
		QualitySignals *QualitySignals `json:"quality_signals,omitempty"`
	}{
		sessionAlias:   sessionAlias(s),
		QualitySignals: s.StoredQualitySignals(),
	})
}

// UnmarshalJSON accepts the grouped API quality_signals object and
// restores the scalar fields used by service and persistence code.
func (s *Session) UnmarshalJSON(data []byte) error {
	type sessionAlias Session
	var v struct {
		sessionAlias   `json:",inline"`
		QualitySignals *QualitySignals `json:"quality_signals"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = Session(v.sessionAlias)
	s.ApplyQualitySignals(v.QualitySignals)
	return nil
}

// Session represents a row in the sessions table.
//
//nolint:recvcheck // Value encoding and pointer decoding intentionally implement distinct interfaces.
type Session struct {
	BumpLocalModifiedAt bool `json:"-"`
	activityAt          string
	RecordedProject     bool `json:"-"`
	// WebURL is a client-derived browser link, never persisted.
	WebURL  string `json:"web_url,omitempty"`
	ID      string `json:"id"`
	Project string `json:"project"`
	Machine string `json:"machine"`
	// SourceMachines lists contributing hosted device identities, derived on read.
	SourceMachines        []string `json:"source_machines,omitempty" doc:"Contributing hosted device machine IDs; omitted for sessions without hosted provenance."`
	Agent                 string   `json:"agent"`
	AgentLabel            string   `json:"agent_label,omitempty"`
	Entrypoint            string   `json:"entrypoint,omitempty"`
	SessionKind           string   `json:"session_kind,omitempty"`
	FirstMessage          *string  `json:"first_message"`
	DisplayName           *string  `json:"display_name,omitempty"`
	SessionName           *string  `json:"-"`
	StartedAt             *string  `json:"started_at"`
	EndedAt               *string  `json:"ended_at"`
	MessageCount          int      `json:"message_count"`
	UserMessageCount      int      `json:"user_message_count"`
	ParentSessionIDs      []string `json:"parent_session_ids,omitempty"`
	ParentSessionID       *string  `json:"parent_session_id,omitempty"`
	ParserParentSessionID *string  `json:"-"`
	// Relationship provenance is unexported so parser output digests and
	// JSON ignore it. Ingest records parserRelationshipType and
	// relationshipInferred; SQLite reads fill relationshipInferred,
	// storedParserRelationshipType, and spawnLinked.
	parserRelationshipType       *string
	relationshipInferred         *bool
	storedParserRelationshipType *string
	spawnLinked                  bool
	RelationshipType             string `json:"relationship_type,omitempty"`
	TotalOutputTokens            int    `json:"total_output_tokens"`
	PeakContextTokens            int    `json:"peak_context_tokens"`
	HasTotalOutputTokens         bool   `json:"has_total_output_tokens"`
	HasPeakContextTokens         bool   `json:"has_peak_context_tokens"`
	IsAutomated                  bool   `json:"is_automated"`

	// Session signals (computed from messages/tool_calls).
	ToolFailureSignalCount int      `json:"tool_failure_signal_count"`
	ToolRetryCount         int      `json:"tool_retry_count"`
	EditChurnCount         int      `json:"edit_churn_count"`
	ConsecutiveFailureMax  int      `json:"consecutive_failure_max"`
	Outcome                string   `json:"outcome"`
	OutcomeConfidence      string   `json:"outcome_confidence"`
	EndedWithRole          string   `json:"ended_with_role"`
	FinalFailureStreak     int      `json:"final_failure_streak"`
	SignalsPendingSince    *string  `json:"signals_pending_since,omitempty"`
	CompactionCount        int      `json:"compaction_count"`
	MidTaskCompactionCount int      `json:"mid_task_compaction_count"`
	ContextPressureMax     *float64 `json:"context_pressure_max,omitempty"`
	HealthScore            *int     `json:"health_score,omitempty"`
	HealthGrade            *string  `json:"health_grade,omitempty"`
	// QualitySignals mirrors the scalar persistence fields below for API
	// schema and JSON transport.
	QualitySignals      *QualitySignals `json:"quality_signals,omitempty"`
	HasToolCalls        bool            `json:"-"`
	HasContextData      bool            `json:"-"`
	SecretLeakCount     int             `json:"secret_leak_count"`
	SecretsRulesVersion string          `json:"-"`
	// Friction summary columns stay out of the session API payload.
	FrictionCount               int    `json:"-"`
	FrictionRulesVersion        string `json:"-"`
	FrictionHash                string `json:"-"`
	QualitySignalVersion        int    `json:"-"`
	ShortPromptCount            int    `json:"-"`
	UnstructuredStart           bool   `json:"-"`
	MissingSuccessCriteriaCount int    `json:"-"`
	MissingVerificationCount    int    `json:"-"`
	DuplicatePromptCount        int    `json:"-"`
	NoCodeContextCount          int    `json:"-"`
	RunawayToolLoopCount        int    `json:"-"`
	DataVersion                 int    `json:"-"`
	Cwd                         string `json:"cwd,omitempty"`
	StartCwd                    string `json:"-"`
	GitBranch                   string `json:"git_branch,omitempty"`
	ProjectAssigned             bool   `json:"project_assigned,omitempty"`
	// PRLinks lists pull or merge requests from structured records and retained
	// user prompts. A prompt mention does not establish active work.
	// Always serialized, as [] when empty, so a client merging a fresh
	// response over a cached one drops cleared values.
	PRLinks []PRLink `json:"pr_links" required:"false"`
	// Labels are user- or tool-supplied tags. They are stored apart from
	// parsed transcript data, so a reparse or resync never changes them.
	// Always serialized, as [] when empty, like PRLinks.
	Labels []string `json:"labels" required:"false"`
	// Models lists the distinct models recorded on the session's messages or usage events,
	// sorted. Set on list pages only; omitted elsewhere.
	Models               []string `json:"models,omitempty"`
	SourceSessionID      string   `json:"source_session_id,omitempty"`
	ForkedFromSessionID  string   `json:"forked_from_session_id,omitempty"`
	SourceVersion        string   `json:"source_version,omitempty"`
	GroupKey             string   `json:"group_key,omitempty"`
	TranscriptFidelity   string   `json:"transcript_fidelity,omitempty"`
	ParserMalformedLines int      `json:"parser_malformed_lines,omitzero"`
	IsTruncated          bool     `json:"is_truncated,omitzero"`

	DeletedAt               *string `json:"deleted_at,omitempty"`
	TrashIncludesCodexPages bool    `json:"-"`
	DeletionCause           *string `json:"-"`
	SourceMissingAt         *string `json:"-"`
	TerminationStatus       *string `json:"termination_status,omitempty"`
	FilePath                *string `json:"file_path,omitempty"`
	FileSize                *int64  `json:"file_size,omitempty"`
	FileMtime               *int64  `json:"file_mtime,omitempty"`
	NextOrdinal             int     `json:"-"`
	LastEntryUUID           *string `json:"-"`
	// ClaudeLinearParse is SQLite-only sync bookkeeping: whether the
	// Claude full parser fell back to linear processing for this file
	// (nil = unknown/legacy or non-Claude). Linearity is monotonic
	// across appends, so the incremental parser skips fork detection
	// for linear-bound transcripts. Not pushed to replicas.
	ClaudeLinearParse *bool `json:"-"`
	grokLegacyTurns   int
	// LastWriteIncremental is SQLite-only sync bookkeeping (like
	// NextOrdinal): true when the last write to this row went through
	// the incremental-append path (updateSessionIncrementalTx) instead
	// of a full re-normalization (upsertSessionArgs, which always resets
	// it to false). It is consumed only by parse-diff to classify benign
	// incremental-vs-full skew and is json:"-" so it never leaks through
	// the HTTP session API. Deliberately not pushed to replicas: their
	// push column lists omit the whole sync-bookkeeping cluster.
	LastWriteIncremental bool    `json:"-"`
	FileInode            *int64  `json:"file_inode,omitempty"`
	FileDevice           *int64  `json:"file_device,omitempty"`
	FileHash             *string `json:"file_hash,omitempty"`
	LocalModifiedAt      *string `json:"local_modified_at,omitempty"`
	TranscriptRevision   *string `json:"transcript_revision,omitempty"`
	CreatedAt            string  `json:"created_at"`

	// PreserveSessionName is transient write intent. Parser write paths set it
	// when a provider supplied no authoritative title signal, so an upsert
	// retains an existing session_name while a new row can still use the
	// parser's fallback name.
	PreserveSessionName bool `json:"-"`

	// PreserveStoredAutomation is transient write intent set by the usage-only
	// projection when metadata cannot reclassify a one-turn session.
	PreserveStoredAutomation bool `json:"-"`
	// acceptedPlanPrompt is transient write intent: the session's first prompt
	// is one a person started by accepting a plan, so the built-in automation
	// patterns skip its first-message preview. The stored source_subtype of
	// that message keeps the fact across audits.
	acceptedPlanPrompt bool
	// UsageAutomationProjected keeps repeated projections from treating the
	// prompt they already discarded as missing classification evidence.
	UsageAutomationProjected bool `json:"-"`

	// LaunchedRuns is transient write intent: the runs this session's
	// transcript shows it started. A write saves each as the run's launcher
	// link unless the run already has one.
	LaunchedRuns []string `json:"-"`
}

// SessionCursor is the opaque pagination token. EndedAt carries the
// recent-activity value for the default sort (and legacy cursors); Sort/Desc/
// Value generalize keyset pagination to any --sort column. New fields are
// additive so cursors minted before they existed still decode as recent.
type SessionCursor struct {
	EndedAt string `json:"e"`
	ID      string `json:"i"`
	Total   int    `json:"t,omitempty"`
	// Sort is the sort key the cursor was minted under ("" = legacy recent).
	Sort string `json:"k,omitempty"`
	// Desc is the direction the cursor was minted under.
	Desc bool `json:"d,omitempty"`
	// Value is the sort column's value for the page's last row, encoded as a
	// string and re-typed per the sort's kind when comparing.
	Value string `json:"v,omitempty"`
	// Keys carries one keyset term per column for multi-key sorts. When present
	// it is authoritative; the single-key Sort/Desc/Value (and EndedAt) fields
	// are only populated for single-key sorts so older readers still decode.
	Keys []SessionCursorKey `json:"ks,omitempty"`
}

// SessionCursorKey is one column's keyset term inside a multi-key cursor: the
// sort key it was minted under, its direction, and the page's last-row value
// (re-typed per the sort's kind when comparing).
type SessionCursorKey struct {
	Sort  string `json:"k"`
	Desc  bool   `json:"d,omitempty"`
	Value string `json:"v,omitempty"`
}

// resolvedKeys returns the cursor's keyset terms, synthesizing the single-key
// list from the legacy fields when the multi-key Keys slice is absent. A cursor
// with neither Keys nor Sort is a pre-sort legacy token, valid only for the
// default recent-descending order it was always minted under.
func (cur SessionCursor) resolvedKeys() []SessionCursorKey {
	if len(cur.Keys) > 0 {
		return cur.Keys
	}
	if cur.Sort != "" {
		return []SessionCursorKey{{Sort: cur.Sort, Desc: cur.Desc, Value: cur.Value}}
	}
	return []SessionCursorKey{{Sort: defaultSortKey, Desc: true, Value: cur.EndedAt}}
}

// EncodeCursor returns a base64-encoded, HMAC-signed cursor string.
func (db *DB) EncodeCursor(c SessionCursor) string {
	data, _ := json.Marshal(c)

	db.cursorMu.RLock()
	mac := hmac.New(sha256.New, db.cursorSecret)
	db.cursorMu.RUnlock()

	mac.Write(data)
	sig := mac.Sum(nil)

	return base64.RawURLEncoding.EncodeToString(data) + "." +
		base64.RawURLEncoding.EncodeToString(sig)
}

// DecodeCursor parses a base64-encoded cursor string.
func (db *DB) DecodeCursor(s string) (SessionCursor, error) {
	parts := strings.Split(s, ".")
	if len(parts) == 1 {
		// Legacy cursor (unsigned). Trust nothing about the Total.
		data, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			return SessionCursor{}, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		var c SessionCursor
		if err := json.Unmarshal(data, &c); err != nil {
			return SessionCursor{}, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		c.Total = 0 // Force re-computation
		return c, nil
	} else if len(parts) != 2 {
		return SessionCursor{}, fmt.Errorf("%w: invalid format", ErrInvalidCursor)
	}

	payload := parts[0]
	sigStr := parts[1]

	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return SessionCursor{}, fmt.Errorf("%w: invalid payload: %w", ErrInvalidCursor, err)
	}

	sig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil {
		return SessionCursor{}, fmt.Errorf("%w: invalid signature encoding: %w", ErrInvalidCursor, err)
	}

	db.cursorMu.RLock()
	mac := hmac.New(sha256.New, db.cursorSecret)
	db.cursorMu.RUnlock()

	mac.Write(data)
	expectedSig := mac.Sum(nil)

	if !hmac.Equal(sig, expectedSig) {
		return SessionCursor{}, fmt.Errorf("%w: signature mismatch", ErrInvalidCursor)
	}

	var c SessionCursor
	if err := json.Unmarshal(data, &c); err != nil {
		return SessionCursor{}, fmt.Errorf("%w: invalid json: %w", ErrInvalidCursor, err)
	}
	return c, nil
}

// SessionFilter specifies how to query sessions.
type SessionFilter struct {
	ExclusionCounts *bool // nil omits the summary; true includes child counts
	// IDs selects rows directly. Nil preserves discovery defaults; an empty
	// non-nil slice matches nothing. Raw IDs expand over literal tilde suffixes.
	IDs []string
	// IDsExact selects only physical IDs resolved by the hosted public-ID layer.
	IDsExact  bool
	SessionID string
	Project   string
	// ProjectLabels carries exact internal project labels resolved from an
	// opaque project key. A non-nil slice takes precedence over Project and is
	// never parsed as user-facing transport input.
	ProjectLabels  []string
	ExcludeProject string // exclude sessions with this project name
	Machine        string
	// StartFolders matches exact stored paths on the supplied local machines.
	StartFolders        []string
	StartFolderMachines []string
	// GitBranch is a branchListSep-joined list of opaque (project, branch) tokens (EncodeBranchFilterToken).
	GitBranch string
	// GitBranchExact matches one raw branch name in any project. It is ANDed
	// with GitBranch when both are set.
	GitBranchExact     string
	Agent              string
	Date               string // date overlapped by session activity, YYYY-MM-DD
	DateFrom           string // activity range start (inclusive)
	DateTo             string // activity range end (inclusive)
	Timezone           string // IANA timezone for date filters; empty means UTC
	ActiveSince        string // ISO-8601 timestamp; filters on most recent activity
	MinMessages        int    // message_count >= N (0 = no filter)
	MaxMessages        int    // message_count <= N (0 = no filter)
	MinUserMessages    int    // user_message_count >= N (0 = no filter)
	ExcludeOneShot     bool   // exclude sessions with user_message_count <= 1
	OneShotFilterSet   bool   // preserve an explicit one-shot exclusion with annotation filters
	AutomatedFilterSet bool   // preserve an explicit automated exclusion with annotation filters
	// ExcludeActiveSince keeps sessions whose last activity is at or before
	// this instant, or unknown. The zero time disables the filter.
	ExcludeActiveSince time.Time
	// ChildExemptOneShot carves child sessions (a sidebar-child
	// relationship_type or a non-empty parent_session_id) out of the
	// ExcludeOneShot gate. Set only by the semantic/hybrid content-search
	// session scope: nearly all non-automated subagent transcripts carry a
	// single user message, so the one-shot gate would otherwise drop the
	// subordinate units the Scope filter exists to govern. Top-level
	// sessions keep the one-shot exclusion unchanged; every other caller
	// (session list, substring/regex/fts search) leaves this false.
	ChildExemptOneShot bool
	ExcludeAutomated   bool     // exclude sessions where is_automated = 1
	SidebarTree        bool     // include launched runs below visible sidebar roots
	AutomatedScope     string   // "", "human", "all", or "automated"
	IncludeChildren    bool     // include subagent sessions (for sidebar grouping)
	Flat               bool     // match child sessions individually
	IncludeEmpty       bool     // include zero-message sessions for project mapping
	IncludeOrphans     bool     // promote orphan child rows to sidebar roots
	IncludeSource      bool     // include the session source file path in list rows
	Outcome            []string // filter by outcome values
	HealthGrade        []string // filter by health grade values
	MinToolFailures    *int     // minimum tool_failure_signal_count
	HasSecret          bool     // only sessions with current secret_leak_count > 0
	Starred            bool     // only sessions starred by the user
	// Labels keeps sessions carrying every listed label (exact match).
	Labels []string
	// Model keeps sessions with at least one message or usage event recorded under this
	// exact model name.
	Model string
	// PR keeps sessions linked to a repository, optionally narrowed to one
	// pull request number.
	PR PRFilter
	// SecretsRulesVersions limits HasSecret to sessions scanned by one of these
	// current scanner versions. Empty preserves raw DB semantics for tests and
	// direct store callers that explicitly want unversioned counts.
	SecretsRulesVersions []string
	Cursor               string // opaque cursor from previous page
	Limit                int
	// Termination filters by termination_status:
	//   "" or "all"  → no filter (default)
	//   "clean"      → only sessions with status = 'clean'
	//   "unclean"    → only sessions with status IN
	//                  ('tool_call_pending', 'truncated')
	Termination string
	// Sort is the ordered, structured sort specification: each term is a sort
	// key with an optional per-key direction. When non-empty it is the canonical
	// source of ordering and takes precedence over OrderBy/Descending. This is
	// the field new callers should set to express per-key sort direction.
	Sort []SortKey
	// OrderBy is the legacy single-key shorthand, kept for existing callers. It
	// accepts the same comma-separated "key:dir" spec ParseSortSpec parses and is
	// used only when Sort is empty. "" means recent activity, the default.
	OrderBy string
	// Descending is the legacy fallback direction applied to OrderBy terms that
	// carry no explicit direction. Used only when Sort is empty.
	Descending *bool
}

// activeWindow is the freshness window for "active" sessions
// (last activity within this duration).
const activeWindow = 10 * time.Minute

// staleWindow is the upper bound for "stale" sessions. Past this
// idle duration with an orphan tool call, the session is "unclean".
const staleWindow = 60 * time.Minute

const activityCoalesceSQLite = "COALESCE(NULLIF(ended_at, ''), " +
	"NULLIF(started_at, ''), created_at)"

// activityExprSQLite computes seconds-since-epoch of the most
// recent activity timestamp. Used by both sessions and analytics
// filters when classifying by status.
const activityExprSQLite = "CAST(strftime('%s', " +
	activityCoalesceSQLite + ") AS INTEGER)"

var sidebarActivityExprSQLiteS = sqliteInstant("COALESCE(" +
	"NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at)")

func sidebarStarredRootCTE(enabled bool) string {
	if !enabled {
		return ""
	}
	return `,
		eligible_roots(id) AS (
			SELECT DISTINCT t.root_id
			FROM tree t
			JOIN starred_sessions ss ON ss.session_id = t.id
		)`
}

func sidebarStarredRootJoin(enabled bool) string {
	if !enabled {
		return ""
	}
	return "JOIN eligible_roots e ON e.id = t.root_id"
}

// SessionPage is a page of session results.
type SessionPage struct {
	ExclusionCounts *SessionExclusionCounts `json:"exclusion_counts,omitempty"`
	Sessions        []Session               `json:"sessions"`
	NextCursor      string                  `json:"next_cursor,omitempty"`
	Total           int                     `json:"total"`
}

type SidebarSessionIndexRow struct {
	ParentSessionIDs   []string `json:"parent_session_ids,omitempty"`
	ID                 string   `json:"id"`
	ParentSessionID    *string  `json:"parent_session_id,omitempty"`
	RelationshipType   string   `json:"relationship_type,omitempty"`
	Project            string   `json:"project"`
	ProjectAssigned    bool     `json:"project_assigned,omitempty"`
	Machine            string   `json:"machine"`
	SourceMachines     []string `json:"source_machines,omitempty" doc:"Contributing hosted device machine IDs; omitted for sessions without hosted provenance."`
	Agent              string   `json:"agent"`
	AgentLabel         string   `json:"agent_label,omitempty"`
	Entrypoint         string   `json:"entrypoint,omitempty"`
	SessionKind        string   `json:"session_kind,omitempty"`
	DisplayName        *string  `json:"display_name,omitempty"`
	StartedAt          *string  `json:"started_at"`
	EndedAt            *string  `json:"ended_at"`
	CreatedAt          string   `json:"created_at"`
	TerminationStatus  *string  `json:"termination_status,omitempty"`
	MessageCount       int      `json:"message_count"`
	UserMessageCount   int      `json:"user_message_count"`
	TranscriptRevision *string  `json:"transcript_revision,omitempty"`
	IsAutomated        bool     `json:"is_automated"`
	IsTeammate         bool     `json:"is_teammate"`
}

type SidebarSessionIndex struct {
	Sessions   []SidebarSessionIndexRow `json:"sessions"`
	NextCursor string                   `json:"next_cursor,omitempty"`
	// Total counts canonical root groups matching the filter. Sessions may
	// contain additional descendant rows needed to render those groups.
	Total int `json:"total"`
}

// buildSessionFilter returns a WHERE clause and args for the
// non-cursor predicates in SessionFilter.
func buildSessionFilter(f SessionFilter) (string, []any) {
	return BuildSessionFilterSQL(f, SQLiteQueryDialect())
}

// ListSessions returns a cursor-paginated list of sessions.
func (db *DB) ListSessions(
	ctx context.Context, f SessionFilter,
) (SessionPage, error) {
	f.Limit = NormalizeSessionLimit(f.Limit)

	where, args := buildSessionFilter(f)

	dialect := SQLiteQueryDialect()
	rs := ResolveSort(f)

	var total int
	var cur SessionCursor
	if f.Cursor != "" {
		var err error
		cur, err = db.DecodeCursor(f.Cursor)
		if err != nil {
			return SessionPage{}, err
		}
		total = cur.Total
	}
	// Total count applies filters but not cursor. To avoid
	// re-counting on every pagination request, newer cursors carry
	// the first-page total and we reuse it here.
	var exclusions *SessionExclusionCounts
	if f.WantsExclusionCounts() {
		var err error
		total, exclusions, err = CountSessionExclusions(ctx, db.getReader(), f, dialect)
		if err != nil {
			return SessionPage{}, fmt.Errorf("counting session exclusions: %w", err)
		}
	} else if total <= 0 {
		countQuery := "SELECT COUNT(*) FROM sessions WHERE " + where
		if err := db.getReader().QueryRowContext(
			ctx, countQuery, args...,
		).Scan(&total); err != nil {
			return SessionPage{},
				fmt.Errorf("counting sessions: %w", err)
		}
	}

	var vals []any
	if f.Cursor != "" {
		var err error
		vals, err = CursorPredicateValues(cur, rs)
		if err != nil {
			return SessionPage{}, err
		}
	}

	columns := sessionBaseCols
	if f.IncludeSource {
		columns += ", file_path, file_size, local_modified_at"
	}
	columns, activity := dialect.SessionPageColumns(columns, rs)
	var cursorArgs []any
	pageSQL := func(cols, predicate string, terms []ResolvedSort) string {
		cursorArgs = append(cursorArgs, args...)
		b := NewQueryBuilder(dialect, len(cursorArgs))
		if f.Cursor != "" {
			predicate += " AND " + b.CursorPredicate(terms, f, vals, cur.ID)
		}
		sql := "SELECT " + cols + " FROM sessions WHERE " + predicate + " " +
			b.OrderByClause(terms, f) + " " + b.Limit(f.Limit+1)
		cursorArgs = append(cursorArgs, b.Args()...)
		return sql
	}

	var query string
	if rs[0].Sort.key == "recent" {
		// Only sessions without an end time need a message lookup. Take a
		// page from each group so the larger group can walk the time index.
		ended := append([]ResolvedSort(nil), rs...)
		ended[0].Sort.expr = func(*QueryBuilder, SessionFilter) string {
			return sqliteInstant(activityCoalesceSQLite)
		}
		withEnd := pageSQL("id", where+" AND ended_at IS NOT NULL AND ended_at != ''", ended)
		withoutEnd := pageSQL("id", where+" AND (ended_at IS NULL OR ended_at = '')", rs)
		b := NewQueryBuilder(dialect, len(cursorArgs))
		query = "SELECT " + columns + " FROM sessions WHERE id IN (" +
			"SELECT id FROM (" + withEnd + ") UNION ALL SELECT id FROM (" + withoutEnd + ")) " +
			b.OrderByClause(rs, f) + " " + b.Limit(f.Limit+1)
		cursorArgs = append(cursorArgs, b.Args()...)
	} else {
		query = pageSQL(columns, where, rs)
	}

	rows, err := db.getReader().QueryContext(ctx, query, cursorArgs...)
	if err != nil {
		return SessionPage{},
			fmt.Errorf("querying sessions: %w", err)
	}
	defer rows.Close()

	sessions, err := ScanSessionRows(rows, f.IncludeSource, activity, scanSessionRowWithSource)
	if err != nil {
		return SessionPage{}, err
	}

	exclusions.LoadChildren(ctx, db.getReader(), f, dialect, total)
	page := BuildSessionPage(sessions, total, f, rs, db.EncodeCursor)
	if err := LoadSessionModels(ctx, db.getReader(), dialect, page.Sessions); err != nil {
		return SessionPage{}, err
	}
	page.ExclusionCounts = exclusions
	return page, nil
}

// HasVisibleSession reports whether the default sidebar has a session to show.
func (db *DB) HasVisibleSession(ctx context.Context) (bool, error) {
	where, args := BuildSidebarRootSQL(SessionFilter{ExcludeAutomated: true, IncludeOrphans: true}, SQLiteQueryDialect())
	var exists bool
	err := db.getReader().QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM sessions WHERE "+where+")", args...).Scan(&exists)
	return exists, err
}

// GetSidebarSessionIndex returns the skinny session rows needed by
// the sidebar grouper. Paginated calls page root sessions and include
// each root's descendants so grouped sidebar trees stay complete.
func (db *DB) GetSidebarSessionIndex(
	ctx context.Context, f SessionFilter,
) (SidebarSessionIndex, error) {
	f.IncludeChildren = true
	f.IncludeOrphans = true
	f.SidebarTree = true

	if f.Limit > 0 || f.Cursor != "" || f.Starred {
		return db.getSidebarSessionIndexPage(ctx, f)
	}

	f.Cursor = ""
	rootFilter := f
	rootFilter.IncludeChildren = false
	rootWhere, rootArgs := BuildSidebarRootSQL(rootFilter, SQLiteQueryDialect())
	var total int
	countQuery := "SELECT COUNT(*) FROM sessions WHERE " +
		rootWhere
	if err := db.getReader().QueryRowContext(
		ctx, countQuery, rootArgs...,
	).Scan(&total); err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("counting sidebar roots: %w", err)
	}

	where, args := buildSessionFilter(f)
	query := `
		SELECT
			id,
			parent_session_id,
			relationship_type,
			project,
			EXISTS (
				SELECT 1 FROM session_project_assignments spa
				WHERE spa.session_id = sessions.id AND spa.inherited = 0
			) AS project_assigned,
			machine,
			agent,
			agent_label,
			entrypoint,
			session_kind,
			COALESCE(display_name, session_name) AS display_name,
			started_at,
			ended_at,
			created_at,
			termination_status,
			message_count,
			user_message_count,
			transcript_revision,
			is_automated,
			INSTR(COALESCE(first_message, ''), '<teammate-message') > 0
		FROM sessions
		WHERE ` + where + `
		ORDER BY ` + sqliteInstant(activityCoalesceSQLite) + ` DESC, id DESC`

	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("querying sidebar session index: %w", err)
	}
	defer rows.Close()

	index := SidebarSessionIndex{
		Sessions: []SidebarSessionIndexRow{},
		Total:    total,
	}
	for rows.Next() {
		var row SidebarSessionIndexRow
		if err := rows.Scan(
			&row.ID,
			&row.ParentSessionID,
			&row.RelationshipType,
			&row.Project,
			&row.ProjectAssigned,
			&row.Machine,
			&row.Agent,
			&row.AgentLabel,
			&row.Entrypoint,
			&row.SessionKind,
			&row.DisplayName,
			&row.StartedAt,
			&row.EndedAt,
			&row.CreatedAt,
			&row.TerminationStatus,
			&row.MessageCount,
			&row.UserMessageCount,
			&row.TranscriptRevision,
			&row.IsAutomated,
			&row.IsTeammate,
		); err != nil {
			return SidebarSessionIndex{},
				fmt.Errorf("scanning sidebar session index: %w", err)
		}
		index.Sessions = append(index.Sessions, row)
	}
	if err := rows.Err(); err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("iterating sidebar session index: %w", err)
	}
	return index, nil
}

type sidebarPredicates struct {
	rootWhere       string
	rootArgs        []any
	treeMemberWhere string
}

func buildSidebarPredicates(f SessionFilter) sidebarPredicates {
	rootFilter := f
	rootFilter.Cursor = ""
	rootFilter.Starred = false
	rootFilter.IncludeChildren = false
	rootWhere, rootArgs := BuildSidebarRootSQL(rootFilter, SQLiteQueryDialect())
	treeMemberWhere := SessionTreeMemberPredicate(f, SQLiteQueryDialect(), "s")
	return sidebarPredicates{
		rootWhere:       rootWhere,
		rootArgs:        rootArgs,
		treeMemberWhere: treeMemberWhere,
	}
}

func sidebarUseRecentRoots(f SessionFilter) bool {
	return !f.Starred && f.IDs == nil && f.SessionID == "" &&
		f.Project == "" && f.ProjectLabels == nil && f.ExcludeProject == "" && f.Machine == "" &&
		len(f.StartFolders) == 0 && f.GitBranch == "" && f.GitBranchExact == "" && f.Agent == "" &&
		f.Date == "" && f.DateFrom == "" && f.DateTo == "" && f.ActiveSince == "" &&
		f.MinMessages == 0 && f.MaxMessages == 0 && f.MinUserMessages == 0 && f.ExcludeActiveSince.IsZero() &&
		(f.AutomatedScope == "" || f.AutomatedScope == "all") && len(f.Outcome) == 0 &&
		len(f.HealthGrade) == 0 && f.MinToolFailures == nil && !f.HasSecret && len(f.Labels) == 0 &&
		f.Model == "" && f.PR.IsZero() && (f.Termination == "" || f.Termination == "all")
}

func sidebarRootPageQuery(f SessionFilter, cur SessionCursor, predicates sidebarPredicates) (string, []any) {
	pageBuilder := NewQueryBuilder(SQLiteQueryDialect(), len(predicates.rootArgs))
	cursorWhere := ""
	if f.Cursor != "" {
		cursorWhere = "WHERE (activity, id) < (" +
			sqliteInstant(pageBuilder.Add(cur.EndedAt)) + ", " +
			pageBuilder.Add(cur.ID) + ")"
	}
	query := `
		WITH RECURSIVE root_candidates(id) AS (
			SELECT id
			FROM sessions
			WHERE ` + predicates.rootWhere + `
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE ` + predicates.treeMemberWhere + `
		)
		` + sidebarStarredRootCTE(f.Starred) + `,
		root_activity(id, activity) AS (
			SELECT t.root_id AS id, MAX(` + sidebarActivityExprSQLiteS + `) AS activity
			FROM tree t
			` + sidebarStarredRootJoin(f.Starred) + `
			JOIN sessions s ON s.id = t.id
			GROUP BY t.root_id
		)
		SELECT id, activity
		FROM root_activity
		` + cursorWhere + `
		ORDER BY activity DESC, id DESC
		` + pageBuilder.Limit(f.Limit+1)
	args := append([]any{}, predicates.rootArgs...)
	args = append(args, pageBuilder.Args()...)
	return query, args
}

type sidebarRootRow struct {
	id       string
	activity string
}

func sidebarRecentWhere(f SessionFilter) string {
	where := "deleted_at IS NULL"
	if !f.IncludeEmpty {
		// Keep SQLite on the activity index instead of sorting the message-count index.
		where += " AND NOT (message_count <= 0)"
	}
	return where
}

// Exclude the boundary tie: unseen sessions may change its roots or their order.
// Stale parent-index statistics can make SQLite scan all children once per
// ancestor. Keep up on the outside and seek sessions by primary key.
func sidebarRecentRootsQuery(f SessionFilter, predicates sidebarPredicates, window int) string {
	activity := sqliteInstant(activityCoalesceSQLite)
	bound, recentBound, rootBound := "", "", ""
	if f.Cursor != "" {
		bound = "bound(activity, id) AS (SELECT " + sqliteInstant("?") + ", ?),"
		recentBound = " AND " + activity + " <= (SELECT activity FROM bound)"
		rootBound = " AND (root_activity.activity, root_activity.id) < (SELECT activity, id FROM bound)"
	}
	return fmt.Sprintf(`
		WITH RECURSIVE %s recent(src_id, src_activity) AS MATERIALIZED (
			SELECT id, %s FROM sessions WHERE %s%s
			ORDER BY %s DESC, id DESC LIMIT %d
		),
		boundary(activity) AS (
			SELECT CASE WHEN COUNT(*) < %d THEN NULL ELSE MIN(src_activity) END FROM recent
		),
		up(node_id) AS (
			SELECT src_id FROM recent
			UNION
			SELECT s.parent_session_id
			FROM up CROSS JOIN sessions s INDEXED BY sqlite_autoindex_sessions_1 ON s.id = up.node_id
			WHERE s.parent_session_id IS NOT NULL AND %s
		),
		root_candidates(id) AS (
			SELECT sessions.id
			FROM up CROSS JOIN sessions ON sessions.id = up.node_id
			WHERE %s
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE %s
		),
		root_activity(id, activity) AS (
			SELECT t.root_id, MAX(%s)
			FROM tree t JOIN sessions s ON s.id = t.id
			GROUP BY t.root_id
		)
		SELECT root_activity.id, root_activity.activity, boundary.activity IS NULL
		FROM boundary LEFT JOIN root_activity ON (boundary.activity IS NULL OR root_activity.activity > boundary.activity)%s
		ORDER BY root_activity.activity DESC, root_activity.id DESC`, bound, activity, sidebarRecentWhere(f), recentBound, activity, window, window,
		predicates.treeMemberWhere, predicates.rootWhere,
		predicates.treeMemberWhere, sidebarActivityExprSQLiteS, rootBound)
}

// A nil result asks the caller to use the full root query after two probes.
func (db *DB) sidebarFirstRootPage(ctx context.Context, f SessionFilter, cur SessionCursor, predicates sidebarPredicates, window int) ([]sidebarRootRow, error) {
	args := []any{}
	if f.Cursor != "" {
		args = append(args, cur.EndedAt, cur.ID)
	}
	args = append(args, predicates.rootArgs...)
	for range 2 {
		roots, short, err := func() ([]sidebarRootRow, bool, error) {
			rows, err := db.getReader().QueryContext(ctx, sidebarRecentRootsQuery(f, predicates, window), args...)
			if err != nil {
				return nil, false, fmt.Errorf("querying recent sidebar roots: %w", err)
			}
			defer rows.Close()
			roots := []sidebarRootRow{}
			var short bool
			for rows.Next() {
				var id, activity sql.NullString
				if err := rows.Scan(&id, &activity, &short); err != nil {
					return nil, false, fmt.Errorf("scanning recent sidebar roots: %w", err)
				}
				if id.Valid {
					roots = append(roots, sidebarRootRow{id: id.String, activity: activity.String})
					if len(roots) == f.Limit+1 {
						break
					}
				}
			}
			if err := rows.Err(); err != nil {
				return nil, false, fmt.Errorf("iterating recent sidebar roots: %w", err)
			}
			return roots, short, nil
		}()
		if err != nil {
			return nil, err
		}
		if short || len(roots) >= f.Limit+1 {
			return roots, nil
		}
		window *= 4
	}
	return nil, nil
}

func sidebarStarredRootCountQuery(predicates sidebarPredicates) string {
	return `
		WITH RECURSIVE root_candidates(id) AS (
			SELECT id
			FROM sessions
			WHERE ` + predicates.rootWhere + `
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE ` + predicates.treeMemberWhere + `
		),
		eligible_roots(id) AS (
			SELECT DISTINCT t.root_id
			FROM tree t
			JOIN starred_sessions ss ON ss.session_id = t.id
		)
		SELECT COUNT(*) FROM eligible_roots`
}

func sidebarTreePageQuery(predicates sidebarPredicates, cteParts []string) string {
	return `
		WITH RECURSIVE root_page(id, ord) AS (
			` + strings.Join(cteParts, "\n") + `
		),
		tree(id, ord) AS (
			SELECT id, ord FROM root_page
			UNION
			SELECT s.id, t.ord
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE ` + predicates.treeMemberWhere + `
		),
		ranked_tree(id, ord) AS (
			SELECT id, MIN(ord) AS ord
			FROM tree
			GROUP BY id
		)
		SELECT
			s.id,
			s.parent_session_id,
			s.relationship_type,
			s.project,
			EXISTS (
				SELECT 1 FROM session_project_assignments spa
				WHERE spa.session_id = s.id AND spa.inherited = 0
			) AS project_assigned,
			s.machine,
			s.agent,
			s.agent_label,
			s.entrypoint,
			s.session_kind,
			COALESCE(s.display_name, s.session_name) AS display_name,
			s.started_at,
			s.ended_at,
			s.created_at,
			s.termination_status,
			s.message_count,
			s.user_message_count,
			s.transcript_revision,
			s.is_automated,
			INSTR(COALESCE(s.first_message, ''), '<teammate-message') > 0
		FROM sessions s
		JOIN ranked_tree t ON s.id = t.id
		ORDER BY
			t.ord ASC,
			` + sidebarActivityExprSQLiteS + ` DESC,
			s.id DESC`
}

func (db *DB) getSidebarSessionIndexPage(
	ctx context.Context, f SessionFilter,
) (SidebarSessionIndex, error) {
	f.Limit = NormalizeSessionLimit(f.Limit)

	predicates := buildSidebarPredicates(f)

	var total int
	var cur SessionCursor
	if f.Cursor != "" {
		var err error
		cur, err = db.DecodeCursor(f.Cursor)
		if err != nil {
			return SidebarSessionIndex{}, err
		}
		total = cur.Total
	}
	var roots []sidebarRootRow
	group, groupCtx := errgroup.WithContext(ctx)
	if total <= 0 {
		group.Go(func() error {
			countQuery := "SELECT COUNT(*) FROM sessions WHERE " + predicates.rootWhere
			if f.Starred {
				countQuery = sidebarStarredRootCountQuery(predicates)
			}
			if err := db.getReader().QueryRowContext(groupCtx, countQuery, predicates.rootArgs...).Scan(&total); err != nil {
				return fmt.Errorf("counting sidebar roots: %w", err)
			}
			return nil
		})
	}
	group.Go(func() error {
		if sidebarUseRecentRoots(f) {
			var err error
			roots, err = db.sidebarFirstRootPage(groupCtx, f, cur, predicates, 4*(f.Limit+1))
			if err != nil || roots != nil {
				return err
			}
		}
		rootQuery, rootQueryArgs := sidebarRootPageQuery(f, cur, predicates)
		rows, err := db.getReader().QueryContext(groupCtx, rootQuery, rootQueryArgs...)
		if err != nil {
			return fmt.Errorf("querying sidebar root page: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var row sidebarRootRow
			if err := rows.Scan(&row.id, &row.activity); err != nil {
				return fmt.Errorf("scanning sidebar root page: %w", err)
			}
			roots = append(roots, row)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating sidebar root page: %w", err)
		}
		return nil
	})
	if err := group.Wait(); err != nil {
		return SidebarSessionIndex{}, err
	}
	if f.Cursor == "" && len(roots) <= f.Limit {
		total = len(roots)
	}

	index := SidebarSessionIndex{
		Sessions: []SidebarSessionIndexRow{},
		Total:    total,
	}
	if len(roots) == 0 {
		return index, nil
	}
	selected := roots
	if len(roots) > f.Limit {
		selected = roots[:f.Limit]
		last := selected[f.Limit-1]
		index.NextCursor = db.EncodeCursor(SessionCursor{
			EndedAt: last.activity, ID: last.id, Total: total,
		})
	}

	cteParts := make([]string, 0, len(selected))
	treeArgs := make([]any, 0, len(selected)*2)
	for i, root := range selected {
		if i == 0 {
			cteParts = append(cteParts, "SELECT ? AS id, ? AS ord")
		} else {
			cteParts = append(cteParts, "UNION ALL SELECT ?, ?")
		}
		treeArgs = append(treeArgs, root.id, i)
	}

	treeQuery := sidebarTreePageQuery(predicates, cteParts)

	rows, err := db.getReader().QueryContext(ctx, treeQuery, treeArgs...)
	if err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("querying sidebar tree page: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var row SidebarSessionIndexRow
		if err := rows.Scan(
			&row.ID,
			&row.ParentSessionID,
			&row.RelationshipType,
			&row.Project,
			&row.ProjectAssigned,
			&row.Machine,
			&row.Agent,
			&row.AgentLabel,
			&row.Entrypoint,
			&row.SessionKind,
			&row.DisplayName,
			&row.StartedAt,
			&row.EndedAt,
			&row.CreatedAt,
			&row.TerminationStatus,
			&row.MessageCount,
			&row.UserMessageCount,
			&row.TranscriptRevision,
			&row.IsAutomated,
			&row.IsTeammate,
		); err != nil {
			return SidebarSessionIndex{},
				fmt.Errorf("scanning sidebar tree page: %w", err)
		}
		index.Sessions = append(index.Sessions, row)
	}
	if err := rows.Err(); err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("iterating sidebar tree page: %w", err)
	}

	return index, nil
}

// GetSession returns a single session by ID, excluding
// soft-deleted (trashed) sessions.
func (db *DB) GetSession(
	ctx context.Context, id string,
) (*Session, error) {
	row := db.getReader().QueryRowContext(
		ctx,
		"SELECT "+sessionBaseCols+" FROM sessions WHERE id = ? AND deleted_at IS NULL",
		id,
	)

	s, err := scanSessionRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting session %s: %w", id, err)
	}
	return &s, nil
}

// GetSessionFull returns a single session by ID with all file metadata.
func (db *DB) GetSessionFull(
	ctx context.Context, id string,
) (*Session, error) {
	s, err := db.getSessionFullUncoalesced(ctx, id)
	if err != nil || s == nil {
		return s, err
	}
	// Expose the visible name (user rename, else agent session name)
	// like the replica GetSessionFull and the sqlite base reads.
	// The coalesce happens post-scan because sessionMirrorCols derives from
	// sessionFullCols, and push consumers must see
	// display_name and session_name unmerged.
	if s.DisplayName == nil {
		s.DisplayName = s.SessionName
	}
	return s, nil
}

// GetArtifactExportSession returns uncoalesced names and structured and
// resolved push PR links, and omits applied launcher parents.
func (db *DB) GetArtifactExportSession(
	ctx context.Context, id string,
) (*Session, error) {
	cols := artifactExportSessionCols()
	s, err := scanSessionFullRow(db.getReader().QueryRowContext(ctx,
		"SELECT "+cols+" FROM sessions WHERE id = ?", id), id)
	if err != nil || s == nil {
		return s, err
	}
	structured, err := db.GetSessionStructuredPRLinks(ctx, id)
	if err != nil {
		return nil, err
	}
	pushLinks, err := db.SessionBranchPushPRLinks(ctx, id)
	if err != nil {
		return nil, err
	}
	s.PRLinks = parser.CombinePRLinks(structured, pushLinks)
	return s, nil
}

func artifactExportSessionCols() string {
	launcherApplied := `COALESCE(parser_parent_session_id, '') = ''
		AND NOT ` + spawnEdgeExistsSQL("sessions") + `
		AND EXISTS (SELECT 1 FROM session_external_parents ep
			WHERE ep.session_id = sessions.id AND ep.parent_session_id = sessions.parent_session_id)`
	parent := `CASE WHEN ` + launcherApplied + ` THEN NULL ELSE parent_session_id END`
	// Parentless rows export the relationship the importer's parser would
	// produce, so the importer derives the same provenance and applies its
	// own automation rules: a promoted non-interactive run exports none and
	// is promoted again, and a cleared subagent exports its parser role.
	relationship := `CASE
		WHEN NOT (` + launcherApplied + `) AND COALESCE(parent_session_id, '') <> '' THEN relationship_type
		WHEN relationship_inferred = 1 AND session_kind = 'non-interactive' THEN ''
		WHEN ` + launcherApplied + ` THEN ` + parserRelationshipSQL + `
		WHEN COALESCE(relationship_type, '') = '' AND parser_relationship_type = 'subagent' THEN 'subagent'
		ELSE relationship_type
	END`
	return sessionFullColsBeforeParent + parent + `, parser_parent_session_id, ` + relationship + sessionFullColsAfterRelationship
}

func (db *DB) getSessionFullUncoalesced(
	ctx context.Context, id string,
) (*Session, error) {
	row := db.getReader().QueryRowContext(
		ctx,
		"SELECT "+sessionFullCols+" FROM sessions WHERE id = ?",
		id,
	)
	return scanSessionFullRow(row, id)
}

func scanSessionFullRow(row interface{ Scan(...any) error }, id string) (*Session, error) {
	var s Session
	err := row.Scan(
		&s.ID, &s.Project, &s.Machine, &s.Agent,
		&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
		&s.FirstMessage, &s.DisplayName, &s.SessionName, &s.StartedAt, &s.EndedAt,
		&s.MessageCount, &s.UserMessageCount,
		&s.ParentSessionID, &s.ParserParentSessionID, &s.RelationshipType,
		&s.TotalOutputTokens, &s.PeakContextTokens,
		&s.HasTotalOutputTokens, &s.HasPeakContextTokens,
		&s.IsAutomated,
		&s.ToolFailureSignalCount, &s.ToolRetryCount,
		&s.EditChurnCount, &s.ConsecutiveFailureMax,
		&s.Outcome, &s.OutcomeConfidence,
		&s.EndedWithRole, &s.FinalFailureStreak,
		&s.SignalsPendingSince,
		&s.CompactionCount, &s.MidTaskCompactionCount,
		&s.ContextPressureMax,
		&s.HealthScore, &s.HealthGrade,
		&s.HasToolCalls, &s.HasContextData,
		&s.SecretLeakCount, &s.SecretsRulesVersion,
		&s.FrictionCount, &s.FrictionRulesVersion, &s.FrictionHash,
		&s.QualitySignalVersion,
		&s.ShortPromptCount, &s.UnstructuredStart,
		&s.MissingSuccessCriteriaCount,
		&s.MissingVerificationCount, &s.DuplicatePromptCount,
		&s.NoCodeContextCount, &s.RunawayToolLoopCount,
		&s.DataVersion,
		&s.Cwd, &s.GitBranch,
		&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion,
		&s.GroupKey, &s.TranscriptFidelity,
		&s.ParserMalformedLines, &s.IsTruncated,
		&s.LastWriteIncremental, &s.grokLegacyTurns,
		&s.DeletedAt, &s.DeletionCause, &s.SourceMissingAt, &s.TrashIncludesCodexPages,
		&s.TerminationStatus, &s.FilePath, &s.FileSize,
		&s.FileMtime, &s.NextOrdinal, &s.LastEntryUUID,
		&s.FileInode, &s.FileDevice,
		&s.FileHash, &s.LocalModifiedAt,
		&s.TranscriptRevision, &s.CreatedAt, &s.ProjectAssigned,
		prLinksColumn{&s.PRLinks}, labelsColumn{&s.Labels},
		&s.storedParserRelationshipType, &s.relationshipInferred, &s.spawnLinked,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting session full %s: %w", id, err)
	}
	return &s, nil
}

// GetSessionName returns the raw agent-provided session name without loading
// the rest of the session row. A NULL name is reported as an empty string for
// an existing row; found distinguishes that case from a missing session.
func (db *DB) GetSessionName(
	ctx context.Context, id string,
) (name string, found bool, err error) {
	var stored sql.NullString
	err = db.getReader().QueryRowContext(
		ctx,
		"SELECT session_name FROM sessions WHERE id = ?",
		id,
	).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("getting session name %s: %w", id, err)
	}
	return stored.String, true, nil
}

// A pre-revert-page deletion covered the whole Codex thread. Keep that scope
// even for page files absent during the upgrade. New deletions remain exact IDs.
// A page <thread>_<rollout> is also excluded by its retired bare <rollout> ID,
// which may have been recorded without a file name to derive the new ID from.
const sessionExcludedQuery = `SELECT EXISTS (
	SELECT 1 FROM excluded_sessions
	WHERE id = ?1 OR (
		substr(?1, -37, 1) = '_' AND length(?1) > 73
		AND id = substr(?1, 1, length(?1) - 73) || substr(?1, -36)
	) OR (
		include_codex_pages = 1 AND substr(?1, -37, 1) = '_'
		AND id = substr(?1, 1, length(?1) - 37)
	)
)`

// IsSessionExcluded returns true if the session ID was
// permanently deleted by the user.
func (db *DB) IsSessionExcluded(ctx context.Context, id string) bool {
	var n int
	_ = db.getReader().QueryRow(ctx,
		sessionExcludedQuery, id,
	).Scan(&n)
	return n == 1
}

// ExcludedSessionIDs returns every ID recorded as permanently deleted, which
// includes the earlier IDs of a deleted session that was renamed.
func (db *DB) ExcludedSessionIDs(ctx context.Context) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx, "SELECT id FROM excluded_sessions")
	if err != nil {
		return nil, fmt.Errorf("listing excluded session ids: %w", err)
	}
	defer rows.Close()
	return scanStrings(rows)
}

const sessionTrashedQuery = `SELECT EXISTS (
	SELECT 1 FROM sessions
	WHERE deleted_at IS NOT NULL AND (
		id = ?1 OR (
			trash_includes_codex_pages = 1 AND substr(?1, -37, 1) = '_'
			AND id = substr(?1, 1, length(?1) - 37)
		)
	)
)`

// IsSessionTrashed includes pages covered by a legacy whole-thread trash action.
func (db *DB) IsSessionTrashed(ctx context.Context, id string) bool {
	var n int
	_ = db.getReader().QueryRow(ctx,
		sessionTrashedQuery, id,
	).Scan(&n)
	return n == 1
}

const hasTrashedSessionByFilePathQuery = "SELECT 1 FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND deleted_at IS NOT NULL" +
	" LIMIT 1"

// HasTrashedSessionByFilePath returns true when a source path already belongs
// to a trashed row for this agent. Use the path index so each parsed source
// checks only its own rows, rather than scanning every session for the agent.
func (db *DB) HasTrashedSessionByFilePath(ctx context.Context, path, agent string) bool {
	var n int
	_ = db.getReader().QueryRow(ctx, hasTrashedSessionByFilePathQuery, path, agent).Scan(&n)
	return n == 1
}

// PurgeExcludedSessions removes any session rows whose IDs
// appear in excluded_sessions. Used after a resync to clean
// up sessions that were synced before their exclusion was
// recorded.
func (db *DB) PurgeExcludedSessions(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin purge excluded tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := purgeExcludedSessionsTx(ctx, tx, false); err != nil {
		return err
	}
	return tx.Commit()
}

func purgeExcludedSessionsTx(ctx context.Context, tx *sql.Tx, permanentDelete bool) (int64, error) {
	const excluded = `EXISTS (
		SELECT 1 FROM excluded_sessions excluded
		WHERE excluded.id = sessions.id OR (
			substr(sessions.id, -37, 1) = '_' AND length(sessions.id) > 73
			AND excluded.id = substr(sessions.id, 1, length(sessions.id) - 73) || substr(sessions.id, -36)
		) OR (
			excluded.include_codex_pages = 1 AND substr(sessions.id, -37, 1) = '_'
			AND excluded.id = substr(sessions.id, 1, length(sessions.id) - 37)
		)
	)`
	ids, err := sessionIDsTx(ctx, tx, excluded)
	if err != nil {
		return 0, err
	}
	if err := retainTrailerProjectsTx(ctx, tx, ids); err != nil {
		return 0, fmt.Errorf("retaining excluded trailer projects: %w", err)
	}
	children, err := sessionIDsTx(ctx, tx, `id IN (
		SELECT tc.subagent_session_id FROM tool_calls tc
		WHERE tc.session_id IN (SELECT id FROM sessions WHERE `+excluded+`)
		AND tc.session_id IS NOT tc.subagent_session_id)`)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := deleteSessionMessagesTx(tx, id); err != nil {
			return 0, fmt.Errorf("pre-deleting excluded session %s messages: %w", id, err)
		}
		if permanentDelete {
			// Preserve page links only when the user permanently deletes the thread.
			if err := excludeSessionIDTx(ctx, tx, id, sql.NullString{}); err != nil {
				return 0, fmt.Errorf("recording excluded session deletion: %w", err)
			}
		}
	}
	if err := deleteSessionAnnotationsTx(ctx, tx, excluded); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE "+excluded)
	if err != nil {
		return 0, fmt.Errorf("purging excluded sessions: %w", err)
	}
	if _, err := applySessionExternalParentsFor(ctx, tx, append(ids, children...)); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteParserExcludedSessions removes rows that the current parser
// deliberately excludes, without recording a permanent user deletion
// in excluded_sessions. If the source file later becomes a real
// conversation, sync may import it again.
func (db *DB) DeleteParserExcludedSessions(ctx context.Context, ids []string) (int, error) {
	if err := db.requireWritable(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin parser-excluded delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	deleted := int64(0)
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := db.checkArchiveSessionProvenanceTx(ctx, tx, SessionBatchWrite{Session: Session{ID: id}}); err != nil {
			return 0, fmt.Errorf("checking parser-excluded session ownership: %w", err)
		}
		if err := deleteSessionMessagesTx(tx, id); err != nil {
			return 0, fmt.Errorf(
				"pre-deleting parser-excluded session %s messages: %w",
				id, err,
			)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM commit_links WHERE session_id=?", id); err != nil {
			return 0, fmt.Errorf("deleting parser-excluded commit links: %w", err)
		}

		res, err := tx.ExecContext(ctx,
			"DELETE FROM sessions WHERE id = ?", id,
		)
		if err != nil {
			return 0, fmt.Errorf(
				"deleting parser-excluded session %s: %w",
				id, err,
			)
		}
		n, _ := res.RowsAffected()
		deleted += n
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit parser-excluded delete: %w", err)
	}
	return int(deleted), nil
}

// emptyPlaceholderSessionPredicateSQL matches stored sessions that are verified
// to be empty, uncurated placeholders: zero messages, zero saved usage, no
// custom display_name, not trashed, and no stars, pinned messages, labels,
// manual project assignments, commit links, recall references, or external
// parent links.
const emptyPlaceholderSessionPredicateSQL = `
	message_count = 0
	AND total_output_tokens = 0
	AND peak_context_tokens = 0
	AND COALESCE(display_name, '') = ''
	AND deleted_at IS NULL
	AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM usage_events ue WHERE ue.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM session_usage_totals sut WHERE sut.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM session_plan_usage spu WHERE spu.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM starred_sessions ss WHERE ss.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM pinned_messages pm WHERE pm.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM session_labels sl WHERE sl.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM session_project_assignments spa WHERE spa.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM commit_links cl WHERE cl.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM recall_entries re WHERE re.source_session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM recall_evidence rev WHERE rev.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM session_external_parents ep WHERE ep.session_id = sessions.id)
	AND NOT EXISTS (SELECT 1 FROM session_external_parents ep WHERE ep.parent_session_id = sessions.id)`

// EmptyPlaceholderSessionIDs returns the subset of ids whose stored row in
// sessions is verified to be an empty, uncurated placeholder eligible for
// cleanup. It is read-only and never modifies the database.
func (db *DB) EmptyPlaceholderSessionIDs(ctx context.Context, ids []string) ([]string, error) {
	var eligible []string
	for _, id := range ids {
		if id == "" {
			continue
		}
		var matched string
		err := db.Reader().QueryRow(ctx, `
			SELECT id FROM sessions
			WHERE id = ?
			  AND `+emptyPlaceholderSessionPredicateSQL+`
			  AND NOT EXISTS (SELECT 1 FROM archive_session_provenance asp WHERE asp.session_id = sessions.id)
			  AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr WHERE spr.session_id = sessions.id)`,
			id,
		).Scan(&matched)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("checking empty-placeholder session %s: %w", id, err)
		}
		eligible = append(eligible, matched)
	}
	return eligible, nil
}

// DeleteEmptyPlaceholderSessions deletes rows from ids only when each stored
// row is verified to be an empty, uncurated placeholder: zero messages, zero
// saved usage, no custom display_name, not trashed, and no stars, pinned
// messages, labels, manual project assignments, commit links, recall
// references, or external parent links. Previously populated or curated rows
// are preserved intact, and deleted rows are not added to excluded_sessions so
// future syncs can import them if source content appears later.
func (db *DB) DeleteEmptyPlaceholderSessions(ctx context.Context, ids []string) ([]string, error) {
	if err := db.requireWritable(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin empty-placeholder delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var deleted []string
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := db.checkArchiveSessionProvenanceTx(ctx, tx, SessionBatchWrite{Session: Session{ID: id}}); err != nil {
			return nil, fmt.Errorf("checking empty-placeholder session ownership: %w", err)
		}
		res, err := tx.ExecContext(ctx, `
			DELETE FROM sessions
			WHERE id = ?
			  AND `+emptyPlaceholderSessionPredicateSQL,
			id,
		)
		if err != nil {
			return nil, fmt.Errorf("deleting empty-placeholder session %s: %w", id, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			deleted = append(deleted, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit empty-placeholder delete: %w", err)
	}
	return deleted, nil
}

const insertSessionSQL = `
		INSERT INTO sessions (
			id, project, machine, agent, first_message, session_name,
			agent_label, entrypoint, session_kind,
			started_at, ended_at, message_count,
			user_message_count, parent_session_id,
			parser_parent_session_id,
			relationship_type,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens,
			is_automated,
			termination_status,
			cwd, start_cwd, git_branch, source_session_id, forked_from_session_id,
			source_version, group_key, transcript_fidelity,
			parser_malformed_lines,
			is_truncated,
			last_write_incremental, grok_legacy_turns,
			file_path, file_size, file_mtime,
			next_ordinal, last_entry_uuid, claude_linear_parse,
			file_inode, file_device, file_hash,
			pr_links, structured_pr_links, parser_relationship_type,
			relationship_inferred
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// insertSessionIfAbsentSQL inserts a session only when its id does not already
// exist, leaving an existing row untouched.
const insertSessionIfAbsentSQL = insertSessionSQL + `
		ON CONFLICT(id) DO NOTHING`

const upsertSessionBaseSQL = insertSessionSQL + `
		ON CONFLICT(id) DO UPDATE SET
			project = excluded.project,
			machine = excluded.machine,
			agent = excluded.agent,
			agent_label = excluded.agent_label,
			entrypoint = excluded.entrypoint,
			session_kind = excluded.session_kind,
			first_message = excluded.first_message,
			-- Parser writes resolve session_name before this statement: an
			-- explicit title (including blank) replaces it, while an absent
			-- provider signal may carry the existing value forward. display_name
			-- is the user override and is only touched by RenameSession.
			session_name = excluded.session_name,
			started_at = excluded.started_at,
			ended_at = excluded.ended_at,
			message_count = excluded.message_count,
			user_message_count = excluded.user_message_count,
			parent_session_id = excluded.parent_session_id,
			parser_parent_session_id = excluded.parser_parent_session_id,
			relationship_type = excluded.relationship_type,
			parser_relationship_type = excluded.parser_relationship_type,
			relationship_inferred = excluded.relationship_inferred,
			friction_rules_version = CASE
				WHEN sessions.parent_session_id IS NOT excluded.parent_session_id
				  OR sessions.relationship_type IS NOT excluded.relationship_type
				  OR sessions.agent IS NOT excluded.agent
				THEN '' ELSE sessions.friction_rules_version END,
			total_output_tokens = excluded.total_output_tokens,
			peak_context_tokens = excluded.peak_context_tokens,
			has_total_output_tokens = excluded.has_total_output_tokens,
			has_peak_context_tokens = excluded.has_peak_context_tokens,
			is_automated = excluded.is_automated,
			termination_status = excluded.termination_status,
			cwd = excluded.cwd,
			start_cwd = excluded.start_cwd,
			git_branch = excluded.git_branch,
			source_session_id = excluded.source_session_id,
			forked_from_session_id = excluded.forked_from_session_id,
			source_version = excluded.source_version,
			group_key = excluded.group_key,
			transcript_fidelity = excluded.transcript_fidelity,
			parser_malformed_lines = excluded.parser_malformed_lines,
			is_truncated = excluded.is_truncated,
			-- last_write_incremental is deliberately NOT touched on conflict.
			-- A bare upsert rewrites only the session row, not the message
			-- rows, so it is not a re-normalization: the append-only full-parse
			-- path (Claude/Codex, ReplaceMessages=false) upserts the session and
			-- appends new messages while leaving earlier incrementally written
			-- rows in place. Clearing the marker here would make parse-diff
			-- report that still-present benign skew as real drift. The marker is
			-- reset only by a genuine full message replacement
			-- (resetIncrementalMarkerTx), and seeded false on fresh INSERT.
			file_path = excluded.file_path,
			file_size = excluded.file_size,
			file_mtime = excluded.file_mtime,
			next_ordinal = excluded.next_ordinal,
			last_entry_uuid = excluded.last_entry_uuid,
			grok_legacy_turns = excluded.grok_legacy_turns,
			-- COALESCE keeps a known linearity verdict when a caller
			-- upserts without one (e.g. non-parse session writers).
			claude_linear_parse = COALESCE(
				excluded.claude_linear_parse, sessions.claude_linear_parse),
			file_inode = excluded.file_inode,
			file_device = excluded.file_device,
			file_hash = excluded.file_hash,
			structured_pr_links = excluded.structured_pr_links`

const upsertSessionSQL = upsertSessionBaseSQL + `,
			source_missing_at = NULL`

// GrokLegacyTurns is SQLite-only import state. Keep it out of the
// exported session fields used to identify raw content across stores.
func (s *Session) GrokLegacyTurns() int { return s.grokLegacyTurns }

func (s *Session) SetGrokLegacyTurns(turns int) { s.grokLegacyTurns = turns }

// SetAcceptedPlanPrompt records that the session's first prompt is an
// accepted plan, so its first-message preview skips the built-in automation
// patterns when the session is written.
func (s *Session) SetAcceptedPlanPrompt(accepted bool) {
	s.acceptedPlanPrompt = accepted
}

func sessionIsAutomated(s Session) bool {
	return s.IsAutomated ||
		IsAutomatedSessionMetadata(s.SessionKind, s.Entrypoint) ||
		(s.UserMessageCount <= 1 &&
			s.FirstMessage != nil &&
			SnapshotAutomationClassifier().patterns.matches(
				*s.FirstMessage, s.acceptedPlanPrompt,
			))
}

func parserParentSessionID(s Session) *string {
	if s.ParserParentSessionID != nil {
		return s.ParserParentSessionID
	}
	return s.ParentSessionID
}

// RecordParserRelationship records the parser-derived relationship and
// whether its subagent role comes only from headless shape. Call it once on
// parser output, before write-time normalization replaces RelationshipType.
func (s *Session) RecordParserRelationship() {
	rel := ParserSessionRelationship(*s)
	inferred := relationshipInferred(*s, rel)
	s.parserRelationshipType = &rel
	s.relationshipInferred = &inferred
}

// RelationshipProvenance returns the recorded parser relationship and
// inferred flag for internal transport that skips unexported Session fields.
func (s Session) RelationshipProvenance() (parserRel string, inferred bool, ok bool) {
	if s.parserRelationshipType == nil &&
		s.storedParserRelationshipType == nil &&
		s.relationshipInferred == nil {
		return "", false, false
	}
	return PersistedParserRelationship(s), SessionRelationshipInferred(s), true
}

// RestoreRelationshipProvenance restores parser relationship provenance
// decoded from internal transport onto s.
func (s *Session) RestoreRelationshipProvenance(parserRel string, inferred bool) {
	s.parserRelationshipType = &parserRel
	s.relationshipInferred = &inferred
}

// SpawnLinked reports whether a spawn edge or launcher link has given the
// stored session a parent, even one since deleted.
func (s Session) SpawnLinked() bool {
	return s.spawnLinked
}

func upsertSessionArgs(s Session) []any {
	parserRel := ParserSessionRelationship(s)
	inferred := SessionRelationshipInferred(s)
	s.IsAutomated = sessionIsAutomated(s)
	s.RelationshipType = SessionRelationship(s)
	return []any{
		s.ID, s.Project, s.Machine, s.Agent, s.FirstMessage, s.SessionName,
		s.AgentLabel, s.Entrypoint, s.SessionKind,
		s.StartedAt, s.EndedAt, s.MessageCount,
		s.UserMessageCount, s.ParentSessionID, parserParentSessionID(s),
		s.RelationshipType,
		s.TotalOutputTokens, s.PeakContextTokens,
		s.HasTotalOutputTokens, s.HasPeakContextTokens,
		s.IsAutomated,
		s.TerminationStatus,
		s.Cwd, s.StartCwd, s.GitBranch, s.SourceSessionID, s.ForkedFromSessionID,
		s.SourceVersion, s.GroupKey, s.TranscriptFidelity,
		s.ParserMalformedLines,
		s.IsTruncated,
		// last_write_incremental is seeded false on fresh INSERT: a brand-new
		// row starts fully normalized. On conflict the column is left as-is
		// (see upsertSessionSQL) because a bare upsert does not re-normalize
		// the stored messages; only a full message replacement clears it.
		false, s.grokLegacyTurns,
		s.FilePath, s.FileSize, s.FileMtime,
		s.NextOrdinal, s.LastEntryUUID, s.ClaudeLinearParse,
		s.FileInode, s.FileDevice, s.FileHash,
		EncodePRLinks(s.PRLinks),
		EncodePRLinks(s.PRLinks),
		parserRel,
		inferred,
	}
}

// ParserSessionRelationship returns the parser-derived relationship, promoting
// parentless non-interactive sessions to subagent for provenance tracking.
func ParserSessionRelationship(s Session) string {
	if s.parserRelationshipType != nil {
		return *s.parserRelationshipType
	}
	var parent string
	if s.ParentSessionID != nil {
		parent = *s.ParentSessionID
	}
	return string(parser.PromoteParentlessWorker(parent, parser.RelationshipType(s.RelationshipType), s.SessionKind == parser.SessionKindNonInteractive))
}

// PersistedParserRelationship is the parser relationship a replica stores:
// the one ingest recorded, else the one read from SQLite, else the one derived
// from RelationshipType. A session read back from SQLite may hold an effective
// relationship that no longer shows its parser role.
func PersistedParserRelationship(s Session) string {
	if s.parserRelationshipType == nil && s.storedParserRelationshipType != nil {
		return *s.storedParserRelationshipType
	}
	return ParserSessionRelationship(s)
}

// SessionRelationshipInferred reports whether the parser marked s a subagent
// only because it is a parentless headless run.
func SessionRelationshipInferred(s Session) bool {
	if s.relationshipInferred != nil {
		return *s.relationshipInferred
	}
	return relationshipInferred(s, ParserSessionRelationship(s))
}

// relationshipInferred treats RelationshipType as the parser's relationship
// before parentless promotion. Claude marks headless SDK runs as subagents
// itself, so every parentless sdk-cli subagent is inferred; a non-interactive
// session is inferred only when the parser had no explicit subagent marker.
func relationshipInferred(s Session, parserRel string) bool {
	_, rawID := parser.StripHostPrefix(s.ID)
	_, rawSourceID := parser.StripHostPrefix(s.SourceSessionID)
	if parserRel != string(parser.RelSubagent) ||
		(s.ParentSessionID != nil && *s.ParentSessionID != "") ||
		(s.ParserParentSessionID != nil && *s.ParserParentSessionID != "") ||
		strings.HasPrefix(rawID, "agent-") ||
		strings.HasPrefix(rawSourceID, "agent-") {
		return false
	}
	if s.Entrypoint == "sdk-cli" {
		return true
	}
	return s.SessionKind == parser.SessionKindNonInteractive &&
		s.RelationshipType != string(parser.RelSubagent)
}

// SessionRelationship normalizes parentless workers at every session write.
// An automated parentless run that the parser marked subagent only from its
// headless shape stays un-delegated, so Activity counts it as Automated.
// Sessions with a parent, an explicit child marker, or a spawn record keep
// their subagent role.
func SessionRelationship(s Session) string {
	rel := ParserSessionRelationship(s)
	if rel == string(parser.RelSubagent) && s.IsAutomated &&
		(s.ParentSessionID == nil || *s.ParentSessionID == "") &&
		!s.spawnLinked && SessionRelationshipInferred(s) {
		return ""
	}
	return rel
}

// UpsertSession inserts or updates a session.
// Sessions that were permanently deleted (in excluded_sessions)
// or currently in the trash are rejected.
func (db *DB) UpsertSession(ctx context.Context, s Session) error {
	_, err := db.upsertSession(ctx, s, true)
	return err
}

// UpsertSessionPendingContent inserts or updates the session row without
// clearing source-missing state or advancing its stored output totals. Full
// content writers call FinalizeSessionUsageAndDataVersion to publish those
// totals with the parser data_version, and ClearSessionSourceMissing only
// after every required dependent write lands. The returned bool reports
// whether the row was source-missing before the upsert, so callers can
// replace rather than append its retained content.
func (db *DB) UpsertSessionPendingContent(ctx context.Context, s Session) (bool, error) {
	result, err := db.upsertSessionWithOptions(ctx, s, false, true, true)
	return result.sourceMissing, err
}

func (db *DB) upsertSession(ctx context.Context,
	s Session, reviveSourceMissing bool,
) (sessionUpsertResult, error) {
	return db.upsertSessionWithOptions(ctx, s, reviveSourceMissing, false, false)
}

func (db *DB) upsertSessionWithOptions(ctx context.Context,
	s Session, reviveSourceMissing, preserveSnapshotBranch, preserveUsageTotals bool,
) (sessionUpsertResult, error) {
	s = db.sessionForStorage(s)
	db.mu.Lock()
	defer db.mu.Unlock()
	writer := db.getWriter()
	// The upsert leaves stored titles, signals, and findings alone on
	// purpose in full mode; a usage archive must not keep any that predate
	// the policy, so the row is settled in the same transaction.
	tx, err := writer.Begin(ctx)
	if err != nil {
		return sessionUpsertResult{}, fmt.Errorf("beginning session upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if preserveSnapshotBranch && strings.TrimSpace(s.GitBranch) == "" {
		if s.GitBranch, err = resolveSessionGitBranchTx(ctx, tx, s.ID, s.Agent, ""); err != nil {
			return sessionUpsertResult{}, err
		}
	}
	result, err := db.upsertSessionTx(ctx, tx, s, reviveSourceMissing, preserveUsageTotals)
	if err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("committing session upsert: %w", err)
	}
	return result, nil
}

func (db *DB) upsertSessionTx(ctx context.Context, tx *sql.Tx, s Session, reviveSourceMissing, preserveUsageTotals bool) (sessionUpsertResult, error) {
	if err := db.checkArchiveSessionProvenanceTx(ctx, tx, SessionBatchWrite{Session: s}); err != nil {
		return sessionUpsertResult{}, err
	}

	result, err := upsertSessionExec(ctx, tx, s, reviveSourceMissing, preserveUsageTotals)
	if err == nil && s.BumpLocalModifiedAt {
		_, err = tx.ExecContext(ctx, bumpLocalModifiedAtSQL, s.ID)
	}
	if err != nil {
		return result, err
	}
	if result.structuredPRLinksChanged && !db.usageOnlyStorage() {
		if err := refreshSessionPromptPRLinksTx(ctx, tx, s.ID); err != nil {
			return result, err
		}
	}
	if db.usageOnlyStorage() {
		if err := settleUsageOnlySessionTx(tx, s.ID); err != nil {
			return result, err
		}
	}
	return result, nil
}

type sessionUpsertResult struct {
	inserted                 bool
	structuredPRLinksChanged bool
	sourceMissing            bool
	stale                    bool
	previousProject          string
	currentProject           string
}

type sessionWriter interface {
	sqlContextExecer
	sessionExportQuerier
}

func upsertSessionExec(
	ctx context.Context,
	tx sessionWriter,
	s Session,
	reviveSourceMissing, preserveUsageTotals bool,
) (sessionUpsertResult, error) {
	if _, err := ValidateAndSanitizeContext(ctx, &s, nil, nil); err != nil {
		return sessionUpsertResult{}, err
	}

	// Check exclusion/trash state under the write lock to avoid a race with
	// concurrent DeleteSession/EmptyTrash/RestoreSession.
	var excluded int
	err := tx.QueryRowContext(ctx,
		sessionExcludedQuery, s.ID,
	).Scan(&excluded)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sessionUpsertResult{},
			fmt.Errorf("checking exclusion for %s: %w", s.ID, err)
	}
	if excluded == 1 {
		return sessionUpsertResult{}, ErrSessionExcluded
	}
	var previousProject string
	var previousSessionName sql.NullString
	var previousAutomated bool
	var previousParent sql.NullString
	var previousRelationship, previousStructuredPRLinks string
	var previousSpawnLinked bool
	var previousDataVersion int
	var deletedAt, sourceMissingAt sql.NullString
	err = tx.QueryRowContext(ctx,
		"SELECT project, session_name, deleted_at, source_missing_at, is_automated, parent_session_id, relationship_type, structured_pr_links, spawn_linked, data_version "+
			"FROM sessions WHERE id = ?", s.ID,
	).Scan(
		&previousProject, &previousSessionName, &deletedAt, &sourceMissingAt, &previousAutomated,
		&previousParent, &previousRelationship, &previousStructuredPRLinks, &previousSpawnLinked, &previousDataVersion,
	)
	result := sessionUpsertResult{
		inserted:                 errors.Is(err, sql.ErrNoRows),
		structuredPRLinksChanged: err == nil && previousStructuredPRLinks != EncodePRLinks(s.PRLinks),
		stale:                    err == nil && previousDataVersion > 0 && previousDataVersion < dataVersion,
		previousProject:          previousProject,
		currentProject:           s.Project,
	}
	if err != nil && !result.inserted {
		return sessionUpsertResult{},
			fmt.Errorf("checking session %s: %w", s.ID, err)
	}
	if s.PreserveStoredAutomation {
		s.IsAutomated = s.IsAutomated || previousAutomated
	}
	// The upsert keeps the stored spawn record, so a spawned worker whose
	// spawner is gone keeps its subagent role.
	s.spawnLinked = s.spawnLinked || previousSpawnLinked
	if s.PreserveSessionName && !result.inserted {
		if previousSessionName.Valid {
			name := previousSessionName.String
			s.SessionName = &name
		} else {
			s.SessionName = nil
		}
	}
	if deletedAt.Valid {
		return sessionUpsertResult{}, ErrSessionTrashed
	}
	// Only page-shaped IDs can inherit a thread's trash. Ordinary writes
	// retain the exact-row check above without another database query.
	if len(s.ID) > 37 && s.ID[len(s.ID)-37] == '_' {
		var trashed bool
		if err := tx.QueryRowContext(ctx, sessionTrashedQuery, s.ID).Scan(&trashed); err != nil {
			return sessionUpsertResult{}, fmt.Errorf("checking trash for %s: %w", s.ID, err)
		}
		if trashed {
			return sessionUpsertResult{}, ErrSessionTrashed
		}
	}
	result.sourceMissing = sourceMissingAt.Valid

	if preserveUsageTotals {
		// Pending-content writes publish their output totals together with
		// data_version in FinalizeSessionUsageAndDataVersion. Keep the stored
		// values here so an interrupted write cannot pair a new total with an
		// old parser version. A new row starts at zero until that commit.
		storedTotal, storedHasTotal := 0, false
		err := tx.QueryRowContext(ctx,
			`SELECT total_output_tokens, has_total_output_tokens
			 FROM sessions WHERE id = ?`, s.ID,
		).Scan(&storedTotal, &storedHasTotal)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return sessionUpsertResult{},
				fmt.Errorf("reading stored output total for %s: %w", s.ID, err)
		}
		s.TotalOutputTokens = storedTotal
		s.HasTotalOutputTokens = storedHasTotal
	}

	// data_version is intentionally NOT advanced here. The
	// caller must call SetSessionDataVersion only after the
	// associated message rewrite succeeds, so a transient
	// failure to write messages doesn't mark the file as
	// up-to-date and starve the rewrite on the next sync.
	// New rows are seeded with 0 (the default) and bumped to
	// the current version once their messages land.
	query := upsertSessionBaseSQL
	if reviveSourceMissing {
		query = upsertSessionSQL
	}
	_, err = tx.ExecContext(ctx,
		query,
		upsertSessionArgs(s)...,
	)
	if err != nil {
		return sessionUpsertResult{},
			fmt.Errorf("upserting session %s: %w", s.ID, err)
	}
	if preserveUsageTotals {
		// Hold the session one version below current until the caller commits
		// the parsed totals with data_version. The pending row already carries
		// the new file metadata, so without this an ordinary sync would skip
		// the changed file and keep the previous totals after a failed write.
		// Older versions stay as they are (MIN), so a pre-fix session keeps
		// marking itself stale.
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET data_version = MIN(data_version, ?) WHERE id = ?`,
			max(CurrentDataVersion()-1, 0), s.ID,
		); err != nil {
			return sessionUpsertResult{},
				fmt.Errorf("marking pending usage session %s for retry: %w", s.ID, err)
		}
	}
	parentChanged := !nullableStringEqual(previousParent, s.ParentSessionID)
	var linked int
	if result.inserted || parentChanged || previousRelationship != s.RelationshipType {
		if linked, err = applySessionExternalParentsFor(ctx, tx, []string{s.ID}); err != nil {
			return sessionUpsertResult{}, err
		}
	}
	if s.RelationshipType == "subagent" || s.spawnLinked {
		if err := sweepSessionProjectTx(ctx, tx, s.ID); err != nil {
			return result, err
		}
	}
	if _, err := saveLaunchedRuns(ctx, tx, s.ID, s.LaunchedRuns); err != nil {
		return sessionUpsertResult{}, err
	}
	if linked > 0 || s.RelationshipType == "subagent" || s.spawnLinked {
		if err := tx.QueryRowContext(ctx, "SELECT project FROM sessions WHERE id = ?", s.ID).Scan(&result.currentProject); err != nil {
			return result, err
		}
	}
	return result, nil
}

// ClearSessionSourceMissing clears source-missing state after its replacement
// session row, messages, usage events, and data version have all been persisted
// successfully. User trash is never affected.
func (db *DB) ClearSessionSourceMissing(ctx context.Context, id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx, `
		UPDATE sessions
		SET source_missing_at = NULL,
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND source_missing_at IS NOT NULL`, id)
	if err != nil {
		return fmt.Errorf("clearing source-missing state for session %s: %w", id, err)
	}
	return nil
}

// insertSessionIfAbsent inserts a session only when no row with its id exists,
// leaving any existing row untouched (ON CONFLICT DO NOTHING). It is used for
// placeholder rows (e.g. recall import) that must never overwrite a real
// session synced concurrently. Permanently-excluded sessions are still
// rejected so a placeholder cannot resurrect them.
func (db *DB) insertSessionIfAbsent(ctx context.Context, s Session) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	var excluded int
	_ = db.getWriter().QueryRowContext(
		ctx, sessionExcludedQuery, s.ID,
	).Scan(&excluded)
	if excluded == 1 {
		return ErrSessionExcluded
	}
	// A soft-deleted (trashed) session would satisfy ON CONFLICT DO NOTHING and
	// silently leave the import attached to a hidden session. Reject it like
	// UpsertSession does, under the same lock to avoid a restore/delete race.
	var trashed int
	_ = db.getWriter().QueryRowContext(
		ctx, sessionTrashedQuery, s.ID,
	).Scan(&trashed)
	if trashed == 1 {
		return ErrSessionTrashed
	}

	if _, err := db.getWriter().ExecContext(
		ctx, insertSessionIfAbsentSQL, upsertSessionArgs(s)...,
	); err != nil {
		return fmt.Errorf("inserting session %s if absent: %w", s.ID, err)
	}
	return nil
}

// childUsageBatchSize bounds parent_session_id IN (...) chunks for SQLite.
// Overridable in tests to exercise multi-chunk boundaries with small fixtures.
var childUsageBatchSize = maxSQLVars

const childUsageCols = `id, parent_session_id, relationship_type, agent,
	user_message_count, total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens, data_version`

// GetChildSessions returns sessions whose parent_session_id
// matches the given parentID, ordered by started_at ascending.
func (db *DB) GetChildSessions(
	ctx context.Context, parentID string,
) ([]Session, error) {
	query := "SELECT " + sessionBaseCols +
		" FROM sessions WHERE parent_session_id = ?" +
		" AND deleted_at IS NULL" +
		" ORDER BY started_at"
	rows, err := db.getReader().QueryContext(ctx, query, parentID)
	if err != nil {
		return nil, fmt.Errorf(
			"querying child sessions for %s: %w", parentID, err,
		)
	}
	defer rows.Close()

	return scanSessionRows(rows)
}

// GetChildSessionsForUsage returns the lightweight usage fields of direct
// non-deleted children for every supplied parent session ID, grouped by
// parent_session_id and ordered by COALESCE(started_at, created_at) ASC, id ASC.
func (db *DB) GetChildSessionsForUsage(
	ctx context.Context, parentIDs []string,
) (map[string][]UsageDescendant, error) {
	unique := UniqueNonEmptyStrings(parentIDs)
	out := make(map[string][]UsageDescendant, len(unique))
	if len(unique) == 0 {
		return out, ctx.Err()
	}
	err := QueryChunkedSize(unique, childUsageBatchSize, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		query := "SELECT " + childUsageCols +
			" FROM sessions" +
			" WHERE parent_session_id IS NOT NULL" +
			" AND parent_session_id IN " + ph +
			" AND deleted_at IS NULL" +
			" ORDER BY COALESCE(started_at, created_at) ASC, id ASC"
		rows, err := db.getReader().QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("querying child sessions for usage: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var child UsageDescendant
			if err := rows.Scan(
				&child.ID,
				&child.ParentSessionID,
				&child.RelationshipType,
				&child.Agent,
				&child.UserMessageCount,
				&child.TotalOutputTokens,
				&child.PeakContextTokens,
				&child.HasTotalOutputTokens,
				&child.HasPeakContextTokens,
				&child.DataVersion,
			); err != nil {
				return fmt.Errorf("scanning child session for usage: %w", err)
			}
			out[child.ParentSessionID] = append(out[child.ParentSessionID], child)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UniqueNonEmptyStrings returns the unique non-empty strings from values in
// first-seen order.
func UniqueNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func openCodeSessionSQL(alias string) string {
	return fmt.Sprintf(`(%[1]s.agent IN ('opencode', 'kilo', 'mimocode')
	OR (%[1]s.agent = 'icodemate' AND %[1]s.file_path IS NOT NULL AND (%[1]s.file_path LIKE '%%.db#%%' OR %[1]s.file_path LIKE '%%.json')))`, alias)
}

// OpenCode tasks can resume independent sessions, and forks can copy calls.
// Keep the parser's parent for these sessions.
// For other sessions, subagentSpawnerExpr resolves the parent of the session aliased `s`
// from the authoritative tool_calls spawn edges (recorded by the parser
// from toolUseResult.agentId).
//
// A child is normally referenced by exactly one edge, but copied or
// forked history can leave several sessions claiming the same child.
// Resolution must then be a pure function of the stored edges and never
// of the order they arrived, because any single sync may observe only a
// subset of them: a link written from a partial view has to self-correct
// once the rest land, rather than being locked in.
//
// A fork derives from the session it was forked from, so it always
// starts later. Ordering candidates by start time therefore resolves to
// the original spawner from any subset, and converges on the next sync.
//
// started_at has to be NORMALIZED before it is ordered, not compared
// raw. It is TEXT written by timeutil.Format, i.e. time.RFC3339Nano,
// which STRIPS trailing zeros from the fractional second: a whole-second
// start is stored '...T00:00:00Z' while a later one is stored
// '...T00:00:00.1Z', and '.' (0x2E) sorts before 'Z' (0x5A). Raw lexical
// order is therefore not chronological in exactly the case that matters
// here — it ranks a whole-second spawner behind every fractional one and
// would hand the child to a copy. strftime re-renders each value as
// fixed-width '...T00:00:00.000Z', for which lexical order IS
// chronological (to the millisecond; anything closer than that falls
// through to the id key below).
//
// The remaining keys keep that total order well defined:
//   - strftime yields NULL for a started_at that is unset, empty or
//     malformed, and SQLite sorts NULL first, so an unknown start time
//     would otherwise outrank every real one — the leading IS NULL key
//     pushes those candidates last instead.
//   - among candidates whose normalized start times TIE (identical
//     timestamps — a copy shares its source's; sub-millisecond gaps
//     truncated away by %f; or all unknown), the parser-established
//     parent wins if it is one of them. parser_parent_session_id is
//     immutable linker provenance: unlike the effective parent, a
//     copied-only linker pass cannot overwrite it and then make its own
//     provisional choice sticky when the real edge arrives later.
//     Whenever start times DO differ, chronology still decides
//     unconditionally, so parser provenance never preserves a parent
//     that stronger evidence contradicts.
//   - the session id breaks any remaining tie (no parser-established
//     parent among the tied candidates), so resolution still never
//     depends on whichever edge SQLite visited first.
//
// Ranking unknown start times last is a deliberate trade-off: a real
// spawner with no usable started_at loses to a copied spawner that has
// one. Protecting it unconditionally would make the stored parent
// outrank fresher evidence, which is the ingestion-order dependence
// this resolution exists to remove. If the spawner's start time later
// becomes known, its row update re-enters linking and the child
// self-corrects.
//
// The LEFT JOIN keeps an edge whose spawner has no sessions row as a
// last-resort candidate (it sorts with the unknown start times) rather
// than discarding it.
//
// A self-referential edge (tc.session_id = tc.subagent_session_id, only
// reachable from a corrupt or crafted transcript) is never a candidate: a
// session cannot spawn itself, and treating the edge as evidence would
// make the row its own parent and drop it from the hierarchy roots. The
// same guard is applied wherever spawn edges are enumerated (the driver
// sets below, clearDanglingSubagentParentQuery, SubagentChildSessionIDs).
// Push references remain transcript metadata and never grant hierarchy writes.
const activeSubagentSpawnerSQL = `NOT EXISTS (
	SELECT 1 FROM session_push_receipts spr WHERE spr.session_id = tc.session_id
)`

const subagentSpawnerExpr = `
		SELECT tc.session_id
		FROM tool_calls tc
		LEFT JOIN sessions ps ON ps.id = tc.session_id
		WHERE tc.subagent_session_id = s.id
		AND tc.session_id IS NOT s.id
		AND ` + activeSubagentSpawnerSQL + `
		ORDER BY
			(strftime('%Y-%m-%dT%H:%M:%fZ', ps.started_at) IS NULL),
			strftime('%Y-%m-%dT%H:%M:%fZ', ps.started_at),
			(tc.session_id IS NOT s.parser_parent_session_id),
			tc.session_id
		LIMIT 1`

// linkSubagentSessionsQuery re-points every session that carries a spawn edge
// at the spawner subagentSpawnerExpr resolves for it.
//
// The statement is driven from the edges rather than from sessions: `s.id IN
// (SELECT tc.subagent_session_id ...)` lets SQLite seek the partial index
// idx_tool_calls_subagent and then look each child up by primary key, so a
// sync's linking cost scales with the number of spawn edges instead of with
// the size of the archive. The equivalent EXISTS(...) form reads the same but
// plans as a full scan of sessions with a correlated probe per row, which is
// what makes linking on a large archive expensive even when nothing changed.
// The IS NOT NULL filter keeps the candidate list free of NULLs, so the IN
// comparison cannot go three-valued (the partial index carries exactly those
// rows, so the filter is free).
var linkSubagentSessionsQuery = `
	UPDATE sessions AS s
	SET parent_session_id = (` + subagentSpawnerExpr + `
	),
	relationship_type = 'subagent',
	spawn_linked = 1,
	friction_rules_version = '',
	local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
	-- The tool_calls edge (from toolUseResult.agentId) records the actual
	-- spawn, authoritative over the path-derived parent set at parse time.
	-- Nested subagents (depth >= 2) live flat in <main>/subagents/, so path
	-- derivation pins them to the main session AND tags them 'subagent';
	-- the old relationship_type != 'subagent' guard skipped them, leaving
	-- the hierarchy flat.
	--
	-- Update when EITHER the row is not yet 'subagent' (upgrade
	-- continuation/fork/empty) OR the resolved spawner differs from the
	-- stored parent (null-safe IS NOT, so a subagent with a NULL parent is
	-- still linked). Because the resolved spawner depends only on the
	-- stored edges, a row already pointing at it matches neither branch:
	-- linking stays a no-op and does not churn local_modified_at.
	--
	-- spawn_linked records that a spawn edge gave the row a parent, so the
	-- row stays a subagent after its spawner and edges are deleted. A row
	-- already pointing at its spawner either has a transcript parent, which
	-- keeps it a subagent anyway, or got that parent from an earlier link.
	WHERE s.id IN (
		SELECT tc.subagent_session_id FROM tool_calls tc
		WHERE tc.subagent_session_id IS NOT NULL
		AND tc.session_id IS NOT tc.subagent_session_id
		AND ` + activeSubagentSpawnerSQL + `
	)
	` + subagentLinkConditions

var subagentLinkConditions = `AND NOT ` + openCodeSessionSQL("s") + `
	AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr WHERE spr.session_id = s.id)
	AND (
		relationship_type != 'subagent'
		OR parent_session_id IS NOT (` + subagentSpawnerExpr + `
		)
	)`

// LinkSubagentSessions sets parent_session_id and
// relationship_type on sessions referenced by
// tool_calls.subagent_session_id (the authoritative spawn edge).
// A session is updated when it is not yet tagged 'subagent' (e.g.
// a Zencoder session classified as "continuation" from a header
// parentId that is actually a spawned subagent) OR when its stored
// parent disagrees with the spawn edge. The latter re-parents
// nested subagents (depth >= 2), which the parser pins to the main
// session because Claude Code stores every subagent flat under
// <main>/subagents/. Already-correct subagents are left untouched.
//
// See subagentSpawnerExpr for how a child claimed by more than one
// spawner is resolved, and linkSubagentSessionsQuery for why the
// statement is driven from the spawn-edge index: every sync calls this,
// so its cost has to track the number of spawn edges rather than the
// size of the archive. Per-event paths (single-session watcher syncs)
// use LinkSubagentSessionsForSessions instead, which further bounds the
// pass to the changed batch.
func (db *DB) LinkSubagentSessions() error {
	_, err := db.LinkSubagentSessionsContext(context.Background())
	return err
}

// LinkSubagentSessionsContext is LinkSubagentSessions with caller-controlled
// cancellation for bounded sync paths. The count is the number of session
// rows whose parent link changed. Legacy repairs and ordinary linking commit
// together so an error leaves no unreported parent changes.
func (db *DB) LinkSubagentSessionsContext(ctx context.Context) (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("beginning subagent linking: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	repaired, err := repairLegacySelfParentedSessions(ctx, tx)
	if err != nil {
		return 0, err
	}

	delegated, err := repairSessionLinksOnce(ctx, tx, "opencode_subagent_repair_v1", func() (int, error) {
		ids, err := linkSubagentsTx(ctx, tx, repairOpenCodeSubagentsSQL)
		return len(ids), err
	})
	if err != nil {
		return 0, err
	}

	// local_modified_at is bumped so the sync_marker trigger fires and
	// push targets (PostgreSQL and ClickHouse) re-select the linked
	// session: parent_session_id and relationship_type are mirrored
	// columns, but neither is a sync_marker signal, so linking an older
	// session after a mirror's cutoff would otherwise never re-push it
	// (see updateSessionSignalsTx and ReplaceSessionUsageEvents for the
	// same pattern).
	linked, err := linkSubagentsTx(ctx, tx, linkSubagentSessionsQuery)
	if err != nil {
		return 0, fmt.Errorf("linking subagent sessions: %w", err)
	}
	launched, err := applySessionExternalParents(ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing subagent linking: %w", err)
	}
	return repaired + delegated + len(linked) + launched, nil
}

// selfParentRepairStateKey marks the archive as having cleared the
// self-parented rows that linking produced before self-referential spawn
// edges were ignored. See repairLegacySelfParentedSessions.
const selfParentRepairStateKey = "subagent_self_parent_repair_v1"

// clearSelfParentedSessionsSQL repairs any session that points at itself.
// The linker never writes parser_parent_session_id, so when it holds a
// different session that is the path-derived parent the legacy linker
// overwrote, and the row gets it back; otherwise (no parser parent, or the
// column was backfilled from an already self-parented row) the parent is
// cleared. Row-level ingest sanitization (SanitizeSession) and the
// self-edge guard in subagentSpawnerExpr keep new rows out of that state,
// so this only ever matches rows written by earlier builds. The
// archive-rebuild orphan copy applies the same repair to copied rows
// (repairCopiedSessionLinks).
const clearSelfParentedSessionsSQL = `
	UPDATE sessions
	SET parent_session_id = NULLIF(parser_parent_session_id, id),
	friction_rules_version = '',
	local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
	WHERE parent_session_id IS id`

// repairLegacySelfParentedSessions runs clearSelfParentedSessionsSQL once
// per archive. Earlier builds let a self-referential spawn edge resolve to
// the session itself, and because linking now ignores those edges the
// affected rows would never re-enter the linker. The pass is a full scan
// of sessions (parent_session_id IS id cannot use idx_sessions_parent), so
// it is gated by a pg_sync_state marker rather than repeated on every sync.
// The caller commits the marker, repair, and ordinary linking together so a
// failed run retries every change.
func repairLegacySelfParentedSessions(ctx context.Context, tx *sql.Tx) (int, error) {
	return repairSessionLinksOnce(ctx, tx, selfParentRepairStateKey, func() (int, error) {
		res, err := tx.ExecContext(ctx, clearSelfParentedSessionsSQL)
		if err != nil {
			return 0, err
		}
		updated, err := res.RowsAffected()
		return int(updated), err
	})
}

// Reparse cannot reach archived children whose source has disappeared.
// Only ICodeMate's SQLite and legacy JSON stores use OpenCode parent IDs;
// its CLI writes Claude-format JSONL transcripts.
var repairOpenCodeSubagentsSQL = `
	UPDATE sessions AS s
	SET relationship_type = 'subagent',
	    parser_relationship_type = 'subagent',
	    friction_rules_version = '',
	    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
	WHERE parent_session_id <> '' AND COALESCE(relationship_type, '') = ''
	  AND ` + openCodeSessionSQL("s")

func repairSessionLinksOnce(ctx context.Context, tx *sql.Tx, key string, repair func() (int, error)) (int, error) {
	var repaired int
	if err := tx.QueryRowContext(
		ctx,
		"SELECT EXISTS(SELECT 1 FROM pg_sync_state WHERE key = ?)",
		key,
	).Scan(&repaired); err != nil {
		return 0, fmt.Errorf("checking %s: %w", key, err)
	}
	if repaired != 0 {
		return 0, nil
	}
	updated, err := repair()
	if err != nil {
		return 0, fmt.Errorf("running %s: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO pg_sync_state (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO NOTHING`, key); err != nil {
		return 0, fmt.Errorf("recording %s: %w", key, err)
	}
	return updated, nil
}

// linkSubagentSessionsForSessionsQuery is linkSubagentSessionsQuery
// restricted to the children a batch of changed sessions can affect. ph is
// an inPlaceholders list bound twice: once per branch of the UNION.
//
// A changed session can alter linking in exactly two ways, one per branch:
//   - tc.session_id IN ph: the session's transcript carries spawn edges, so
//     every child it claims is re-resolved (idx_tool_calls_session seek).
//     A conflicting edge always arrives through its spawner's transcript,
//     so this branch is what lets a provisional link self-correct — the
//     spawner whose edge just landed is in the batch by definition.
//   - tc.subagent_session_id IN ph: the session is itself a child whose row
//     was rewritten (e.g. re-parsed with a path-derived parent), so its own
//     link is re-resolved (idx_tool_calls_subagent seek).
//
// Sessions outside both branches have unchanged edges, and resolution is a
// pure function of the stored edges (see subagentSpawnerExpr), so their
// links cannot have changed — skipping them is what keeps a single-session
// watcher sync bounded by the batch instead of the archive.
func linkSubagentSessionsForSessionsQuery(ph string) string {
	return `
	UPDATE sessions AS s
	SET parent_session_id = (` + subagentSpawnerExpr + `
	),
	relationship_type = 'subagent',
	spawn_linked = 1,
	friction_rules_version = '',
	local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
	WHERE s.id IN (
		SELECT tc.subagent_session_id FROM tool_calls tc
		WHERE tc.session_id IN ` + ph + `
		AND tc.subagent_session_id IS NOT NULL
		AND tc.session_id IS NOT tc.subagent_session_id
		AND ` + activeSubagentSpawnerSQL + `
		UNION
		SELECT tc.subagent_session_id FROM tool_calls tc
		WHERE tc.subagent_session_id IN ` + ph + `
		AND tc.session_id IS NOT tc.subagent_session_id
		AND ` + activeSubagentSpawnerSQL + `
	)
	` + subagentLinkConditions
}

// clearDanglingSubagentParentQuery repairs a captured former child whose LAST spawn
// edge was removed together with its spawner: both UNION branches of the
// linking statement select from remaining tool_calls, so an edge-less child
// can never be re-resolved there, and its parent now points at a session
// that no longer exists. Clearing is deliberately restricted to that
// dangling case — when the stored parent still exists, only the edge is
// gone, and nothing distinguishes an edge-derived parent (stale) from a
// path-derived one (still valid, e.g. a Claude subagent whose directory
// proves membership), so the safer failure mode is to keep the historical
// claim. relationship_type stays 'subagent'; if an edge reappears, linking
// re-parents the NULL-parent row (see the null-safe IS NOT predicate).
func clearDanglingSubagentParentQuery(ph string) string {
	return `
	UPDATE sessions AS s
	SET parent_session_id = NULL,
	friction_rules_version = '',
	local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
	WHERE s.id IN ` + ph + `
	AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr WHERE spr.session_id = s.id)
	AND s.relationship_type = 'subagent'
	AND s.parent_session_id IS NOT NULL
	AND NOT EXISTS (
		SELECT 1 FROM tool_calls tc WHERE tc.subagent_session_id = s.id
		AND tc.session_id IS NOT tc.subagent_session_id
		AND ` + activeSubagentSpawnerSQL + `
	)
	AND NOT EXISTS (
		SELECT 1 FROM sessions p WHERE p.id = s.parent_session_id
	)`
}

// LinkSubagentSessionsForSessions is LinkSubagentSessions scoped to the
// sessions written by one sync batch: only children reachable from a batch
// member's spawn edges (or batch members that are themselves children) are
// re-resolved. Generic changed-session IDs are deliberately ineligible for
// dangling-parent cleanup: a parser-derived parent may simply not have been
// ingested yet. Destructive cleanup is reserved for former children captured
// before a write that can remove their spawn edges and persisted through
// QueueSubagentParentCleanupRepairs.
// Per-event paths — the session watcher re-syncs a single file
// on every change — must use this form so their linking cost tracks the
// changed batch; bulk paths (full sync, reconciliation, resync) keep the
// global LinkSubagentSessions pass they already coalesce to.
// The returned count includes only committed changes; all chunks commit together.
func (db *DB) LinkSubagentSessionsForSessions(ctx context.Context, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("beginning scoped subagent linking: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	updated, err := linkSubagentSessionsForSessionsTx(ctx, tx, ids)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing scoped subagent linking: %w", err)
	}
	return updated, nil
}

// Spawn evidence can establish the parent only after both transcripts arrive.
func linkSubagentsTx(ctx context.Context, tx sessionWriter, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query+" RETURNING id", args...)
	if err != nil {
		return nil, err
	}
	ids, err := scanStrings(rows)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := sweepSessionProjectTx(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func linkSubagentSessionsForSessionsTx(ctx context.Context, tx *sql.Tx, ids []string) (int, error) {
	updated := 0
	seeds := append([]string{}, ids...)

	// Each id binds twice (once per UNION branch), so halve the chunk to
	// stay within SQLite's bind-variable limit.
	err := QueryChunkedSize(ids, maxSQLVars/2, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		allArgs := append(append([]any{}, args...), args...)
		linked, err := linkSubagentsTx(ctx, tx, linkSubagentSessionsForSessionsQuery(ph), allArgs...)
		if err != nil {
			return fmt.Errorf("linking subagent sessions for %d changed sessions: %w", len(chunk), err)
		}
		seeds = append(seeds, linked...)
		updated += len(linked)
		return nil
	})
	if err != nil {
		return 0, err
	}
	launched, err := applySessionExternalParentsFor(ctx, tx, seeds)
	if err != nil {
		return 0, err
	}
	updated += launched
	return updated, nil
}

// QueueSubagentParentRepairs durably records sessions whose hierarchy must be
// re-evaluated from surviving spawn edges. These generic seeds are never used
// for destructive dangling-parent cleanup; callers that captured a former
// child before removing edges use QueueSubagentParentCleanupRepairs instead.
func (db *DB) QueueSubagentParentRepairs(ctx context.Context, ids []string) error {
	return db.queueSubagentParentRepairs(ctx, ids, false)
}

// QueueSubagentParentCleanupRepairs durably records former children captured
// before an exclusion or message replacement can remove their spawn edges.
// Cleanup intent is separate from ordinary relink work so a newly parsed child
// whose parent has not arrived yet never loses valid parser-derived parentage.
func (db *DB) QueueSubagentParentCleanupRepairs(ctx context.Context, ids []string) error {
	return db.queueSubagentParentRepairs(ctx, ids, true)
}

func (db *DB) queueSubagentParentRepairs(ctx context.Context, ids []string, cleanup bool) error {
	if len(ids) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning subagent parent repair queue update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	repairStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO subagent_parent_repair_queue (session_id) VALUES (?)
		ON CONFLICT(session_id) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("preparing subagent parent repair queue insert: %w", err)
	}
	defer repairStmt.Close()
	var cleanupStmt *sql.Stmt
	if cleanup {
		cleanupStmt, err = tx.PrepareContext(ctx, `
			INSERT INTO subagent_parent_cleanup_queue (session_id) VALUES (?)
			ON CONFLICT(session_id) DO NOTHING`)
		if err != nil {
			return fmt.Errorf(
				"preparing subagent parent cleanup queue insert: %w", err,
			)
		}
		defer cleanupStmt.Close()
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := repairStmt.ExecContext(ctx, id); err != nil {
			return fmt.Errorf("queueing subagent parent repair for %s: %w", id, err)
		}
		if cleanupStmt != nil {
			if _, err := cleanupStmt.ExecContext(ctx, id); err != nil {
				return fmt.Errorf(
					"queueing subagent parent cleanup for %s: %w", id, err,
				)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing subagent parent repair queue: %w", err)
	}
	return nil
}

// RepairQueuedSubagentParents re-evaluates every durably queued session and
// clears the queue in the same transaction. A failed link or cleanup rolls
// back both the hierarchy changes and queue deletion so a later sync retries
// the exact IDs even when their original spawn edges have disappeared.
func (db *DB) RepairQueuedSubagentParents() error {
	_, err := db.RepairQueuedSubagentParentsContext(context.Background(), nil)
	return err
}

// RepairQueuedSubagentParentsContext is RepairQueuedSubagentParents with
// caller-controlled cancellation and optional batch progress. Progress counts
// checked queue entries, including missing sessions and unchanged parents. The
// final callback precedes commit. With a yield, each page commits before the
// archive turn is released; an error leaves later pages queued for retry.
// The callback runs under the writer lock and must not call back into DB.
// The returned count includes session rows changed by committed linking and cleanup.
func (db *DB) RepairQueuedSubagentParentsContext(
	ctx context.Context, onProgress func(done, total int), yields ...func() error,
) (int, error) {
	var yield func() error
	if len(yields) > 0 {
		yield = yields[0]
	}
	db.mu.Lock()
	defer db.mu.Unlock()

	var pending int
	err := db.getWriter().QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM subagent_parent_repair_queue)
		    OR EXISTS(SELECT 1 FROM subagent_parent_cleanup_queue)
		    OR EXISTS(SELECT 1 FROM pg_sync_state WHERE key = ?)`,
		subagentParentRepairQueueStateKey,
	).Scan(&pending)
	if err != nil {
		return 0, fmt.Errorf("checking subagent parent repair queue: %w", err)
	}
	if pending == 0 {
		return 0, nil
	}
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("beginning queued subagent parent repair: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateLegacySubagentParentRepairQueueTx(ctx, tx); err != nil {
		return 0, err
	}
	updated := 0
	var done, total int
	if onProgress != nil {
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM (
				SELECT session_id FROM subagent_parent_repair_queue
				UNION
				SELECT session_id FROM subagent_parent_cleanup_queue
			)`).Scan(&total); err != nil {
			return 0, fmt.Errorf("counting queued subagent parent repairs: %w", err)
		}
		if total > 0 {
			onProgress(0, total)
		}
	}
	for {
		ids, err := func() ([]string, error) {
			rows, err := tx.QueryContext(ctx, `
			SELECT session_id FROM subagent_parent_repair_queue
			UNION
			SELECT session_id FROM subagent_parent_cleanup_queue
			ORDER BY session_id LIMIT ?`, maxSQLVars/2)
			if err != nil {
				return nil, fmt.Errorf("listing queued subagent parent repairs: %w", err)
			}
			defer rows.Close()
			ids := make([]string, 0, maxSQLVars/2)
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, fmt.Errorf("scanning queued subagent parent repair: %w", err)
				}
				ids = append(ids, id)
			}
			rowsErr := rows.Err()
			rows.Close()
			if rowsErr != nil {
				return nil, fmt.Errorf("iterating queued subagent parent repairs: %w", rowsErr)
			}
			return ids, nil
		}()
		if err != nil {
			return 0, err
		}
		if len(ids) == 0 {
			break
		}

		chunk := ids
		ph, args := InPlaceholders(chunk)
		allArgs := append(append([]any{}, args...), args...)
		linked, err := linkSubagentsTx(ctx, tx, linkSubagentSessionsForSessionsQuery(ph), allArgs...)
		if err != nil {
			return 0, fmt.Errorf("linking queued subagent parents for %d sessions: %w", len(chunk), err)
		}
		updated += len(linked)
		cleanupSeeds := `(SELECT session_id
			FROM subagent_parent_cleanup_queue WHERE session_id IN ` + ph + `)`
		res, err := tx.ExecContext(ctx,
			clearDanglingSubagentParentQuery(cleanupSeeds), args...,
		)
		if err != nil {
			return 0, fmt.Errorf(
				"clearing queued dangling subagent parents for %d "+
					"sessions: %w",
				len(chunk), err,
			)
		}
		cleared, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("counting queued dangling-parent repairs: %w", err)
		}
		updated += int(cleared)
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM subagent_parent_cleanup_queue WHERE session_id IN "+ph,
			args...,
		); err != nil {
			return 0, fmt.Errorf(
				"clearing %d queued subagent parent cleanups: %w",
				len(chunk), err,
			)
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM subagent_parent_repair_queue WHERE session_id IN "+ph,
			args...,
		); err != nil {
			return 0, fmt.Errorf(
				"clearing %d queued subagent parent repairs: %w",
				len(chunk), err,
			)
		}
		done += len(chunk)
		if onProgress != nil {
			onProgress(done, total)
		}
		if yield != nil {
			var more bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM subagent_parent_repair_queue)
				OR EXISTS(SELECT 1 FROM subagent_parent_cleanup_queue)`).Scan(&more); err != nil {
				return updated, fmt.Errorf("checking remaining subagent parent repairs: %w", err)
			}
			if more {
				if err := tx.Commit(); err != nil {
					return updated, fmt.Errorf("committing queued subagent parent repair: %w", err)
				}
				db.mu.Unlock()
				err := yield()
				db.mu.Lock()
				if err != nil {
					return updated, err
				}
				next, err := db.getWriter().BeginTx(ctx, nil)
				if err != nil {
					return updated, fmt.Errorf("beginning queued subagent parent repair: %w", err)
				}
				tx = next
			}
		}
	}
	launched, err := applySessionExternalParents(ctx, tx)
	if err != nil {
		return 0, err
	}
	updated += launched
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing queued subagent parent repair: %w", err)
	}
	return updated, nil
}

func migrateLegacySubagentParentRepairQueueTx(
	ctx context.Context, tx *sql.Tx,
) error {
	var encoded string
	err := tx.QueryRowContext(ctx,
		"SELECT value FROM pg_sync_state WHERE key = ?",
		subagentParentRepairQueueStateKey,
	).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading legacy subagent parent repair queue: %w", err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(encoded), &ids); err != nil {
		return fmt.Errorf("decoding legacy subagent parent repair queue: %w", err)
	}
	repairStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO subagent_parent_repair_queue (session_id) VALUES (?)
		ON CONFLICT(session_id) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("preparing legacy subagent parent repair migration: %w", err)
	}
	defer repairStmt.Close()
	cleanupStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO subagent_parent_cleanup_queue (session_id) VALUES (?)
		ON CONFLICT(session_id) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("preparing legacy subagent parent cleanup migration: %w", err)
	}
	defer cleanupStmt.Close()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := repairStmt.ExecContext(ctx, id); err != nil {
			return fmt.Errorf("migrating legacy subagent parent repair for %s: %w", id, err)
		}
		// The JSON queue predates generic post-write and attempted-session
		// seeds; every legacy ID was captured before a destructive write and
		// therefore carries cleanup intent.
		if _, err := cleanupStmt.ExecContext(ctx, id); err != nil {
			return fmt.Errorf(
				"migrating legacy subagent parent cleanup for %s: %w", id, err,
			)
		}
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM pg_sync_state WHERE key = ?",
		subagentParentRepairQueueStateKey,
	); err != nil {
		return fmt.Errorf("clearing legacy subagent parent repair queue: %w", err)
	}
	return nil
}

// SubagentChildSessionIDs returns the distinct children the given sessions'
// spawn edges currently reference (tool_calls.subagent_session_id). Sync
// captures this BEFORE a full rewrite or parser-exclusion delete: those
// writes cascade tool_calls away, and LinkSubagentSessionsForSessions
// discovers children only through post-write edges, so a child whose edge is
// about to disappear must be carried into the scoped batch explicitly to be
// re-resolved against its remaining spawners.
func (db *DB) SubagentChildSessionIDs(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var children []string
	err := queryChunked(ids, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := db.getReader().Query(ctx, `
			SELECT DISTINCT tc.subagent_session_id
			FROM tool_calls tc
			WHERE tc.session_id IN `+ph+`
			AND tc.subagent_session_id IS NOT NULL
			AND tc.session_id IS NOT tc.subagent_session_id
			AND `+activeSubagentSpawnerSQL+`
			AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr
				WHERE spr.session_id = tc.subagent_session_id)`, args...)
		if err != nil {
			return fmt.Errorf(
				"listing subagent children of %d sessions: %w",
				len(chunk), err,
			)
		}
		defer rows.Close()
		for rows.Next() {
			var child string
			if err := rows.Scan(&child); err != nil {
				return fmt.Errorf("scanning subagent child: %w", err)
			}
			children = append(children, child)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return children, nil
}

// GetSessionFileInfo returns file_size and file_mtime for a session. Used for
// fast skip checks during sync. Missing sources are excluded so an identical
// source restoration cannot be mistaken for fresh.
func (db *DB) GetSessionFileInfo(ctx context.Context,
	id string,
) (size int64, mtime int64, ok bool) {
	var s, m sql.NullInt64
	err := db.getReader().QueryRow(ctx,
		"SELECT file_size, file_mtime FROM sessions WHERE id = ?"+
			" AND source_missing_at IS NULL",
		id,
	).Scan(&s, &m)
	if err != nil {
		return 0, 0, false
	}
	return s.Int64, m.Int64, true
}

// GetSessionFileHash returns file_hash for a non-source-missing session. The
// bool is false when no eligible session exists or the column is NULL.
func (db *DB) GetSessionFileHash(ctx context.Context, id string) (hash string, ok bool) {
	var h sql.NullString
	err := db.getReader().QueryRow(ctx,
		"SELECT file_hash FROM sessions WHERE id = ?"+
			" AND source_missing_at IS NULL",
		id,
	).Scan(&h)
	if err != nil || !h.Valid {
		return "", false
	}
	return h.String, true
}

// GetSessionFilePathNotSourceMissing returns the stored file_path for a
// session unless its source is missing. Freshness gates use
// it to decide whether a canonical primary row still vouches for its source: a
// source-missing row must not, or a rowless source could never be marked
// fresh, while a user-trashed row keeps its path so trash handling is
// unchanged. It returns "" when no eligible row exists or file_path is NULL.
func (db *DB) GetSessionFilePathNotSourceMissing(ctx context.Context, id string) string {
	var fp sql.NullString
	err := db.getReader().QueryRow(ctx,
		"SELECT file_path FROM sessions WHERE id = ?"+
			" AND source_missing_at IS NULL",
		id,
	).Scan(&fp)
	if err != nil || !fp.Valid {
		return ""
	}
	return fp.String
}

// GetSessionFilePath returns the stored file_path for a session,
// or empty string if not found or NULL.
func (db *DB) GetSessionFilePath(ctx context.Context, id string) string {
	var fp sql.NullString
	err := db.getReader().QueryRow(ctx,
		"SELECT file_path FROM sessions WHERE id = ?", id,
	).Scan(&fp)
	if err != nil || !fp.Valid {
		return ""
	}
	return fp.String
}

const bumpLocalModifiedAtSQL = `UPDATE sessions SET local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
	WHERE id = ? AND deleted_at IS NULL`

// BumpLocalModifiedAt stamps the current time as local_modified_at so
// incremental PG push picks up metadata changes (e.g. session_name updates
// on the importer skip path) that don't go through the file-based sync path.
func (db *DB) BumpLocalModifiedAt(ctx context.Context, id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx, bumpLocalModifiedAtSQL, id)
	return err
}

// RefreshSessionName updates only session_name and bumps local_modified_at
// in a single targeted UPDATE. Use this on re-import skip paths where the
// full UpsertSession is unsafe because the caller does not have a complete
// row to avoid overwriting existing fields with zero values.
func (db *DB) RefreshSessionName(ctx context.Context, id string, sessionName *string) error {
	return db.refreshSessionName(ctx, id, sessionName, false)
}

// RefreshNativeSessionName is RefreshSessionName for a title owned by the
// agent's own store. It also updates trashed rows so a restore shows the
// agent's current title.
func (db *DB) RefreshNativeSessionName(ctx context.Context, id string, sessionName *string) error {
	return db.refreshSessionName(ctx, id, sessionName, true)
}

func (db *DB) refreshSessionName(ctx context.Context, id string, sessionName *string, includeTrashed bool) error {
	if db.usageOnlyStorage() {
		sessionName = nil
	}
	if sessionName != nil {
		clean := *sessionName
		var stats ValidationStats
		sanitizeStringField(&clean, &stats)
		sessionName = &clean
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx,
		`UPDATE sessions
		 SET session_name = ?,
		     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ? AND (? OR deleted_at IS NULL)`,
		sessionName, id, includeTrashed,
	)
	if err != nil {
		return err
	}
	if db.usageOnlyStorage() {
		if err := clearUsageOnlyTextTx(tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FindSessionIDsByPartial returns up to limit session IDs that contain the
// given literal, case-sensitive substring. Used by CLI lookups so users can
// reference sessions by a short prefix shown in list output.
// Excludes soft-deleted sessions.
func (db *DB) FindSessionIDsByPartial(
	ctx context.Context, partial string, limit int,
) ([]string, error) {
	if partial == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := db.getReader().QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE instr(id, ?) > 0 AND deleted_at IS NULL
		 ORDER BY COALESCE(
		     NULLIF(ended_at, ''),
		     NULLIF(started_at, ''),
		     created_at
		 ) DESC
		 LIMIT ?`,
		partial, limit,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"finding sessions by partial id %q: %w",
			partial, err,
		)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning session id: %w", err,
			)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SessionIDTail returns the part of a session ID after its last ':' or '~'
// delimiter, or the whole ID when it has neither. Every ID that
// FindSessionIDsByRawSuffix matches for raw has the same tail as raw, so
// backends index the tail and seek on it before checking the exact
// suffix forms.
func SessionIDTail(id string) string {
	return id[strings.LastIndexAny(id, ":~")+1:]
}

// sqliteSessionIDTailExpr computes SessionIDTail(id) with SQLite core
// functions, which have no reverse search. It maps '~' to ':', trims every
// character after the last ':' to find the prefix ending at that delimiter,
// and removes that prefix. The prefix ends in ':' and the tail has none, so
// the replace removes only the leading copy. replace() returns its input
// unchanged for an empty pattern, so an ID with no delimiter is its own
// tail. idx_sessions_id_tail indexes this exact expression.
const sqliteSessionIDTailExpr = `replace(replace(id, '~', ':'),
	rtrim(replace(id, '~', ':'), replace(replace(id, '~', ''), ':', '')), '')`

// rawSuffixLookupSQL binds ?1 raw, ?2 limit, and ?3 SessionIDTail(raw).
const rawSuffixLookupSQL = `SELECT id FROM sessions
	WHERE ` + sqliteSessionIDTailExpr + ` = ?3
	  AND (id = ?1
	       OR SUBSTR(id, -(LENGTH(?1) + 1)) IN (':' || ?1, '~' || ?1))
	  AND deleted_at IS NULL
	ORDER BY (id = ?1) DESC,
	         COALESCE(
	             NULLIF(ended_at, ''),
	             NULLIF(started_at, ''),
	             created_at
	         ) DESC
	LIMIT ?2`

// FindSessionIDsByRawSuffix returns up to limit session IDs whose
// stored id is either the exact raw input or the raw input
// preceded by an agent or host prefix (e.g. "codex:<uuid>" or
// "host~<uuid>"). The suffix
// comparison uses SUBSTR rather than LIKE so that SQL wildcard
// characters ('_' and '%') present in session IDs (which permit
// underscores) are compared literally instead of matching any
// character. The tail predicate lets SQLite seek idx_sessions_id_tail.
// Results are sorted by most recently active first.
// Excludes soft-deleted sessions.
func (db *DB) FindSessionIDsByRawSuffix(
	ctx context.Context, raw string, limit int,
) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := db.getReader().QueryContext(ctx,
		rawSuffixLookupSQL, raw, limit, SessionIDTail(raw),
	)
	if err != nil {
		return nil, fmt.Errorf(
			"finding sessions by raw suffix %q: %w",
			raw, err,
		)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning session id: %w", err,
			)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// CodexRevertPageSessionIDs returns the ids of stored, non-deleted sessions
// whose id starts with threadSessionID + "_" (Codex revert pages of that
// thread, codex:<thread>_<rollout>). It compares an id range, not LIKE,
// because '_' is a wildcard in LIKE and valid in session ids.
func (db *DB) CodexRevertPageSessionIDs(
	ctx context.Context, threadSessionID string,
) ([]string, error) {
	if threadSessionID == "" {
		return nil, nil
	}
	// '`' is the byte after '_', so the range holds exactly the ids with the "_" prefix.
	rows, err := db.getReader().QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE id > ?1 AND id < ?2 AND deleted_at IS NULL
		 ORDER BY id`,
		threadSessionID+"_", threadSessionID+"`",
	)
	if err != nil {
		return nil, fmt.Errorf(
			"finding codex revert pages of %q: %w",
			threadSessionID, err,
		)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning session id: %w", err,
			)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetSessionDataVersion returns the data_version for a session.
// Returns 0 when the session does not exist.
func (db *DB) GetSessionDataVersion(ctx context.Context, id string) int {
	var v int
	err := db.getReader().QueryRow(ctx,
		"SELECT data_version FROM sessions WHERE id = ?", id,
	).Scan(&v)
	if err != nil {
		return 0
	}
	return v
}

// SetSessionDataVersion stamps the parser data_version on a
// session row. Call this only after the associated message
// rewrite has succeeded -- skipping it on failure ensures the
// next sync re-parses the file instead of treating it as
// already current. Bumps local_modified_at so the change
// propagates through the next pg push.
func (db *DB) SetSessionDataVersion(ctx context.Context, id string, version int) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().Exec(ctx,
		`UPDATE sessions SET
			data_version = ?,
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?`,
		version, id,
	)
	if err != nil {
		return fmt.Errorf(
			"setting data_version for %s: %w", id, err,
		)
	}
	return nil
}

// SetSessionDataVersions atomically stamps the parser data_version on every
// listed session. This is used when several session rows represent one source:
// either every member becomes current, or all remain eligible for retry.
func (db *DB) SetSessionDataVersions(ids []string, version int) error {
	return db.SetSessionDataVersionsContext(
		context.Background(), ids, version,
	)
}

// SetSessionDataVersionsContext stamps parser versions within ctx.
func (db *DB) SetSessionDataVersionsContext(
	ctx context.Context, ids []string, version int,
) error {
	return db.setSessionDataVersions(ctx, ids, version, true)
}

// SetExistingSessionDataVersions atomically caps the data version of every
// listed session that already exists, ignoring IDs that have not been inserted
// yet. A session stored below version keeps its version: its stored totals were
// read under that version until a parse succeeds and promotes it.
func (db *DB) SetExistingSessionDataVersions(
	ctx context.Context, ids []string, version int,
) error {
	return db.setSessionDataVersions(ctx, ids, version, false)
}

func (db *DB) setSessionDataVersions(
	ctx context.Context, ids []string, version int, requireAll bool,
) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning data version update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Staging caps the version at the existing one: a session stored before
	// the staged version must not be read as parsed by it if the write fails.
	updateSQL := `UPDATE sessions SET
				data_version = ?,
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?`
	if !requireAll {
		updateSQL = `UPDATE sessions SET
				data_version = MIN(data_version, ?),
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?`
	}
	for _, id := range ids {
		result, err := tx.ExecContext(ctx, updateSQL, version, id)
		if err != nil {
			return fmt.Errorf(
				"setting data_version for %s: %w", id, err,
			)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf(
				"checking data_version update for %s: %w", id, err,
			)
		}
		if rows == 0 && !requireAll {
			continue
		}
		if rows != 1 {
			return fmt.Errorf(
				"setting data_version for %s: session not found", id,
			)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing data version update: %w", err)
	}
	return nil
}

// GetSessionMessageCount returns the message_count for a
// session. Returns (0, false) when the session does not exist.
func (db *DB) GetSessionMessageCount(ctx context.Context,
	id string,
) (count int, ok bool) {
	err := db.getReader().QueryRow(ctx,
		"SELECT message_count FROM sessions WHERE id = ?",
		id,
	).Scan(&count)
	if err != nil {
		return 0, false
	}
	return count, true
}

// SessionVersionMarker returns a compact marker for one or more
// version fields. Inputs are length-framed so adjacent fields cannot
// collide by concatenation.
func SessionVersionMarker(parts ...string) int64 {
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64
	write := func(s string) {
		for _, b := range []byte(s) {
			h ^= uint64(b)
			h *= prime64
		}
	}
	for _, part := range parts {
		write(fmt.Sprintf("%d:", len(part)))
		write(part)
	}
	return int64(h)
}

const sessionVersionColumns = `message_count, COALESCE(file_mtime, 0), COALESCE(file_hash, ''), COALESCE(local_modified_at, ''), COALESCE(sync_marker, ''), (SELECT json_group_array(label) FROM (SELECT label FROM session_labels WHERE session_id = sessions.id ORDER BY label)), COALESCE(parent_session_id, ''), relationship_type, COALESCE((SELECT ep.parent_session_id FROM session_external_parents ep WHERE ep.session_id = sessions.id), '')`

type sessionVersionRow struct {
	count                                                          int
	mtime                                                          int64
	hash, modified, marker, labels, parent, relationship, launcher string
}

func (v *sessionVersionRow) fields() []any {
	return []any{&v.count, &v.mtime, &v.hash, &v.modified, &v.marker, &v.labels, &v.parent, &v.relationship, &v.launcher}
}

func (v *sessionVersionRow) version() int64 {
	return SessionVersionMarker(strconv.FormatInt(v.mtime, 10), v.hash, v.modified, v.marker, v.labels, v.parent, v.relationship, v.launcher)
}

// GetSessionVersion returns the message count and a compact version marker.
func (db *DB) GetSessionVersion(ctx context.Context, id string) (int, int64, bool) {
	var v sessionVersionRow
	err := db.getReader().QueryRow(ctx, "SELECT "+sessionVersionColumns+" FROM sessions WHERE id = ?", id).Scan(v.fields()...)
	if err != nil {
		return 0, 0, false
	}
	return v.count, v.version(), true
}

// IncrementalInfo holds the data needed for incremental
// re-parsing of an append-only session file. FirstMessage is
// the currently stored preview text; the sync engine uses it to
// decide whether the Claude parser's skip-command path has left
// the preview empty and a full parse should be forced.
type IncrementalInfo struct {
	ID                   string
	Project              string
	SourceProject        string
	Machine              string
	Cwd                  string
	AgentLabel           string
	Entrypoint           string
	SessionKind          string
	RecordedGitRemote    string // source-recorded URL, separate from preserved identity
	FileSize             int64
	FileMtime            int64
	NextOrdinal          int
	LastEntryUUID        string
	ClaudeLinearParse    *bool
	FileInode            int64
	FileDevice           int64
	MsgCount             int
	UserMsgCount         int
	FirstMessage         string
	TotalOutputTokens    int
	PeakContextTokens    int
	HasTotalOutputTokens bool
	HasPeakContextTokens bool
	IsTruncated          bool
	// PendingUsageOrdinal is the newest usage-less non-reasoning assistant in the current turn.
	// Reasoning can take usage only while it is the newest assistant; see CodexCollectingSink.
	PendingUsageOrdinal *int
	// NewestReasoningUsageOrdinal is the newest assistant when it is usage-less reasoning.
	NewestReasoningUsageOrdinal *int
	// UsageTargetsExact reports whether stored rows retain the information needed to find targets.
	UsageTargetsExact bool
}

// MessageTokenUsageUpdate applies token metadata to an assistant message
// that was committed in an earlier incremental batch.
type MessageTokenUsageUpdate struct {
	Ordinal          int
	TokenUsage       jsontext.Value
	ContextTokens    int
	OutputTokens     int
	HasContextTokens bool
	HasOutputTokens  bool
}

type IncrementalSessionUpdate struct {
	EndedAt                  *string
	TerminationStatus        *string
	MsgCount                 int
	UserMsgCount             int
	FileSize                 int64
	FileMtime                int64
	FileHash                 *string
	NextOrdinal              int
	LastEntryUUID            string
	TotalOutputTokens        int
	PeakContextTokens        int
	HasTotalOutputTokens     bool
	HasPeakContextTokens     bool
	SubagentLinks            []ToolCallSubagentLink
	ToolCallResultUpdates    []ToolCallResultUpdate
	MessageTokenUsageUpdates []MessageTokenUsageUpdate
	// Checkpoint/CheckpointBlobs are the machine-local parser checkpoint
	// metadata and lazy payload to persist in the same transaction as this
	// delta. nil keeps any existing checkpoint.
	Checkpoint              *ParserCheckpoint
	CheckpointBlobs         *ParserCheckpointBlobs
	BlockedResultCategories map[string]bool
	// ReplaceFromOrdinal, when set, marks the caller's message slice as
	// the replacement for every stored row at or after that ordinal
	// rather than an append. Earlier rows are left untouched. The session
	// aggregates are adjusted by the replaced and inserted rows' own
	// totals, so the count and token fields above are ignored.
	ReplaceFromOrdinal *int
	// SignalMaintainer, when set, computes the incremental signal/secret
	// delta inside the write transaction (after messages and result
	// updates are applied). nil keeps the legacy behavior: signals are
	// invalidated and recomputed by the debounced full path.
	SignalMaintainer SignalMaintainer
}

type ToolCallSubagentLink struct {
	ToolUseID         string
	SubagentSessionID string
	ResultContent     string
	ResultContentLen  int
	ResultEvents      []ToolResultEvent
	HasResult         bool
}

// ToolCallPosition identifies one stored tool-call occurrence by its stable
// normalized message ordinal and call index.
type ToolCallPosition struct {
	MessageOrdinal int
	CallIndex      int
}

// ToolCallResultUpdate carries result events for one exact tool-call occurrence
// that already exists in the database. ToolUseID remains a provider identity
// check; Position is the authoritative target when providers reuse call IDs.
type ToolCallResultUpdate struct {
	ToolUseID string
	Position  ToolCallPosition
	Events    []ToolResultEvent
}

// GetSessionForIncremental returns session state needed for incremental
// parsing, looked up by agent and file_path. Returns false when the scoped path
// is unknown or maps to multiple sessions (e.g. Claude DAG forks), since
// incremental parsing cannot update multiple sessions from a single append.
func (db *DB) GetSessionForIncremental(ctx context.Context,
	path, agent string,
) (*IncrementalInfo, bool) {
	// Bail out if the file maps to more than one session
	// (Claude fork/subagent splits).
	var count int
	err := db.getReader().QueryRow(ctx,
		`SELECT COUNT(*) FROM sessions
		 WHERE file_path = ?
		   AND agent = ?
		   AND deleted_at IS NULL
		   AND source_missing_at IS NULL`, path,
		agent,
	).Scan(&count)
	if err != nil || count != 1 {
		return nil, false
	}

	var info IncrementalInfo
	var fs, fm, fi, fd, pendingUsageOrdinal, reasoningOrdinal sql.NullInt64
	var firstMsg, lastEntryUUID sql.NullString
	var linearParse sql.NullBool
	var storedDataVersion int
	err = db.getReader().QueryRow(ctx,
		// Orphan tool results are flushed after the parser assigns usage, so they are not turn boundaries.
		`WITH turn_boundary AS MATERIALIZED (
			SELECT MAX(u.ordinal) AS ordinal FROM messages u
			WHERE u.session_id = (SELECT id FROM sessions WHERE file_path = ? AND agent = ? AND deleted_at IS NULL AND source_missing_at IS NULL)
			  AND u.role = 'user' AND u.source_subtype <> 'tool_result'
		)
		SELECT s.id, s.project, COALESCE(snap.project, ''),
			COALESCE(snap.recorded_git_remote, ''),
			s.machine, s.cwd, s.agent_label, s.entrypoint, s.session_kind,
			file_size, file_mtime,
			next_ordinal, last_entry_uuid, claude_linear_parse,
			file_inode, file_device,
			message_count, user_message_count,
			first_message,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens, s.is_truncated, s.data_version,
			(SELECT m.ordinal
			 FROM messages m
			 WHERE m.session_id = s.id
			   AND m.role = 'assistant'
			   AND m.is_system = 0
			   AND m.source_subtype <> '`+parser.SourceSubtypeCodexPatchEvent+`'
			   AND NOT (m.has_thinking = 1 AND m.has_tool_use = 0)
			   AND (m.token_usage IS NULL OR length(m.token_usage) = 0)
			   AND m.ordinal > COALESCE((SELECT ordinal FROM turn_boundary), -1)
			 ORDER BY m.ordinal DESC
			 LIMIT 1),
			(SELECT ordinal FROM (
			 SELECT m.ordinal, m.has_thinking, m.has_tool_use, m.token_usage
			 FROM messages m
			 WHERE m.session_id = s.id AND m.role = 'assistant' AND m.is_system = 0 AND m.source_subtype <> '`+parser.SourceSubtypeCodexPatchEvent+`'
			   AND m.ordinal > COALESCE((SELECT ordinal FROM turn_boundary), -1)
			 ORDER BY m.ordinal DESC LIMIT 1
			) WHERE has_thinking = 1 AND has_tool_use = 0
			  AND (token_usage IS NULL OR length(token_usage) = 0))
		 FROM sessions s
		 LEFT JOIN session_project_identity_snapshots snap
		   ON snap.session_id = s.id
		 WHERE s.file_path = ?
		   AND s.agent = ?
		   AND s.deleted_at IS NULL
		   AND s.source_missing_at IS NULL`,
		path, agent, path, agent,
	).Scan(
		&info.ID, &info.Project, &info.SourceProject,
		&info.RecordedGitRemote,
		&info.Machine, &info.Cwd,
		&info.AgentLabel, &info.Entrypoint, &info.SessionKind,
		&fs, &fm, &info.NextOrdinal, &lastEntryUUID, &linearParse,
		&fi, &fd,
		&info.MsgCount, &info.UserMsgCount,
		&firstMsg,
		&info.TotalOutputTokens, &info.PeakContextTokens,
		&info.HasTotalOutputTokens, &info.HasPeakContextTokens, &info.IsTruncated, &storedDataVersion,
		&pendingUsageOrdinal, &reasoningOrdinal,
	)
	if err != nil {
		return nil, false
	}
	if firstMsg.Valid {
		info.FirstMessage = firstMsg.String
	}
	if lastEntryUUID.Valid {
		info.LastEntryUUID = lastEntryUUID.String
	}
	if linearParse.Valid {
		info.ClaudeLinearParse = &linearParse.Bool
	}
	if fs.Valid {
		info.FileSize = fs.Int64
	}
	if fm.Valid {
		info.FileMtime = fm.Int64
	}
	if fi.Valid {
		info.FileInode = fi.Int64
	}
	if fd.Valid {
		info.FileDevice = fd.Int64
	}
	info.UsageTargetsExact = !db.usageOnlyStorage() || (codexUsageAgent(agent) && storedDataVersion >= codexUsageClassificationDataVersion)
	if info.UsageTargetsExact && pendingUsageOrdinal.Valid {
		ordinal := int(pendingUsageOrdinal.Int64)
		info.PendingUsageOrdinal = &ordinal
	}
	if info.UsageTargetsExact && reasoningOrdinal.Valid {
		ordinal := int(reasoningOrdinal.Int64)
		info.NewestReasoningUsageOrdinal = &ordinal
	}
	info.HasTotalOutputTokens =
		info.HasTotalOutputTokens || info.TotalOutputTokens != 0
	info.HasPeakContextTokens =
		info.HasPeakContextTokens || info.PeakContextTokens != 0
	return &info, true
}

// FileIdentityChanged reports whether any active session row for path has a
// known file identity that differs from the current file identity.
func (db *DB) FileIdentityChanged(ctx context.Context, path string, inode, device int64) bool {
	if path == "" || inode == 0 || device == 0 {
		return false
	}

	var count int
	err := db.getReader().QueryRow(ctx,
		`SELECT COUNT(*)
		 FROM sessions
		 WHERE file_path = ?
		   AND deleted_at IS NULL
		   AND source_missing_at IS NULL
		   AND file_inode IS NOT NULL
		   AND file_device IS NOT NULL
		   AND file_inode != 0
		   AND file_device != 0
		   AND (file_inode != ? OR file_device != ?)`,
		path, inode, device,
	).Scan(&count)
	return err == nil && count > 0
}

// UpdateSessionIncremental updates only the fields that change
// during an incremental append: ended_at, message_count,
// user_message_count, file_size, file_mtime, optional file_hash, token
// aggregates, and termination_status. All values are absolute (not deltas)
// so the update is idempotent on retry.
//
// is_automated is recomputed from the stored transcript's first
// user message (falling back to first_message for legacy rows)
// and the new user_message_count so that classifier additions
// reach rows that only ever take the incremental path. Without
// this, a row whose first parse predates a new pattern would stay
// is_automated=0 indefinitely (UpsertSession sets the flag once
// at insert; the incremental path never re-evaluates it).
//
// A non-nil termination_status is an authoritative incremental verdict and
// is stored as-is. Nil means the append says nothing about how the last turn
// stopped, such as bookkeeping lines only, so the stored status stays, except
// truncated, which an append always outdates.
func updateSessionIncrementalTx(ctx context.Context,
	tx *sql.Tx, id string, update IncrementalSessionUpdate,
) error {
	if err := checkSessionPushReservationTx(ctx, tx, id); err != nil {
		return err
	}
	var lastEntryUUID any
	if update.LastEntryUUID != "" {
		lastEntryUUID = update.LastEntryUUID
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE sessions SET
			ended_at = COALESCE(?, ended_at),
			message_count = ?,
			user_message_count = ?,
			file_size = ?,
			file_mtime = ?,
			file_hash = COALESCE(?, file_hash),
			next_ordinal = ?,
			last_entry_uuid = ?,
			total_output_tokens = ?,
			peak_context_tokens = ?,
			has_total_output_tokens = ?,
			has_peak_context_tokens = ?,
			termination_status = COALESCE(?, NULLIF(termination_status, 'truncated')),
			-- Mark the row as last written by the incremental-append path.
			-- The full-replace writer (upsertSessionArgs) resets this to
			-- false; parse-diff reads it to classify benign
			-- incremental-vs-full skew.
			last_write_incremental = 1
		WHERE id = ?`,
		update.EndedAt, update.MsgCount, update.UserMsgCount,
		update.FileSize, update.FileMtime,
		update.FileHash,
		update.NextOrdinal, lastEntryUUID,
		update.TotalOutputTokens, update.PeakContextTokens,
		update.HasTotalOutputTokens, update.HasPeakContextTokens,
		update.TerminationStatus, id,
	)
	if err != nil {
		return fmt.Errorf(
			"incremental update session %s: %w", id, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(
			"incremental update session %s rows affected: %w", id, err,
		)
	}
	if rows != 1 {
		return fmt.Errorf(
			"incremental update session %s: updated %d rows", id, rows,
		)
	}
	return nil
}

// messageRangeTotals is what the rows at or after one ordinal contribute
// to a session's message-derived aggregates. The plain expressions mirror
// ingest.ApplySessionMessageDerivedFieldsContext and
// ingest.MessageTokenTotalsContext; Claude output is grouped per response
// so a response split across the range still counts once.
type claudeResponseKey struct {
	messageID string
	requestID string
}

type messageRangeTotals struct {
	count             int
	userCount         int
	plainOutputTokens int64
	claudeOutput      map[claudeResponseKey]int64
	hasOutput         bool
	peakContext       int64
	hasContext        bool
}

func messageRangeTotalsTx(ctx context.Context,
	tx *sql.Tx, sessionID string, fromOrdinal int,
) (messageRangeTotals, error) {
	var t messageRangeTotals
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*),
			COALESCE(SUM(role = 'user' AND is_system = 0
				AND source_subtype <> 'tool_result'), 0),
			COALESCE(SUM(CASE WHEN has_output_tokens != 0
				AND claude_message_id = '' THEN output_tokens ELSE 0 END), 0),
			COALESCE(MAX(has_output_tokens != 0), 0),
			COALESCE(MAX(CASE WHEN has_context_tokens != 0
				THEN context_tokens END), 0),
			COALESCE(MAX(has_context_tokens != 0), 0)
		FROM messages
		WHERE session_id = ? AND ordinal >= ?`,
		sessionID, fromOrdinal,
	).Scan(&t.count, &t.userCount, &t.plainOutputTokens,
		&t.hasOutput, &t.peakContext, &t.hasContext)
	if err != nil {
		return messageRangeTotals{}, fmt.Errorf(
			"totaling messages of %s from ordinal %d: %w",
			sessionID, fromOrdinal, err,
		)
	}
	if t.hasOutput {
		t.claudeOutput, err = messageRangeClaudeOutputTx(ctx, tx, sessionID, fromOrdinal)
		if err != nil {
			return messageRangeTotals{}, err
		}
	}
	return t, nil
}

// messageRangeClaudeOutputTx returns the largest output count for each
// Claude response wholly or partly inside the replaced range.
func messageRangeClaudeOutputTx(ctx context.Context,
	tx *sql.Tx, sessionID string, fromOrdinal int,
) (map[claudeResponseKey]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT claude_message_id, claude_request_id, MAX(output_tokens)
		FROM messages
		WHERE session_id = ? AND ordinal >= ? AND has_output_tokens != 0
			AND claude_message_id <> ''
		GROUP BY claude_message_id, claude_request_id`,
		sessionID, fromOrdinal,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"totaling Claude responses of %s from ordinal %d: %w",
			sessionID, fromOrdinal, err,
		)
	}
	defer rows.Close()
	out := make(map[claudeResponseKey]int64)
	for rows.Next() {
		var key claudeResponseKey
		var output int64
		if err := rows.Scan(&key.messageID, &key.requestID, &output); err != nil {
			return nil, fmt.Errorf(
				"scanning Claude response totals of %s: %w", sessionID, err,
			)
		}
		out[key] = output
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating Claude response totals of %s: %w", sessionID, err,
		)
	}
	return out, nil
}

// claudeOutputBeforeOrdinalSelect and claudeOutputBeforeOrdinalGroup frame
// the lookup of stored output counts for the affected Claude responses before
// the replaced range, seeking them through idx_messages_claude_output.
const claudeOutputBeforeOrdinalSelect = `SELECT claude_message_id, claude_request_id, MAX(output_tokens)
			FROM messages
			WHERE session_id = ? AND ordinal < ? AND has_output_tokens != 0
				AND claude_message_id IN `

const claudeOutputBeforeOrdinalGroup = `
			GROUP BY claude_message_id, claude_request_id`

// claudeOutputBeforeOrdinalTx returns the largest output count for the
// affected Claude responses among the rows before the replaced range.
func claudeOutputBeforeOrdinalTx(ctx context.Context,
	tx *sql.Tx, sessionID string, beforeOrdinal int,
	keys map[claudeResponseKey]int64,
) (map[claudeResponseKey]int64, error) {
	out := make(map[claudeResponseKey]int64)
	if len(keys) == 0 {
		return out, nil
	}
	unique := make(map[string]struct{}, len(keys))
	for key := range keys {
		unique[key.messageID] = struct{}{}
	}
	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for start := 0; start < len(ids); start += maxSQLVars / 2 {
		end := min(start+maxSQLVars/2, len(ids))
		err := func() error {
			ph, args := InPlaceholders(ids[start:end])
			query := claudeOutputBeforeOrdinalSelect + ph + claudeOutputBeforeOrdinalGroup
			args = append([]any{sessionID, beforeOrdinal}, args...)
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf(
					"reading Claude response totals before %d of %s: %w",
					beforeOrdinal, sessionID, err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var key claudeResponseKey
				var output int64
				if err := rows.Scan(&key.messageID, &key.requestID, &output); err != nil {
					return fmt.Errorf(
						"scanning Claude response totals before %d of %s: %w",
						beforeOrdinal, sessionID, err,
					)
				}
				if _, ok := keys[key]; ok {
					out[key] = output
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf(
					"iterating Claude response totals before %d of %s: %w",
					beforeOrdinal, sessionID, err,
				)
			}
			return nil
		}()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// messageRangeOutputDelta adjusts a session total by the replaced range,
// counting a Claude response once across the replacement boundary.
func messageRangeOutputDelta(
	removed, added messageRangeTotals, before map[claudeResponseKey]int64,
) int64 {
	delta := added.plainOutputTokens - removed.plainOutputTokens
	keys := make(map[claudeResponseKey]struct{}, len(removed.claudeOutput)+len(added.claudeOutput))
	for key := range removed.claudeOutput {
		keys[key] = struct{}{}
	}
	for key := range added.claudeOutput {
		keys[key] = struct{}{}
	}
	for key := range keys {
		b := before[key]
		delta += max(b, added.claudeOutput[key]) - max(b, removed.claudeOutput[key])
	}
	return delta
}

// replaceSessionIncrementalTx advances the file cursor after a ranged
// replacement and adjusts the session aggregates by the difference
// between the removed and inserted rows, so the write reads only the
// replaced range. Counts adjust as sums. Output tokens count a Claude
// response once across the replacement boundary, so the previous total's
// per-response maximum is compared with the inserted rows' maximum. The
// peak and presence flags are maxima: they adjust exactly unless the
// removed rows held a maximum the inserted rows no longer reach, and only
// then are they recomputed from every stored row.
func replaceSessionIncrementalTx(ctx context.Context,
	tx *sql.Tx, id string, update IncrementalSessionUpdate,
	removed messageRangeTotals,
) error {
	added, err := messageRangeTotalsTx(ctx, tx, id, *update.ReplaceFromOrdinal)
	if err != nil {
		return err
	}
	recomputeOutput := removed.hasOutput && !added.hasOutput
	var before map[claudeResponseKey]int64
	if len(removed.claudeOutput)+len(added.claudeOutput) > 0 {
		affected := make(map[claudeResponseKey]int64, len(removed.claudeOutput)+len(added.claudeOutput))
		for key := range removed.claudeOutput {
			affected[key] = 0
		}
		for key := range added.claudeOutput {
			affected[key] = 0
		}
		before, err = claudeOutputBeforeOrdinalTx(
			ctx, tx, id, *update.ReplaceFromOrdinal, affected)
		if err != nil {
			return err
		}
	}
	outputDelta := messageRangeOutputDelta(removed, added, before)
	recomputePeak := removed.hasContext &&
		(!added.hasContext || added.peakContext < removed.peakContext)
	var lastEntryUUID any
	if update.LastEntryUUID != "" {
		lastEntryUUID = update.LastEntryUUID
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE sessions SET
			ended_at = COALESCE(?, ended_at),
			message_count = message_count - ? + ?,
			user_message_count = user_message_count - ? + ?,
			total_output_tokens = total_output_tokens + ?,
			has_total_output_tokens = CASE WHEN ? THEN (
				SELECT COALESCE(MAX(has_output_tokens != 0), 0)
				FROM messages WHERE session_id = ?
			) ELSE (has_total_output_tokens != 0 OR ?) END,
			peak_context_tokens = CASE WHEN ? THEN (
				SELECT COALESCE(MAX(context_tokens), 0) FROM messages
				WHERE session_id = ? AND has_context_tokens != 0
			) ELSE MAX(peak_context_tokens, ?) END,
			has_peak_context_tokens = CASE WHEN ? THEN (
				SELECT COALESCE(MAX(has_context_tokens != 0), 0)
				FROM messages WHERE session_id = ?
			) ELSE (has_peak_context_tokens != 0 OR ?) END,
			file_size = ?,
			file_mtime = ?,
			file_hash = COALESCE(?, file_hash),
			next_ordinal = ?,
			last_entry_uuid = ?,
			termination_status = ?,
			last_write_incremental = 1
		WHERE id = ?`,
		update.EndedAt,
		removed.count, added.count,
		removed.userCount, added.userCount,
		outputDelta,
		recomputeOutput, id, added.hasOutput,
		recomputePeak, id, added.peakContext,
		recomputePeak, id, added.hasContext,
		update.FileSize, update.FileMtime, update.FileHash,
		update.NextOrdinal, lastEntryUUID, update.TerminationStatus, id,
	)
	if err != nil {
		return fmt.Errorf(
			"ranged replacement update session %s: %w", id, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf(
			"ranged replacement update session %s rows affected: %w", id, err,
		)
	}
	if rows != 1 {
		return fmt.Errorf(
			"ranged replacement update session %s: updated %d rows", id, rows,
		)
	}
	return nil
}

func (db *DB) UpdateSessionIncremental(ctx context.Context,
	id string, update IncrementalSessionUpdate,
) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning incremental update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	err = updateSessionIncrementalTx(ctx, tx, id, update)
	if err != nil {
		return err
	}
	if db.usageOnlyStorage() {
		if err := updateUsageOnlyAutomationTx(tx, id, nil); err != nil {
			return err
		}
		if err := settleUsageOnlySignalsTx(tx, id); err != nil {
			return err
		}
	} else {
		if err := updateSessionAutomationFromMessagesTx(tx, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing incremental update tx: %w", err)
	}
	return nil
}

// resetIncrementalMarkerTx clears last_write_incremental after a full
// message re-normalization. It is the counterpart to the marker set in
// updateSessionIncrementalTx: parse-diff reads the marker to suppress
// benign incremental-append skew, so only a path that actually rewrites
// every message row to the full-parse shape (ReplaceSessionContent,
// ReplaceSessionMessages, the batch ReplaceMessages branch) may clear it.
// A bare UpsertSession or an append-only write must not, or the
// suppression self-heals prematurely and still-present skew reappears as
// spurious drift.
func resetIncrementalMarkerTx(tx transactionQueries, sessionID string) error {
	if _, err := tx.Exec(
		`UPDATE sessions SET last_write_incremental = 0 WHERE id = ?`,
		sessionID,
	); err != nil {
		return fmt.Errorf(
			"resetting incremental marker for %s: %w", sessionID, err,
		)
	}
	return nil
}

// GetFileInfoByPath returns file_size and file_mtime for a session identified
// by file_path. Missing sources are excluded so a source that returns with
// identical metadata cannot be skipped before revival.
func (db *DB) GetFileInfoByPath(ctx context.Context,
	path string,
) (size int64, mtime int64, ok bool) {
	var s, m sql.NullInt64
	err := db.getReader().QueryRow(ctx,
		"SELECT file_size, file_mtime FROM sessions"+
			" WHERE file_path = ?"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path,
	).Scan(&s, &m)
	if err != nil {
		return 0, 0, false
	}
	return s.Int64, m.Int64, true
}

// GetFileInfoByAgentPath is GetFileInfoByPath scoped to the agent that owns
// the source path. Agent-scoped freshness queries force the path index because
// SQLite otherwise prefers idx_sessions_agent and scans every session for the
// agent once per discovered source, making archive reconciliation quadratic.
const getFileInfoByAgentPathQuery = "SELECT file_size, file_mtime FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND source_missing_at IS NULL" +
	" ORDER BY file_mtime DESC LIMIT 1"

func (db *DB) GetFileInfoByAgentPath(ctx context.Context,
	path, agent string,
) (size int64, mtime int64, ok bool) {
	var s, m sql.NullInt64
	err := db.getReader().QueryRow(ctx, getFileInfoByAgentPathQuery, path, agent).
		Scan(&s, &m)
	if err != nil {
		return 0, 0, false
	}
	return s.Int64, m.Int64, true
}

// GetFileIdentityByAgentPath extends GetFileInfoByAgentPath with the stored
// file identity (inode/device), used by the stat-only freshness gate that
// skips a checkpointed Codex source without hashing its transcript.
func (db *DB) GetFileIdentityByAgentPath(ctx context.Context,
	path, agent string,
) (size int64, mtime int64, inode, device uint64, ok bool) {
	var s, m, i, d sql.NullInt64
	err := db.getReader().QueryRow(ctx,
		"SELECT file_size, file_mtime, file_inode, file_device FROM sessions"+
			" WHERE file_path = ? AND agent = ?"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path, agent,
	).Scan(&s, &m, &i, &d)
	if err != nil || !s.Valid || !m.Valid || !i.Valid || !d.Valid {
		return 0, 0, 0, 0, false
	}
	return s.Int64, m.Int64, uint64(i.Int64), uint64(d.Int64), true
}

// GetCwdByAgentPath returns the stored Cwd for the source owned by agent. A
// source-missing row remains eligible because its positive Cwd is the
// preservation authority when the source is parsed again.
func (db *DB) GetCwdByAgentPath(ctx context.Context, path, agent string) (cwd string, ok bool) {
	err := db.getReader().QueryRow(ctx,
		"SELECT cwd FROM sessions"+
			" INDEXED BY idx_sessions_file_path"+
			" WHERE file_path = ? AND agent = ?"+
			" AND deleted_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path, agent,
	).Scan(&cwd)
	if err != nil {
		return "", false
	}
	return cwd, true
}

// UpdateSessionCwd updates only the durable workspace identity for an
// existing session. It is used when a parsed source is excluded by a cwd
// filter but its source-owned identity still has to be reconciled.
func (db *DB) UpdateSessionCwd(ctx context.Context, id, cwd string) error {
	_, err := db.updateSessionCwd(ctx,
		` WHERE id = ?`, []any{id}, cwd,
	)
	return err
}

// UpdateSessionCwdByIdentity updates one session only when its source path and
// agent still match the parsed source that requested the reconciliation.
func (db *DB) UpdateSessionCwdByIdentity(ctx context.Context,
	id, path, agent, cwd string,
) (bool, error) {
	return db.updateSessionCwd(ctx,
		` WHERE id = ? AND file_path = ? AND agent = ?`,
		[]any{id, path, agent}, cwd,
	)
}

func (db *DB) updateSessionCwd(ctx context.Context,
	identityWhere string, identityArgs []any, cwd string,
) (bool, error) {
	if err := db.requireWritable(); err != nil {
		return false, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	staleVersion := max(CurrentDataVersion()-1, 0)
	args := append([]any{cwd, staleVersion}, identityArgs...)
	result, err := db.getWriter().Exec(ctx,
		`UPDATE sessions SET
			cwd = ?,
			data_version = MIN(data_version, ?),
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		`+identityWhere+` AND cwd IS NOT ?
		 AND deleted_at IS NULL`,
		append(args, cwd)...,
	)
	if err != nil {
		return false, fmt.Errorf("updating session cwd: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting session cwd updates: %w", err)
	}
	return rows > 0, nil
}

// UpdateCwdByAgentPath updates the workspace identity for every active or
// source-missing row at one agent/path identity.
func (db *DB) UpdateCwdByAgentPath(ctx context.Context, path, agent, cwd string) error {
	_, err := db.UpdateCwdByAgentPathCount(ctx, path, agent, cwd)
	return err
}

// UpdateCwdByAgentPathCount returns the number of source rows changed and
// marks them stale so a later admitted parse can refresh project identity.
func (db *DB) UpdateCwdByAgentPathCount(ctx context.Context, path, agent, cwd string) (int, error) {
	if err := db.requireWritable(); err != nil {
		return 0, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	staleVersion := max(CurrentDataVersion()-1, 0)
	result, err := db.getWriter().Exec(ctx,
		`UPDATE sessions SET
			cwd = ?,
			data_version = MIN(data_version, ?),
			local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE file_path = ? AND agent = ?
		 AND cwd IS NOT ?
		 AND deleted_at IS NULL`,
		cwd, staleVersion, path, agent, cwd,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"updating cwd for %s/%s: %w", agent, path, err,
		)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(
			"counting cwd updates for %s/%s: %w", agent, path, err,
		)
	}
	return int(rows), nil
}

// StaleDataVersionAgentPaths returns every (agent, file_path) source identity
// holding at least one row below version. Membership matches
// pathNeedsDataVersionReparse's per-path form -- GetFileInfoByAgentPath
// finding a qualifying row and GetDataVersionByAgentPath reporting a minimum
// below version -- because both are equivalent to a qualifying row existing
// with data_version < version. One scan replaces two point queries per
// discovered file on the sync mtime-cutoff path.
func (db *DB) StaleDataVersionAgentPaths(ctx context.Context,
	version int,
) ([]SessionSourcePath, error) {
	rows, err := db.getReader().Query(ctx,
		"SELECT DISTINCT agent, file_path FROM sessions"+
			" WHERE data_version < ?"+
			" AND file_path IS NOT NULL"+
			" AND source_missing_at IS NULL",
		version,
	)
	if err != nil {
		return nil, fmt.Errorf("listing stale data-version sources: %w", err)
	}
	defer rows.Close()
	var identities []SessionSourcePath
	for rows.Next() {
		var identity SessionSourcePath
		if err := rows.Scan(&identity.Agent, &identity.FilePath); err != nil {
			return nil, fmt.Errorf(
				"scanning stale data-version source: %w", err,
			)
		}
		identities = append(identities, identity)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading stale data-version sources: %w", err)
	}
	return identities, nil
}

// RecentSessionSource is the stored source of a session whose last recorded
// activity is recent enough that its file may still be growing.
type RecentSessionSource struct {
	ID         string
	FilePath   string
	FileSize   *int64
	FileMtime  *int64
	FileInode  *int64
	FileDevice *int64
	EndedAt    string
}

// recentSessionSourcesSQL takes the machine IN list as its one verb.
const recentSessionSourcesSQL = `
	SELECT id, file_path, file_size, file_mtime, file_inode, file_device, ended_at
	FROM sessions
	WHERE agent = ? AND machine IN %s AND julianday(ended_at) >= julianday(?)
	  AND file_path IS NOT NULL AND file_path != ''
	  AND file_path NOT LIKE 's3://%%'
	  AND deleted_at IS NULL AND source_missing_at IS NULL
	ORDER BY julianday(ended_at) DESC, id LIMIT ?`

// RecentSessionSources lists the live local sessions of an agent, attributed
// to any of machines, whose ended_at is at or after since, newest first at
// SQLite millisecond precision. Object-storage sources have no local file to
// poll.
func (db *DB) RecentSessionSources(ctx context.Context,
	agent string, machines []string, since time.Time, limit int,
) ([]RecentSessionSource, error) {
	if len(machines) == 0 {
		return nil, nil
	}
	machineList, machineArgs := InPlaceholders(machines)
	args := append([]any{agent}, machineArgs...)
	args = append(args, since.UTC().Format(time.RFC3339Nano), limit)
	rows, err := db.getReader().Query(ctx,
		fmt.Sprintf(recentSessionSourcesSQL, machineList), args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing recent session sources: %w", err)
	}
	defer rows.Close()
	var sources []RecentSessionSource
	for rows.Next() {
		var source RecentSessionSource
		if err := rows.Scan(
			&source.ID, &source.FilePath, &source.FileSize,
			&source.FileMtime, &source.FileInode, &source.FileDevice,
			&source.EndedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning recent session source: %w", err)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading recent session sources: %w", err)
	}
	return sources, nil
}

// VirtualContainerMemberFreshness is one stored virtual member's freshness
// signal: the newest stored file_mtime for its path, the minimum stored
// data version, and the newest row's fingerprint hash, mirroring
// GetFileInfoByPath, GetDataVersionByPath, and GetFileHashByPath.
type VirtualContainerMemberFreshness struct {
	Agent       string
	Project     string
	MTimeNS     int64
	DataVersion int
	Hash        string
	// Trashed reports that the newest-mtime row is in the user trash.
	Trashed bool
	// Excluded reports a permanently deleted member: no sessions row, only an
	// excluded_sessions ID, so the other fields are zero.
	Excluded bool
}

// VirtualContainerMemberFreshnessRow pairs one virtual member path with its
// folded freshness signal.
type VirtualContainerMemberFreshnessRow struct {
	Path string
	VirtualContainerMemberFreshness
}

const virtualContainerMemberFreshnessQuery = `SELECT file_path, file_mtime, data_version, file_hash,
 deleted_at IS NOT NULL, agent, project FROM sessions INDEXED BY idx_sessions_file_path
 WHERE file_path %s ? AND file_path < ? || '$' AND source_missing_at IS NULL
 ORDER BY file_path, rowid`

// VirtualContainerMemberFreshnessPages returns how many stored member
// freshness pages this archive has listed.
func (db *DB) VirtualContainerMemberFreshnessPages() int64 {
	return db.memberFreshnessPages.Load()
}

// ListVirtualContainerMemberFreshnessPage returns the freshness signal for
// stored sessions whose file_path is a virtual member of the shared container
// at containerPath ("<containerPath>#<sessionID>"), excluding source-missing
// tombstones: at most limit member paths strictly after afterPath, in
// ascending path order, and whether the container's stored membership is
// exhausted. Permanently deleted members whose excluded_sessions ID is
// idPrefix plus a raw ID merge into the same order at
// "<containerPath>#<raw ID>", marked Excluded; an empty idPrefix skips them.
// Changed-path classification merges a streamed watermark-only
// listing against these pages, so a one-session write flows one candidate
// into the sync pipeline while peak memory stays one page — never the
// container's full membership.
//
// One ordered scan rides idx_sessions_file_path, read lazily up to limit
// paths. '$' is the ASCII successor of '#', so the half-open range covers
// exactly the "<containerPath>#" prefix. A page ends only when the path
// changes, keeping each path's fold complete. Duplicates fold in rowid order:
// MAX(file_mtime), MIN(data_version), and the hash of the first newest-mtime
// row. SQLite's bare-column-from-the-extreme-row guarantee only holds with
// exactly one min/max aggregate, so the fold stays in Go.
func (db *DB) ListVirtualContainerMemberFreshnessPage(
	ctx context.Context, containerPath, idPrefix, afterPath string, limit int,
) ([]VirtualContainerMemberFreshnessRow, bool, error) {
	if containerPath == "" || limit <= 0 {
		return nil, true, nil
	}
	db.memberFreshnessPages.Add(1)
	lower := containerPath + "#"
	lowerOp := ">="
	if afterPath > lower {
		lower = afterPath
		lowerOp = ">"
	}
	rows, err := db.getReader().QueryContext(ctx,
		fmt.Sprintf(virtualContainerMemberFreshnessQuery, lowerOp),
		lower, containerPath,
	)
	if err != nil {
		return nil, false, fmt.Errorf(
			"listing container member freshness %s: %w", containerPath, err,
		)
	}
	defer rows.Close()
	var paths []string
	members := make(map[string]VirtualContainerMemberFreshness, limit)
	for rows.Next() {
		var path string
		var mtime, version sql.NullInt64
		var hash, agent, project sql.NullString
		var trashed bool
		if err := rows.Scan(&path, &mtime, &version, &hash, &trashed, &agent, &project); err != nil {
			return nil, false, fmt.Errorf(
				"scanning container member freshness %s: %w",
				containerPath, err,
			)
		}
		row := VirtualContainerMemberFreshness{
			Agent: agent.String, Project: project.String,
			MTimeNS:     mtime.Int64,
			DataVersion: int(version.Int64),
			Hash:        hash.String,
			Trashed:     trashed,
		}
		member, seen := members[path]
		if !seen {
			if len(paths) == limit {
				break
			}
			paths = append(paths, path)
			members[path] = row
			continue
		}
		if row.MTimeNS > member.MTimeNS {
			member.MTimeNS = row.MTimeNS
			member.Hash = row.Hash
			member.Agent, member.Project = row.Agent, row.Project
			member.Trashed = row.Trashed
		}
		if row.DataVersion < member.DataVersion {
			member.DataVersion = row.DataVersion
		}
		members[path] = member
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	// An early page boundary leaves rows open. Release this reader before
	// querying exclusions so one page uses only one reader connection.
	if err := rows.Close(); err != nil {
		return nil, false, err
	}
	excluded, err := db.listExcludedContainerMemberPaths(
		ctx, containerPath, idPrefix, afterPath, limit,
	)
	if err != nil {
		return nil, false, err
	}
	done := len(paths) < limit && len(excluded) < limit
	merged, excludedSet := mergeContainerMemberPaths(paths, excluded)
	if len(merged) > limit {
		merged = merged[:limit]
		done = false
	}
	if len(merged) == 0 {
		return nil, true, nil
	}
	page := make([]VirtualContainerMemberFreshnessRow, 0, len(merged))
	for _, path := range merged {
		member, stored := members[path]
		if _, ok := excludedSet[path]; ok && !stored {
			member = VirtualContainerMemberFreshness{Excluded: true}
		}
		page = append(page, VirtualContainerMemberFreshnessRow{
			Path:                            path,
			VirtualContainerMemberFreshness: member,
		})
	}
	return page, done, nil
}

// listExcludedContainerMemberPaths returns at most limit virtual paths
// "<containerPath>#<raw ID>" strictly after afterPath, in ascending order,
// for excluded_sessions IDs spelled idPrefix plus a raw ID. The ID range
// rides the primary key, and raw-ID order equals virtual-path order.
func (db *DB) listExcludedContainerMemberPaths(
	ctx context.Context, containerPath, idPrefix, afterPath string, limit int,
) ([]string, error) {
	if idPrefix == "" {
		return nil, nil
	}
	memberPrefix := containerPath + "#"
	lower, lowerOp := idPrefix, ">="
	if raw, ok := strings.CutPrefix(afterPath, memberPrefix); ok && raw != "" {
		lower, lowerOp = idPrefix+raw, ">"
	} else if afterPath >= containerPath+"$" {
		return nil, nil
	}
	last := idPrefix[len(idPrefix)-1]
	upper := idPrefix[:len(idPrefix)-1] + string(rune(last+1))
	rows, err := db.getReader().QueryContext(ctx,
		"SELECT id FROM excluded_sessions WHERE id "+lowerOp+" ? AND id < ?"+
			" ORDER BY id LIMIT ?",
		lower, upper, limit,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"listing excluded container members %s: %w", containerPath, err,
		)
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning excluded container member %s: %w", containerPath, err,
			)
		}
		if raw := strings.TrimPrefix(id, idPrefix); raw != "" {
			paths = append(paths, memberPrefix+raw)
		}
	}
	return paths, rows.Err()
}

// mergeContainerMemberPaths merges two ascending path lists without
// duplicates and reports which paths came from the excluded list.
func mergeContainerMemberPaths(
	stored, excluded []string,
) ([]string, map[string]struct{}) {
	excludedSet := make(map[string]struct{}, len(excluded))
	for _, path := range excluded {
		excludedSet[path] = struct{}{}
	}
	merged := make([]string, 0, len(stored)+len(excluded))
	i, j := 0, 0
	for i < len(stored) && j < len(excluded) {
		switch {
		case stored[i] < excluded[j]:
			merged = append(merged, stored[i])
			i++
		case excluded[j] < stored[i]:
			merged = append(merged, excluded[j])
			j++
		default:
			merged = append(merged, stored[i])
			i++
			j++
		}
	}
	if i < len(stored) {
		merged = append(merged, stored[i:]...)
	}
	if j < len(excluded) {
		merged = append(merged, excluded[j:]...)
	}
	return merged, excludedSet
}

// GetProjectByPath returns the stored project for the newest
// non-deleted session matching file_path.
func (db *DB) GetProjectByPath(ctx context.Context, path string) (project string, ok bool) {
	err := db.getReader().QueryRow(ctx,
		"SELECT project FROM sessions"+
			" WHERE file_path = ?"+
			" AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path,
	).Scan(&project)
	if err != nil {
		return "", false
	}
	return project, true
}

// GetProjectByAgentPath is GetProjectByPath scoped to the agent that owns the
// source path.
func (db *DB) GetProjectByAgentPath(ctx context.Context,
	path, agent string,
) (project string, ok bool) {
	err := db.getReader().QueryRow(ctx,
		"SELECT project FROM sessions"+
			" WHERE file_path = ? AND agent = ?"+
			" AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path, agent,
	).Scan(&project)
	if err != nil {
		return "", false
	}
	return project, true
}

// GetSourceRepairStateByPath returns the newest active session's project and
// file metadata plus the minimum active parser data version for one source
// path. It combines the lightweight self-healing checks used by hot sync paths
// into one query.
func (db *DB) GetSourceRepairStateByPath(ctx context.Context,
	path string,
) (
	project string,
	dataVersion int,
	fileSize int64,
	fileMtime int64,
	ok bool,
) {
	err := db.getReader().QueryRow(ctx, `
		SELECT project, file_size, file_mtime, (
			SELECT MIN(data_version)
			FROM sessions
			WHERE file_path = ? AND deleted_at IS NULL
			  AND source_missing_at IS NULL
		)
		FROM sessions
		WHERE file_path = ? AND deleted_at IS NULL
		  AND source_missing_at IS NULL
		ORDER BY file_mtime DESC
		LIMIT 1`, path, path,
	).Scan(&project, &fileSize, &fileMtime, &dataVersion)
	if err != nil {
		return "", 0, 0, 0, false
	}
	return project, dataVersion, fileSize, fileMtime, true
}

// GetSourceRepairStateByAgentPath is GetSourceRepairStateByPath scoped to the
// agent that owns the source path.
func (db *DB) GetSourceRepairStateByAgentPath(ctx context.Context,
	path, agent string,
) (
	project string,
	dataVersion int,
	fileSize int64,
	fileMtime int64,
	ok bool,
) {
	err := db.getReader().QueryRow(ctx, `
		SELECT project, file_size, file_mtime, (
			SELECT MIN(data_version)
			FROM sessions
			WHERE file_path = ? AND agent = ? AND deleted_at IS NULL
			  AND source_missing_at IS NULL
		)
		FROM sessions
		WHERE file_path = ? AND agent = ? AND deleted_at IS NULL
		  AND source_missing_at IS NULL
		ORDER BY file_mtime DESC
		LIMIT 1`, path, agent, path, agent,
	).Scan(&project, &fileSize, &fileMtime, &dataVersion)
	if err != nil {
		return "", 0, 0, 0, false
	}
	return project, dataVersion, fileSize, fileMtime, true
}

// GetFileHashByPath returns the stored file_hash for a non-source-missing
// session matching file_path, preferring the most recently modified row.
// The bool is false when no row exists or the column is NULL. Used
// by the Shelley skip to compare a per-conversation content
// fingerprint alongside file_mtime.
func (db *DB) GetFileHashByPath(ctx context.Context, path string) (hash string, ok bool) {
	var h sql.NullString
	err := db.getReader().QueryRow(ctx,
		"SELECT file_hash FROM sessions"+
			" WHERE file_path = ?"+
			" AND source_missing_at IS NULL"+
			" ORDER BY file_mtime DESC LIMIT 1",
		path,
	).Scan(&h)
	if err != nil {
		return "", false
	}
	return h.String, h.Valid
}

// GetFileHashByAgentPath is GetFileHashByPath scoped to the agent that owns
// the source path.
const getFileHashByAgentPathQuery = "SELECT file_hash FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND source_missing_at IS NULL" +
	" ORDER BY file_mtime DESC LIMIT 1"

func (db *DB) GetFileHashByAgentPath(ctx context.Context,
	path, agent string,
) (hash string, ok bool) {
	var h sql.NullString
	err := db.getReader().QueryRow(ctx, getFileHashByAgentPathQuery, path, agent).
		Scan(&h)
	if err != nil {
		return "", false
	}
	return h.String, h.Valid
}

// ListSessionIDsByFilePath returns non-deleted session IDs for a source path
// and agent. Used by parsers whose canonical session ID can change while the
// underlying source file remains the same.
func (db *DB) ListSessionIDsByFilePath(ctx context.Context, path, agent string) ([]string, error) {
	rows, err := db.getReader().Query(ctx,
		"SELECT id FROM sessions"+
			" WHERE file_path = ? AND agent = ? AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" ORDER BY id",
		path, agent,
	)
	if err != nil {
		return nil, fmt.Errorf("listing session IDs by file path: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning session ID by file path: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session IDs by file path: %w", err)
	}
	return ids, nil
}

// SessionPathRecord is a session id with the source file recorded for it,
// from a stored row or from a permanent deletion.
type SessionPathRecord struct {
	ID            string
	FilePath      string
	SourceMissing bool
	Excluded      bool
	MessageCount  int
	Trashed       bool
}

const sessionPathRecordQuery = "SELECT id, COALESCE(file_path, ''), source_missing_at IS NOT NULL, 0, message_count, deleted_at IS NOT NULL FROM sessions WHERE "

// ListSessionPathRecords returns the records for baseID and every id
// parser.AltSessionID derives from it, stored rows first, then deletions.
func (db *DB) ListSessionPathRecords(ctx context.Context, baseID string) ([]SessionPathRecord, error) {
	const match = "(id = ? OR (id >= ? AND id < ?))"
	low, high := baseID+"_alt-", baseID+"_alt."
	return db.querySessionPathRecords(ctx,
		sessionPathRecordQuery+match+
			" UNION ALL SELECT id, COALESCE(file_path, ''), 0, 1, 0, 0 FROM excluded_sessions WHERE "+match,
		baseID, low, high, baseID, low, high,
	)
}

// ListSessionPathRecordsForAgents returns the stored rows of the given agents.
// A rebuild loads it once from the original archive.
func (db *DB) ListSessionPathRecordsForAgents(ctx context.Context, agents []string) ([]SessionPathRecord, error) {
	if len(agents) == 0 {
		return nil, nil
	}
	args := make([]any, len(agents))
	for i, agent := range agents {
		args[i] = agent
	}
	return db.querySessionPathRecords(ctx,
		sessionPathRecordQuery+"agent IN (?"+strings.Repeat(",?", len(agents)-1)+")", args...,
	)
}

func (db *DB) querySessionPathRecords(ctx context.Context, query string, args ...any) ([]SessionPathRecord, error) {
	rows, err := db.getReader().Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing session path records: %w", err)
	}
	defer rows.Close()
	var records []SessionPathRecord
	for rows.Next() {
		var r SessionPathRecord
		if err := rows.Scan(&r.ID, &r.FilePath, &r.SourceMissing, &r.Excluded, &r.MessageCount, &r.Trashed); err != nil {
			return nil, fmt.Errorf("scanning session path record: %w", err)
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// ListStaleForkSessionOwnerships returns every active fork row written by an
// older parser data version for one agent, with its stored machine and source
// path. A rebuild loads this once from the write-barriered original archive so
// per-file legacy fork checks read memory instead of opening archive
// connections while the replacement database is being written.
func (db *DB) ListStaleForkSessionOwnerships(ctx context.Context,
	agent string,
) ([]SessionSourceOwnership, error) {
	rows, err := db.getReader().Query(ctx,
		"SELECT id, machine, file_path FROM sessions"+
			" WHERE agent = ? AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" AND relationship_type = 'fork' AND data_version < ?"+
			" AND file_path IS NOT NULL"+
			" ORDER BY file_path, id",
		agent, dataVersion,
	)
	if err != nil {
		return nil, fmt.Errorf("listing stale fork session ownerships: %w", err)
	}
	defer rows.Close()

	var ownerships []SessionSourceOwnership
	for rows.Next() {
		var ownership SessionSourceOwnership
		if err := rows.Scan(
			&ownership.ID, &ownership.Machine, &ownership.FilePath,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning stale fork session ownership: %w", err,
			)
		}
		ownership.Agent = agent
		ownerships = append(ownerships, ownership)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating stale fork session ownerships: %w", err,
		)
	}
	return ownerships, nil
}

// ListStaleForkSessionIDsByFilePath returns active fork rows written by an
// older parser data version for one provider-owned source path. Both signals
// are required before a caller may treat a row omitted by a current complete
// parse as a legacy fork artifact rather than parser presence drift.
func (db *DB) ListStaleForkSessionIDsByFilePath(ctx context.Context,
	path, agent string,
) ([]string, error) {
	rows, err := db.getReader().Query(ctx,
		"SELECT id FROM sessions"+
			" WHERE file_path = ? AND agent = ? AND deleted_at IS NULL"+
			" AND source_missing_at IS NULL"+
			" AND relationship_type = 'fork' AND data_version < ?"+
			" ORDER BY id",
		path, agent, dataVersion,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"listing stale fork session IDs by file path: %w", err,
		)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning stale fork session ID by file path: %w", err,
			)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating stale fork session IDs by file path: %w", err,
		)
	}
	return ids, nil
}

const sessionMachineBatchSize = 500

// SessionWriteIdentity is the stored state used to preserve immutable source
// attribution and parser-owned Codex titles across session writes and rebuilds.
type SessionWriteIdentity struct {
	Machine     string
	Agent       string
	Cwd         string
	FilePath    string
	FileHash    string
	SessionName *string
}

// ListSessionWriteIdentitiesByID returns stored source attribution and parser
// title state for each requested session, including tombstoned rows that may be
// revived by a later successful parse. Requests are chunked below SQLite's
// bind-variable limit.
func (db *DB) ListSessionWriteIdentitiesByID(
	ctx context.Context,
	ids []string,
) (map[string]SessionWriteIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	identities := make(map[string]SessionWriteIdentity, len(ids))
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	for start := 0; start < len(unique); start += sessionMachineBatchSize {
		if err := func() error {
			end := min(start+sessionMachineBatchSize, len(unique))
			batch := unique[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
			args := make([]any, len(batch))
			for i, id := range batch {
				args[i] = id
			}
			rows, err := db.getReader().QueryContext(ctx, `
			SELECT id, machine, agent, cwd,
			       COALESCE(file_path, ''), COALESCE(file_hash, ''),
			       session_name
			FROM sessions
			WHERE id IN (`+placeholders+`)
			ORDER BY id`, args...)
			if err != nil {
				return fmt.Errorf("listing session write identities by ID: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var identity SessionWriteIdentity
				if err := rows.Scan(
					&id, &identity.Machine, &identity.Agent, &identity.Cwd,
					&identity.FilePath, &identity.FileHash, &identity.SessionName,
				); err != nil {
					_ = rows.Close()
					return fmt.Errorf(
						"scanning session write identity by ID: %w", err,
					)
				}
				identities[id] = identity
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterating session write identities by ID: %w", err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("closing session write identities by ID: %w", err)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return identities, nil
}

// SessionSummaryIdentity is the minimal stored identity needed to compare a
// session's summary fingerprint digest against an external summary store.
type SessionSummaryIdentity struct {
	ID       string
	FilePath string
	FileHash string
}

const listSessionSummaryIdentitiesUnderPathQuery = `
	SELECT id, file_path, COALESCE(file_hash, '')
	FROM sessions INDEXED BY idx_sessions_file_path
	WHERE file_path >= ?
	  AND file_path < ?
	  AND file_path IS NOT NULL
	  AND agent = ?`

// ListSessionSummaryIdentitiesUnderPathContext returns stored sessions for
// agent whose file_path lies beneath root, including trashed and
// source-missing retained sessions. It seeks idx_sessions_file_path over the
// bounded [lower, upper) path range instead of scanning all sessions for agent.
func (db *DB) ListSessionSummaryIdentitiesUnderPathContext(
	ctx context.Context,
	agent, root string,
) ([]SessionSummaryIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if agent == "" || root == "" {
		return nil, nil
	}
	lower, upper := sourcePathPrefixBounds(root)
	rows, err := db.getReader().QueryContext(
		ctx, listSessionSummaryIdentitiesUnderPathQuery, lower, upper, agent,
	)
	if err != nil {
		return nil, fmt.Errorf("listing session summary identities under path: %w", err)
	}
	defer rows.Close()

	var identities []SessionSummaryIdentity
	for rows.Next() {
		var identity SessionSummaryIdentity
		if err := rows.Scan(&identity.ID, &identity.FilePath, &identity.FileHash); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scanning session summary identity: %w", err)
		}
		identities = append(identities, identity)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterating session summary identities: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("closing session summary identities: %w", err)
	}
	sort.Slice(identities, func(i, j int) bool {
		return identities[i].ID < identities[j].ID
	})
	return identities, nil
}

// sourcePathPrefixBounds computes a byte-exact [lower, upper) B-tree seek range
// for descendants of root, preserving remote separator syntax across platforms.
func sourcePathPrefixBounds(root string) (lower, upper string) {
	var sep byte
	switch {
	case strings.Contains(root, `\`) && !strings.Contains(root, "/"):
		sep = '\\'
		lower = strings.TrimRight(root, `\`)
		if lower == "" {
			lower = `\`
		} else {
			lower += `\`
		}
	case strings.Contains(root, "/"):
		sep = '/'
		lower = strings.TrimRight(root, "/")
		if lower == "" {
			lower = "/"
		} else {
			lower += "/"
		}
	default:
		return activeSessionSourceBounds(root)
	}
	upperBytes := []byte(lower)
	upperBytes[len(upperBytes)-1] = sep + 1
	return lower, string(upperBytes)
}

// ListSessionMachinesByID returns the stored machine attribution for each
// requested session, including tombstoned rows that may be revived by a later
// successful parse. Requests are chunked below SQLite's bind-variable limit.
func (db *DB) ListSessionMachinesByID(
	ctx context.Context,
	ids []string,
) (map[string]string, error) {
	identities, err := db.ListSessionWriteIdentitiesByID(ctx, ids)
	if err != nil {
		return nil, err
	}
	machines := make(map[string]string, len(ids))
	for id, identity := range identities {
		machines[id] = identity.Machine
	}
	return machines, nil
}

const descendantSessionRootBatchSize = 100

// ListActiveDescendantSessionSourcePaths returns the source paths of active
// descendants already linked beneath parentIDs. Both the seed and recursive
// steps use idx_sessions_parent, so work scales with the affected subagent
// trees rather than every archived session.
func (db *DB) ListActiveDescendantSessionSourcePaths(
	ctx context.Context,
	machine, agent string,
	parentIDs []string,
) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var paths []string
	for start := 0; start < len(parentIDs); start += descendantSessionRootBatchSize {
		if err := func() error {
			end := min(start+descendantSessionRootBatchSize, len(parentIDs))
			batch := parentIDs[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
			query := `
			WITH RECURSIVE descendants(id, file_path) AS (
				SELECT id, file_path
				  FROM sessions INDEXED BY idx_sessions_parent
				 WHERE parent_session_id IS NOT NULL
				   AND parent_session_id IN (` + placeholders + `)
				   AND machine = ? AND agent = ? AND deleted_at IS NULL
				   AND source_missing_at IS NULL
				UNION
				SELECT s.id, s.file_path
				  FROM sessions AS s INDEXED BY idx_sessions_parent
				  JOIN descendants AS d ON s.parent_session_id = d.id
				 WHERE s.parent_session_id IS NOT NULL
				   AND s.machine = ? AND s.agent = ? AND s.deleted_at IS NULL
				   AND s.source_missing_at IS NULL
			)
			SELECT file_path
			  FROM descendants
			 WHERE file_path IS NOT NULL AND file_path <> ''
			 ORDER BY file_path`
			args := make([]any, 0, len(batch)+4)
			for _, id := range batch {
				args = append(args, id)
			}
			args = append(args, machine, agent, machine, agent)
			rows, err := db.getReader().QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf(
					"listing active descendant session sources: %w", err,
				)
			}
			defer rows.Close()
			for rows.Next() {
				var path string
				if err := rows.Scan(&path); err != nil {
					_ = rows.Close()
					return fmt.Errorf(
						"scanning active descendant session source: %w", err,
					)
				}
				if _, exists := seen[path]; exists {
					continue
				}
				seen[path] = struct{}{}
				paths = append(paths, path)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf(
					"iterating active descendant session sources: %w", err,
				)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf(
					"closing active descendant session sources: %w", err,
				)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sort.Strings(paths)
	return paths, nil
}

const storedSourcePathHintRootBatchSize = 100

// StoredSourcePathHintScope identifies one affected stored-source prefix.
// IncludeVirtualMembers is provider-declared ownership of path#member sources;
// it must not be inferred from filename shape.
type StoredSourcePathHintScope struct {
	Path                  string
	IncludeVirtualMembers bool
}

// WatchReconcileSourcePageSize bounds each watcher reconciliation ownership
// page. The engine releases every page before requesting the next one, so its
// live Go memory does not scale with the number of archived sessions. It is a
// variable so tests can span several pages with a few sessions.
var WatchReconcileSourcePageSize = 128

// watchReconcileOwnershipScopeBatchSize bounds the SQL expression and bind
// parameter count independently of the number of configured provider roots.
const watchReconcileOwnershipScopeBatchSize = 32

// SessionSourceCursor is the complete keyset cursor for source ownership
// pages. Agent is retained to prevent accidentally reusing a cursor across
// independently ordered agent scans.
type SessionSourceCursor struct {
	Agent    string
	FilePath string
	ID       string
}

// SessionSourceOwnership is the exact active row identity used by watcher
// reconciliation. Conditional tombstoning must match every field.
type SessionSourceOwnership struct {
	Machine  string
	Agent    string
	ID       string
	FilePath string
}

// SessionSourcePath identifies an exact source path observed during a
// successful local reconciliation. The baseline is deliberately path-exact:
// callers must pass virtual member paths without splitting their suffixes.
type SessionSourcePath struct {
	Agent    string
	FilePath string
}

// SessionSourceAttribution is one distinct immutable machine label represented
// by active sessions at an exact provider source.
type SessionSourceAttribution struct {
	Machine  string
	Agent    string
	FilePath string
}

func (o SessionSourceOwnership) Cursor() SessionSourceCursor {
	return SessionSourceCursor{Agent: o.Agent, FilePath: o.FilePath, ID: o.ID}
}

// ListActiveSessionSourceOwnershipScopesPage returns one stable keyset page
// across a provider's bounded physical scopes. Machine is an exact stored key,
// including the empty key retained by legacy sessions. Normalization
// deduplicates repeated declarations before building the query.
func (db *DB) ListActiveSessionSourceOwnershipScopesPage(
	ctx context.Context,
	machine string,
	agent string,
	scopes []StoredSourcePathHintScope,
	after SessionSourceCursor,
) ([]SessionSourceOwnership, error) {
	scopes = normalizeStoredSourcePathHintScopes(scopes)
	if agent == "" || len(scopes) == 0 {
		return nil, nil
	}
	if after.Agent != "" && after.Agent != agent {
		return nil, fmt.Errorf(
			"source ownership cursor agent %q does not match %q", after.Agent, agent,
		)
	}
	var ownership []SessionSourceOwnership
	for start := 0; start < len(scopes); start += watchReconcileOwnershipScopeBatchSize {
		end := min(start+watchReconcileOwnershipScopeBatchSize, len(scopes))
		page, err := db.listActiveSessionSourceOwnershipScopeBatch(
			ctx, machine, agent, scopes[start:end], after,
		)
		if err != nil {
			return nil, err
		}
		ownership = mergeSessionSourceOwnershipPages(
			ownership, page, WatchReconcileSourcePageSize,
		)
	}
	return ownership, nil
}

func (db *DB) listActiveSessionSourceOwnershipScopeBatch(
	ctx context.Context,
	machine string,
	agent string,
	scopes []StoredSourcePathHintScope,
	after SessionSourceCursor,
) ([]SessionSourceOwnership, error) {
	rootClauses := make([]string, 0, len(scopes))
	args := []any{machine, agent}
	for _, scope := range scopes {
		root := scope.Path
		likeRoot := sqliteLikeEscape(root)
		// A drive root or share root already ends in a separator, so the
		// child prefix must not add a second one: stored children carry one.
		childPrefix := likeRoot + string(filepath.Separator) + "%"
		if strings.HasSuffix(root, string(filepath.Separator)) {
			childPrefix = likeRoot + "%"
		}
		rootClause := `(b.file_path = ? OR b.file_path LIKE ? ESCAPE '!')`
		args = append(args, root, childPrefix)
		if scope.IncludeVirtualMembers {
			// Mirror storedSourcePathHintInRoot: a virtual member is the
			// container plus '#' and a nonempty single segment. Nested stored
			// paths such as root+"#backup/session.json" belong to other
			// sources and must not be claimed (and later tombstoned) here.
			rootClause = `(` + rootClause + ` OR (b.file_path > ? AND b.file_path < ?
				AND b.file_path NOT LIKE ? ESCAPE '!'
				AND b.file_path NOT LIKE ? ESCAPE '!'))`
			args = append(args, root+"#", root+"$",
				likeRoot+`#%/%`, likeRoot+`#%\%`)
		}
		rootClauses = append(rootClauses, rootClause)
	}
	rootClause := `(` + strings.Join(rootClauses, ` OR `) + `)`
	args = append(args,
		after.FilePath, after.FilePath, after.ID,
		WatchReconcileSourcePageSize,
	)
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT s.machine, s.agent, s.id, s.file_path
		FROM local_session_source_baselines AS b
		JOIN sessions AS s
		  ON s.id = b.session_id
		 AND s.machine = b.machine
		 AND s.agent = b.agent
		 AND s.file_path = b.file_path
		WHERE b.machine = ?
		  AND b.agent = ?
		  AND s.deleted_at IS NULL
		  AND s.source_missing_at IS NULL
		  AND `+rootClause+`
		  AND (b.file_path > ? OR (b.file_path = ? AND b.session_id > ?))
		ORDER BY b.file_path, b.session_id
		LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing active session source ownership: %w", err)
	}
	defer rows.Close()

	ownership := make([]SessionSourceOwnership, 0, WatchReconcileSourcePageSize)
	for rows.Next() {
		var item SessionSourceOwnership
		if err := rows.Scan(
			&item.Machine, &item.Agent, &item.ID, &item.FilePath,
		); err != nil {
			return nil, fmt.Errorf("scanning active session source ownership: %w", err)
		}
		ownership = append(ownership, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating active session source ownership: %w", err)
	}
	return ownership, nil
}

func mergeSessionSourceOwnershipPages(
	left, right []SessionSourceOwnership,
	limit int,
) []SessionSourceOwnership {
	// Every batch returns its first page after the same cursor. Keeping the
	// smallest unique limit across those prefixes therefore produces the first
	// global page without retaining work proportional to the number of scopes.
	combined := make([]SessionSourceOwnership, 0, min(len(left)+len(right), limit*2))
	combined = append(combined, left...)
	combined = append(combined, right...)
	sort.Slice(combined, func(i, j int) bool {
		if combined[i].FilePath != combined[j].FilePath {
			return combined[i].FilePath < combined[j].FilePath
		}
		return combined[i].ID < combined[j].ID
	})
	merged := combined[:0]
	for _, item := range combined {
		if len(merged) > 0 {
			previous := merged[len(merged)-1]
			if item.FilePath == previous.FilePath && item.ID == previous.ID {
				continue
			}
		}
		merged = append(merged, item)
		if len(merged) == limit {
			break
		}
	}
	return merged
}

// BaselineActiveSessionSourcePaths marks exact active local ownerships as
// observed. Machine is an exact stored key, including the empty key retained by
// legacy sessions. Callers pass one bounded discovery page or changed-path
// batch at a time so this update never scales its live memory with the archive.
func (db *DB) BaselineActiveSessionSourcePaths(
	ctx context.Context,
	machine string,
	sources []SessionSourcePath,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(sources) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := baselineActiveSessionSourcePathsTx(
		ctx, tx, machine, sources,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline transaction: %w", err)
	}
	return nil
}

// BaselineActiveSessionSourceOwnerships marks only the supplied exact active
// ownerships as observed. It is used when source-wide admission would include
// archived members that a per-session policy deliberately rejects.
func (db *DB) BaselineActiveSessionSourceOwnerships(
	ctx context.Context,
	ownerships []SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ownerships) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting exact source baseline transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := baselineActiveSessionSourceOwnershipsTx(
		ctx, tx, ownerships,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing exact source baselines: %w", err)
	}
	return nil
}

// CopySessionSourceOwnershipBaselinesFrom copies deletion proof from another
// archive only for the supplied exact active ownerships. Rebuilds use this for
// admitted archive-only members without granting proof to unrelated or
// policy-rejected orphaned sessions.
func (db *DB) CopySessionSourceOwnershipBaselinesFrom(
	ctx context.Context,
	sourcePath string,
	ownerships []SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ownerships) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	conn, err := db.getWriter().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring source baseline copy connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(
		ctx, "ATTACH DATABASE ? AS old_db", sourcePath,
	); err != nil {
		return fmt.Errorf("attaching source baseline archive: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(ctx, "DETACH DATABASE old_db")
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline copy transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if oldDBHasTable(ctx, tx, "local_session_source_baselines") {
		for _, ownership := range ownerships {
			if ownership.ID == "" || ownership.Agent == "" || ownership.FilePath == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO main.local_session_source_baselines
					(session_id, machine, agent, file_path)
				SELECT b.session_id, b.machine, b.agent, b.file_path
				FROM old_db.local_session_source_baselines AS b
				JOIN main.sessions AS s
				  ON s.id = b.session_id
				 AND s.machine = b.machine
				 AND s.agent = b.agent
				 AND s.file_path = b.file_path
				WHERE b.session_id = ? AND b.machine = ?
				  AND b.agent = ? AND b.file_path = ?
				  AND s.deleted_at IS NULL
				  AND s.source_missing_at IS NULL
				ON CONFLICT(session_id) DO UPDATE SET
					machine = excluded.machine,
					agent = excluded.agent,
					file_path = excluded.file_path`,
				ownership.ID, ownership.Machine,
				ownership.Agent, ownership.FilePath,
			); err != nil {
				return fmt.Errorf(
					"copying exact session source baseline: %w", err,
				)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline copy: %w", err)
	}
	return nil
}

// RemoveSessionSourceOwnershipBaselines revokes deletion proof only for the
// supplied exact ownerships. It preserves other active rows sharing the same
// source path.
func (db *DB) RemoveSessionSourceOwnershipBaselines(
	ctx context.Context,
	ownerships []SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ownerships) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting exact source baseline removal: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := removeSessionSourceOwnershipBaselinesTx(
		ctx, tx, ownerships,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing exact source baseline removal: %w", err)
	}
	return nil
}

// RemoveSessionSourceBaselines revokes deletion proof for the supplied source
// paths across every stored machine attribution.
func (db *DB) RemoveSessionSourceBaselines(
	ctx context.Context,
	sources []SessionSourcePath,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(sources) == 0 {
		return nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline removal: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteSessionSourceBaselinesAcrossMachinesTx(
		ctx, tx, sources, "rejected",
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline removal: %w", err)
	}
	return nil
}

// ReplaceActiveSessionSourceBaselines makes admitted the exact subset of a
// bounded candidate page that carries deletion proof. Machine is an exact
// stored key, including the empty key retained by legacy sessions. Existing
// proof for rejected candidates is removed in the same transaction that admits
// the successful candidates.
//
// The replacement is a diff, not a rewrite: warm no-op syncs replay every
// unchanged archived source as an admitted candidate each pass, so unchanged
// admitted rows must not be touched. Only rejected pairs, missing or changed
// admitted rows, and admitted-pair rows no longer backed by an active session
// with the same ownership (moved or tombstoned sessions) produce writes.
func (db *DB) ReplaceActiveSessionSourceBaselines(
	ctx context.Context,
	machine string,
	candidates []SessionSourcePath,
	admitted []SessionSourcePath,
) error {
	return db.ReplaceActiveSessionSourceBaselinesWithExceptions(
		ctx, machine, candidates, admitted, nil, nil,
	)
}

// ReplaceActiveSessionSourceBaselinesWithExceptions replaces source-wide
// deletion proof and applies per-session CWD exceptions in one transaction.
// This prevents a canceled or failed pass from committing broad proof before
// it revokes proof from rejected members of the same source.
func (db *DB) ReplaceActiveSessionSourceBaselinesWithExceptions(
	ctx context.Context,
	machine string,
	candidates []SessionSourcePath,
	admitted []SessionSourcePath,
	exactAdmitted []SessionSourceOwnership,
	exactRejected []SessionSourceOwnership,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(candidates) == 0 && len(exactAdmitted) == 0 &&
		len(exactRejected) == 0 {
		return nil
	}
	rejected := rejectedSourceCandidates(candidates, admitted)
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting source baseline replacement transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteSessionSourceBaselinesTx(
		ctx, tx, machine, rejected, "", "rejected",
	); err != nil {
		return err
	}
	if err := baselineActiveSessionSourcePathsTx(
		ctx, tx, machine, admitted,
	); err != nil {
		return err
	}
	if err := deleteSessionSourceBaselinesTx(
		ctx, tx, machine, admitted, `
			  AND NOT EXISTS (
				SELECT 1 FROM sessions AS s
				WHERE s.id = local_session_source_baselines.session_id
				  AND s.machine = local_session_source_baselines.machine
				  AND s.agent = local_session_source_baselines.agent
				  AND s.file_path = local_session_source_baselines.file_path
				  AND s.deleted_at IS NULL
				  AND s.source_missing_at IS NULL
			  )`, "stale admitted",
	); err != nil {
		return err
	}
	if err := removeSessionSourceOwnershipBaselinesTx(
		ctx, tx, exactRejected,
	); err != nil {
		return err
	}
	if err := baselineActiveSessionSourceOwnershipsTx(
		ctx, tx, exactAdmitted,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing source baseline replacement: %w", err)
	}
	return nil
}

func baselineActiveSessionSourceOwnershipsTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerships []SessionSourceOwnership,
) error {
	for _, ownership := range ownerships {
		if ownership.ID == "" || ownership.Agent == "" || ownership.FilePath == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO local_session_source_baselines
				(session_id, machine, agent, file_path)
			SELECT id, machine, agent, file_path
			FROM sessions
			WHERE id = ? AND machine = ? AND agent = ? AND file_path = ?
			  AND deleted_at IS NULL
			  AND source_missing_at IS NULL
			ON CONFLICT(session_id) DO UPDATE SET
				machine = excluded.machine,
				agent = excluded.agent,
				file_path = excluded.file_path
			WHERE local_session_source_baselines.machine IS NOT excluded.machine
			   OR local_session_source_baselines.agent IS NOT excluded.agent
			   OR local_session_source_baselines.file_path IS NOT excluded.file_path`,
			ownership.ID, ownership.Machine,
			ownership.Agent, ownership.FilePath,
		); err != nil {
			return fmt.Errorf("baselining exact active session ownership: %w", err)
		}
	}
	return nil
}

func removeSessionSourceOwnershipBaselinesTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerships []SessionSourceOwnership,
) error {
	for _, ownership := range ownerships {
		if ownership.ID == "" || ownership.Agent == "" || ownership.FilePath == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_session_source_baselines
			WHERE session_id = ? AND machine = ? AND agent = ? AND file_path = ?`,
			ownership.ID, ownership.Machine,
			ownership.Agent, ownership.FilePath,
		); err != nil {
			return fmt.Errorf("removing exact session source baseline: %w", err)
		}
	}
	return nil
}

// rejectedSourceCandidates returns the candidates not admitted, preserving
// candidate order. Admission is exact (agent, file_path) pair equality.
func rejectedSourceCandidates(
	candidates []SessionSourcePath, admitted []SessionSourcePath,
) []SessionSourcePath {
	admittedSet := make(map[SessionSourcePath]struct{}, len(admitted))
	for _, source := range admitted {
		admittedSet[source] = struct{}{}
	}
	rejected := make([]SessionSourcePath, 0, max(0, len(candidates)-len(admitted)))
	for _, source := range candidates {
		if _, ok := admittedSet[source]; ok {
			continue
		}
		rejected = append(rejected, source)
	}
	return rejected
}

// deleteSessionSourceBaselinesTx removes baseline rows matching the sources'
// (agent, file_path) pairs under machine, restricted by an optional extra
// condition, chunked to stay under SQLite's bind-variable limit.
func deleteSessionSourceBaselinesTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	sources []SessionSourcePath,
	condition string,
	what string,
) error {
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		execArgs := append([]any{machine}, args...)
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_session_source_baselines
			WHERE machine = ? AND `+filter+condition, execArgs...,
		); err != nil {
			return fmt.Errorf(
				"removing %s session source baselines: %w", what, err,
			)
		}
	}
	return nil
}

func deleteSessionSourceBaselinesAcrossMachinesTx(
	ctx context.Context,
	tx *sql.Tx,
	sources []SessionSourcePath,
	what string,
) error {
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM local_session_source_baselines
			WHERE `+filter, args...,
		); err != nil {
			return fmt.Errorf(
				"removing %s session source baselines across machines: %w",
				what, err,
			)
		}
	}
	return nil
}

// baselinePairChunk bounds how many (agent, file_path) pairs bind into one
// set-based baseline statement. Warm no-op reconciliation replays a full
// discovery page (up to reconciliationPageSize) of unchanged sources every
// pass, so folding those per-source round trips into a handful of set-based
// statements keeps the unchanged path from allocating one prepared-statement
// exec per archived source. The chunk keeps the bind-variable count well under
// SQLite's default limit regardless of the caller's page size.
const baselinePairChunk = 200

// buildSourcePairFilter renders a row-value IN clause matching each non-empty
// (agent, file_path) pair and returns the SQL fragment plus its bind arguments
// in pair order. It returns ok=false when the batch holds no usable pair.
func buildSourcePairFilter(sources []SessionSourcePath) (string, []any, bool) {
	args := make([]any, 0, len(sources)*2)
	var sb strings.Builder
	sb.Grow(len("(agent, file_path) IN (VALUES )") + len(sources)*len("(?,?),"))
	sb.WriteString("(agent, file_path) IN (VALUES ")
	for _, source := range sources {
		if source.Agent == "" || source.FilePath == "" {
			continue
		}
		if len(args) > 0 {
			sb.WriteString(",")
		}
		sb.WriteString("(?,?)")
		args = append(args, source.Agent, source.FilePath)
	}
	if len(args) == 0 {
		return "", nil, false
	}
	sb.WriteString(")")
	return sb.String(), args, true
}

// ListActiveSessionSourceAttributions returns every distinct machine label
// represented by active rows at the requested exact sources. A shared provider
// database may contain sessions admitted under multiple immutable labels, so
// the result is intentionally not collapsed to one machine per path.
func (db *DB) ListActiveSessionSourceAttributions(
	ctx context.Context,
	sources []SessionSourcePath,
) ([]SessionSourceAttribution, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[SessionSourceAttribution]struct{})
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		if err := func() error {
			rows, err := db.getReader().QueryContext(ctx, `
			SELECT DISTINCT machine, agent, file_path
			FROM sessions
			WHERE `+filter+`
			  AND file_path IS NOT NULL
			  AND deleted_at IS NULL
			  AND source_missing_at IS NULL`, args...)
			if err != nil {
				return fmt.Errorf("listing active session source attributions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var attribution SessionSourceAttribution
				if err := rows.Scan(
					&attribution.Machine,
					&attribution.Agent,
					&attribution.FilePath,
				); err != nil {
					_ = rows.Close()
					return fmt.Errorf(
						"scanning active session source attribution: %w", err,
					)
				}
				seen[attribution] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf(
					"iterating active session source attributions: %w", err,
				)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf(
					"closing active session source attributions: %w", err,
				)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	attributions := make([]SessionSourceAttribution, 0, len(seen))
	for attribution := range seen {
		attributions = append(attributions, attribution)
	}
	sort.Slice(attributions, func(i, j int) bool {
		if attributions[i].Machine != attributions[j].Machine {
			return attributions[i].Machine < attributions[j].Machine
		}
		if attributions[i].Agent != attributions[j].Agent {
			return attributions[i].Agent < attributions[j].Agent
		}
		return attributions[i].FilePath < attributions[j].FilePath
	})
	return attributions, nil
}

func baselineActiveSessionSourcePathsTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
	sources []SessionSourcePath,
) error {
	for start := 0; start < len(sources); start += baselinePairChunk {
		end := min(start+baselinePairChunk, len(sources))
		filter, args, ok := buildSourcePairFilter(sources[start:end])
		if !ok {
			continue
		}
		execArgs := append([]any{machine}, args...)
		if _, err := tx.ExecContext(ctx, baselineActiveSessionSourcePathsQuery(filter), execArgs...); err != nil {
			return fmt.Errorf("baselining active session source paths: %w", err)
		}
	}
	return nil
}

func baselineActiveSessionSourcePathsQuery(filter string) string {
	// Seek the admitted paths instead of scanning every session on the machine.
	return `
			INSERT INTO local_session_source_baselines
				(session_id, machine, agent, file_path)
			SELECT id, machine, agent, file_path
			FROM sessions INDEXED BY idx_sessions_file_path
			WHERE machine = ? AND ` + filter + `
			  AND file_path IS NOT NULL AND deleted_at IS NULL
			  AND source_missing_at IS NULL
			ON CONFLICT(session_id) DO UPDATE SET
				machine = excluded.machine,
				agent = excluded.agent,
				file_path = excluded.file_path
			WHERE local_session_source_baselines.machine IS NOT excluded.machine
			   OR local_session_source_baselines.agent IS NOT excluded.agent
			   OR local_session_source_baselines.file_path IS NOT excluded.file_path`
}

// MarkSessionSourceMissing records unavailable source material only while the
// row is still owned by the exact agent and source observed by reconciliation.
// It deliberately does not change user-owned deletion state.
func (db *DB) MarkSessionSourceMissing(
	ctx context.Context,
	machine string,
	agent string,
	id string,
	filePath string,
) (bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	result, err := db.getWriter().ExecContext(ctx, `
		UPDATE sessions
		SET source_missing_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE machine = ? AND agent = ? AND id = ? AND file_path = ?
		  AND source_missing_at IS NULL
		  AND EXISTS (
			SELECT 1 FROM local_session_source_baselines AS b
			WHERE b.session_id = sessions.id
			  AND b.machine = sessions.machine
			  AND b.agent = sessions.agent
			  AND b.file_path = sessions.file_path
		  )`,
		machine, agent, id, filePath,
	)
	if err != nil {
		return false, fmt.Errorf("marking exact session source missing: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("counting exact missing session source: %w", err)
	}
	return count > 0, nil
}

// ListStoredSourcePathHints returns active source paths for agent whose stored
// file_path falls under any affected source prefix. It is used by provider
// changed-path comparison to avoid losing sessions when the changed path is a
// sidecar or database event rather than the exact persisted source path.
func (db *DB) ListStoredSourcePathHints(
	agent string,
	scopes []StoredSourcePathHintScope,
) ([]string, error) {
	return db.ListStoredSourcePathHintsContext(
		context.Background(), agent, scopes,
	)
}

// ListStoredSourcePathHintsContext is ListStoredSourcePathHints with
// caller-controlled cancellation for watcher classification.
func (db *DB) ListStoredSourcePathHintsContext(
	ctx context.Context,
	agent string,
	scopes []StoredSourcePathHintScope,
) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if agent == "" {
		return nil, nil
	}
	scopes = normalizeStoredSourcePathHintScopes(scopes)
	if len(scopes) == 0 {
		return nil, nil
	}

	seen := make(map[string]struct{})
	var hints []string
	for start := 0; start < len(scopes); start += storedSourcePathHintRootBatchSize {
		if err := func() error {
			end := min(start+storedSourcePathHintRootBatchSize, len(scopes))
			batch := scopes[start:end]
			query, args := storedSourcePathHintQuery(agent, batch)
			rows, err := db.getReader().QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("listing stored source path hints: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var path string
				if err := rows.Scan(&path); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scanning stored source path hint: %w", err)
				}
				path = cleanStoredSourcePathHint(path)
				if !storedSourcePathHintInAnyRoot(path, batch) {
					continue
				}
				if _, ok := seen[path]; ok {
					continue
				}
				seen[path] = struct{}{}
				hints = append(hints, path)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("closing stored source path hint rows: %w", err)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterating stored source path hints: %w", err)
			}

			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sort.Strings(hints)
	return hints, nil
}

func normalizeStoredSourcePathHintScopes(
	scopes []StoredSourcePathHintScope,
) []StoredSourcePathHintScope {
	byPath := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		path := cleanStoredSourcePathHint(scope.Path)
		if path == "" || path == "." {
			continue
		}
		byPath[path] = byPath[path] || scope.IncludeVirtualMembers
	}
	out := make([]StoredSourcePathHintScope, 0, len(byPath))
	for path, includeVirtualMembers := range byPath {
		out = append(out, StoredSourcePathHintScope{
			Path: path, IncludeVirtualMembers: includeVirtualMembers,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out
}

func storedSourcePathHintQuery(
	agent string,
	scopes []StoredSourcePathHintScope,
) (string, []any) {
	selects := make([]string, 0, len(scopes)*3)
	var args []any
	appendSelect := func(predicate string, values ...any) {
		selects = append(selects, `SELECT file_path
			FROM sessions
			WHERE agent = ?
			  AND file_path IS NOT NULL
			  AND deleted_at IS NULL
			  AND source_missing_at IS NULL
			  AND `+predicate)
		args = append(args, agent)
		args = append(args, values...)
	}
	for _, scope := range scopes {
		root := cleanStoredSourcePathHint(scope.Path)
		if root == "" || root == "." {
			continue
		}
		descendantPrefix, descendantEnd := activeSessionSourceBounds(root)
		appendSelect(`file_path = ?`, root)
		appendSelect(`file_path >= ? AND file_path < ?`, descendantPrefix, descendantEnd)
		if scope.IncludeVirtualMembers {
			appendSelect(`file_path >= ? AND file_path < ?`, root+"#", root+"$")
		}
	}
	if len(selects) == 0 {
		return `SELECT file_path FROM sessions WHERE 0`, nil
	}
	query := `SELECT file_path FROM (` + strings.Join(selects, " UNION ALL ") + `)
		ORDER BY file_path`
	return query, args
}

func cleanStoredSourcePathHint(path string) string {
	// Remote source paths are stored with forward slashes even when the
	// collector runs on Windows. Keep those paths in their stored syntax so a
	// collector never rewrites a remote host's separators before the indexed
	// lookup. Native Windows paths contain backslashes and still use filepath.
	if strings.Contains(path, "/") {
		return pathpkg.Clean(path)
	}
	return filepath.Clean(path)
}

func storedSourcePathHintInAnyRoot(
	path string,
	scopes []StoredSourcePathHintScope,
) bool {
	for _, scope := range scopes {
		if storedSourcePathHintInRoot(path, scope) {
			return true
		}
	}
	return false
}

// StoredSourcePathHintScopesContain reports whether one stored or discovered
// source path lies inside any of the bounded scopes, using the same
// platform-aware containment the SQLite queries in this file re-check. It is
// the single Go-side authority for path-to-scope membership: the SQL LIKE
// prefilters stay a superset of this predicate for ASCII paths, and every
// caller that pages or admits by scope must apply it rather than comparing
// prefixes itself.
func StoredSourcePathHintScopesContain(
	path string, scopes []StoredSourcePathHintScope,
) bool {
	return storedSourcePathHintInAnyRoot(path, scopes)
}

func storedSourcePathHintInRoot(path string, scope StoredSourcePathHintScope) bool {
	path = cleanStoredSourcePathHint(path)
	root := cleanStoredSourcePathHint(scope.Path)
	if storedSourcePathSameOrDescendant(path, root) {
		return true
	}
	if !scope.IncludeVirtualMembers || len(path) < len(root)+2 ||
		path[len(root)] != '#' {
		return false
	}
	// A virtual member is the container plus '#' and a nonempty single
	// segment. The container prefix folds with the same platform semantics as
	// the directory branch; the member segment rule stays byte-exact.
	if rel, err := filepath.Rel(root, path[:len(root)]); err != nil || rel != "." {
		return false
	}
	member := path[len(root)+1:]
	return !strings.ContainsAny(member, `/\`)
}

// storedSourcePathSameOrDescendant compares with filepath.Rel semantics so
// containment matches platform path equality: case-folded per element on
// Windows, byte-exact on Unix. This keeps the Go predicate aligned with the
// ASCII-case-insensitive SQL LIKE prefilter on Windows while staying exact on
// case-sensitive filesystems.
func storedSourcePathSameOrDescendant(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sqliteLikeEscape(value string) string {
	value = strings.ReplaceAll(value, `!`, `!!`)
	value = strings.ReplaceAll(value, `%`, `!%`)
	value = strings.ReplaceAll(value, `_`, `!_`)
	return value
}

// ListOwnedSessionIDsForExport returns the IDs of locally-owned, non-deleted
// sessions for artifact export, ordered by id. Unlike ListSessions it does not
// apply the sidebar visibility filter (message_count > 0), so zero-message
// usage-only sessions are still published.
func (db *DB) ListOwnedSessionIDsForExport(ctx context.Context) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE (
			machine = 'local' OR machine IN (
				SELECT value FROM pg_sync_state
				WHERE key IN ('artifact_local_machine_name', 'artifact_local_installation_id')
			)
		 ) AND deleted_at IS NULL
		 AND NOT EXISTS (SELECT 1 FROM session_push_receipts r WHERE r.session_id = sessions.id)
		 ORDER BY id`,
	)
	if err != nil {
		return nil, fmt.Errorf("listing sessions for artifact export: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning export session ID: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating export session IDs: %w", err)
	}
	return ids, nil
}

// GetDataVersionByPath returns the minimum data_version for non-source-missing
// sessions matching a file_path. Returns 0 when no eligible session exists.
func (db *DB) GetDataVersionByPath(ctx context.Context, path string) int {
	var v int
	err := db.getReader().QueryRow(ctx,
		"SELECT MIN(data_version) FROM sessions"+
			" WHERE file_path = ?"+
			" AND source_missing_at IS NULL", path,
	).Scan(&v)
	if err != nil {
		return 0
	}
	return v
}

// GetDataVersionByAgentPath is GetDataVersionByPath scoped to the agent that
// owns the source path.
const getDataVersionByAgentPathQuery = "SELECT MIN(data_version) FROM sessions" +
	" INDEXED BY idx_sessions_file_path" +
	" WHERE file_path = ? AND agent = ?" +
	" AND source_missing_at IS NULL"

func (db *DB) GetDataVersionByAgentPath(ctx context.Context, path, agent string) int {
	var v int
	err := db.getReader().QueryRow(ctx, getDataVersionByAgentPathQuery, path, agent).
		Scan(&v)
	if err != nil {
		return 0
	}
	return v
}

// ResetAllMtimes zeroes file_mtime for every session, forcing
// the next sync to re-process all files regardless of whether
// their size+mtime matches what was previously stored. It also
// clears the provider_freshness side-table so the per-component
// stat digest cannot defeat the forced re-sync: without this, a
// Codebuff/Freebuff session whose mtime was zeroed would still
// skip re-processing via the digest shortcut, preserving stale
// parsed data indefinitely.
func (db *DB) ResetAllMtimes(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	// Both statements run in one transaction: a failure between them
	// would otherwise leave mtimes zeroed with digests intact,
	// letting the stat-digest shortcut defeat the forced re-sync.
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning mtime reset tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		"UPDATE sessions SET file_mtime = 0",
	); err != nil {
		return fmt.Errorf("resetting mtimes: %w", err)
	}
	// Clear provider_freshness so the stat-digest shortcut cannot
	// defeat the forced re-sync. A DELETE (not a walk) is safe
	// because the side-table is rebuilt on the next sync pass.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM provider_freshness",
	); err != nil {
		return fmt.Errorf("clearing provider_freshness: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing mtime reset: %w", err)
	}
	return nil
}

// DeleteSession removes a session and its messages (cascading).
// The session ID is recorded in excluded_sessions so the sync
// engine does not re-import it from disk. Both operations run
// in a single transaction. The exclusion is only written when
// a session row was actually deleted, preventing ghost entries
// for non-existent IDs.
func (db *DB) DeleteSession(ctx context.Context, id string) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()

	tx, err := w.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := deleteSessionsTx(ctx, tx, "id = ?", id); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteSessionsTx preserves the scope of legacy trash before removing its
// anchor. Its pages are deleted in this transaction, so none remain restorable
// under a permanent thread exclusion.
func deleteSessionsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) (int64, error) {
	aliasIDs, err := sessionAliasIDsTx(ctx, tx, where, args...)
	if err != nil {
		return 0, err
	}
	ids, err := sessionIDsTx(ctx, tx, where, args...)
	if err != nil {
		return 0, err
	}
	if err := retainTrailerProjectsTx(ctx, tx, ids); err != nil {
		return 0, fmt.Errorf("retaining deleted trailer projects: %w", err)
	}
	children, err := sessionIDsTx(ctx, tx, `id IN (
		SELECT tc.subagent_session_id FROM tool_calls tc
		WHERE tc.session_id IN (SELECT id FROM sessions WHERE `+where+`)
		AND tc.session_id IS NOT tc.subagent_session_id)`, args...)
	if err != nil {
		return 0, err
	}
	var threadScope bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM sessions WHERE ("+where+")"+
			" AND deleted_at IS NOT NULL AND trash_includes_codex_pages = 1)", args...,
	).Scan(&threadScope); err != nil {
		return 0, fmt.Errorf("reading deleted session scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO excluded_sessions (id, file_path, include_codex_pages)
		 SELECT id, file_path, CASE WHEN deleted_at IS NOT NULL THEN trash_includes_codex_pages ELSE 0 END
		 FROM sessions WHERE `+where+`
		 ON CONFLICT(id) DO UPDATE SET include_codex_pages =
		 MAX(excluded_sessions.include_codex_pages, excluded.include_codex_pages)`, args...,
	); err != nil {
		return 0, fmt.Errorf("excluding sessions: %w", err)
	}
	for _, aliasID := range aliasIDs {
		if err := excludeSessionIDTx(ctx, tx, aliasID, sql.NullString{}); err != nil {
			return 0, fmt.Errorf("excluding session alias %s: %w", aliasID, err)
		}
	}
	for _, id := range ids {
		if err := deleteSessionMessagesTx(tx, id); err != nil {
			return 0, fmt.Errorf("pre-deleting session %s messages: %w", id, err)
		}
	}
	if err := deleteSessionAnnotationsTx(ctx, tx, where, args...); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE "+where, args...)
	if err != nil {
		return 0, fmt.Errorf("deleting sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if threadScope {
		pages, err := purgeExcludedSessionsTx(ctx, tx, true)
		if err != nil {
			return 0, err
		}
		n += pages
	}
	if _, err := applySessionExternalParentsFor(ctx, tx, append(ids, children...)); err != nil {
		return 0, err
	}
	return n, nil
}

func deleteSessionAnnotationsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	for _, table := range []string{"session_labels", "session_external_parents"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE session_id IN (SELECT id FROM sessions WHERE "+where+")", args...); err != nil {
			return fmt.Errorf("deleting %s: %w", table, err)
		}
	}
	return nil
}

func excludeSessionIDTx(ctx context.Context, tx *sql.Tx, id string, filePath sql.NullString) error {
	_, err := tx.ExecContext(ctx,
		"INSERT OR IGNORE INTO excluded_sessions (id, file_path) VALUES (?, ?)",
		id, filePath,
	)
	return err
}

func sessionAliasIDsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT id, agent, file_path FROM sessions WHERE "+where,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("loading session alias state: %w", err)
	}
	defer rows.Close()

	var aliases []string
	for rows.Next() {
		var id, agent string
		var filePath sql.NullString
		if err := rows.Scan(&id, &agent, &filePath); err != nil {
			return nil, fmt.Errorf("scanning session alias state: %w", err)
		}
		if aliasID := vibeFallbackAliasID(id, agent, filePath); aliasID != "" {
			aliases = append(aliases, aliasID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session alias state: %w", err)
	}
	return aliases, nil
}

func sessionIDsTx(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM sessions WHERE "+where,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("loading session ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning session id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session ids: %w", err)
	}
	return ids, nil
}

func vibeFallbackAliasID(id, agent string, filePath sql.NullString) string {
	if agent != "vibe" || !filePath.Valid || filePath.String == "" {
		return ""
	}
	dir := filepath.Base(filepath.Dir(filePath.String))
	if !strings.HasPrefix(dir, "session_") {
		return ""
	}
	fallbackID := "vibe:" + dir
	if idx := strings.LastIndex(id, "vibe:"); idx > 0 {
		fallbackID = id[:idx] + fallbackID
	}
	if fallbackID == id {
		return ""
	}
	return fallbackID
}

// DeleteSessionIfTrashed atomically deletes a session only if it
// is currently in the trash (deleted_at IS NOT NULL). Returns the
// number of rows affected. This avoids a TOCTOU race between
// checking deleted_at and performing the delete.
func (db *DB) DeleteSessionIfTrashed(ctx context.Context, id string) (int64, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()

	tx, err := w.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin delete-if-trashed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET deleted_at = deleted_at
		 WHERE id = ? AND deleted_at IS NOT NULL`,
		id,
	)
	if err != nil {
		return 0, fmt.Errorf(
			"locking trashed session %s: %w", id, err,
		)
	}
	locked, _ := res.RowsAffected()
	if locked == 0 {
		return 0, nil
	}
	n, err := deleteSessionsTx(ctx, tx, trashedSubagentTree, id)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit delete-if-trashed: %w", err)
	}
	return n, nil
}

// GetProjects returns project names with session counts.
func (db *DB) GetProjects(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]ProjectInfo, error) {
	rows, err := db.getReader().QueryContext(ctx, projectsSQL(excludeOneShot, excludeAutomated))
	if err != nil {
		return nil, fmt.Errorf("querying projects: %w", err)
	}
	defer rows.Close()

	var projects []ProjectInfo
	for rows.Next() {
		var p ProjectInfo
		if err := rows.Scan(&p.Name, &p.SessionCount); err != nil {
			return nil, fmt.Errorf("scanning project: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

func projectsSQL(excludeOneShot, excludeAutomated bool) string {
	q := `SELECT project, COUNT(*) as session_count
		FROM sessions
		WHERE message_count > 0
		  AND relationship_type NOT IN ('subagent', 'fork')
		  AND deleted_at IS NULL`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	// The project index avoids sorting but requires a table read for every row.
	return q + " GROUP BY +project ORDER BY +project"
}

// GetActiveProjectLabels returns every project attached to a non-deleted
// session, including fork and subagent sessions whose unique usage is eligible
// for aggregation.
func (db *DB) GetActiveProjectLabels(ctx context.Context) ([]string, error) {
	rows, err := db.getReader().QueryContext(ctx,
		`SELECT DISTINCT project
		 FROM sessions
		 WHERE deleted_at IS NULL
		 ORDER BY project`)
	if err != nil {
		return nil, fmt.Errorf("querying active project labels: %w", err)
	}
	defer rows.Close()

	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("scanning active project label: %w", err)
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

// ProjectInfo holds a project name and its session count.
type ProjectInfo struct {
	Name         string `json:"name"`
	SessionCount int    `json:"session_count"`
}

// GetAgents returns distinct agent names with session counts.
func (db *DB) GetAgents(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]AgentInfo, error) {
	rows, err := db.getReader().QueryContext(ctx, agentsSQL(excludeOneShot, excludeAutomated))
	if err != nil {
		return nil, fmt.Errorf("querying agents: %w", err)
	}
	defer rows.Close()

	agents := []AgentInfo{}
	for rows.Next() {
		var a AgentInfo
		if err := rows.Scan(&a.Name, &a.SessionCount); err != nil {
			return nil, fmt.Errorf("scanning agent: %w", err)
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func agentsSQL(excludeOneShot, excludeAutomated bool) string {
	q := `SELECT agent, COUNT(*) as session_count
		FROM sessions
		WHERE message_count > 0 AND agent <> ''
		  AND deleted_at IS NULL
		  AND relationship_type NOT IN ('subagent', 'fork')`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	// The agent index avoids sorting but requires a table read for every row.
	return q + " GROUP BY +agent ORDER BY +agent"
}

// AgentInfo holds an agent name and its session count.
type AgentInfo struct {
	Name         string `json:"name"`
	SessionCount int    `json:"session_count"`
}

// GetMachines returns distinct machine names.
func (db *DB) GetMachines(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]string, error) {
	q := "SELECT DISTINCT machine FROM sessions WHERE deleted_at IS NULL"
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	q += " ORDER BY machine"
	rows, err := db.getReader().QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	machines := []string{}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		machines = append(machines, m)
	}
	return machines, rows.Err()
}

// BranchInfo is a (project, branch) pair, keyed by project so same-named
// branches across repos stay distinct.
type BranchInfo struct {
	Project string `json:"project"`
	Branch  string `json:"branch"`
	Token   string `json:"token"`
}

// GetBranches returns distinct (project, git_branch) pairs, including the empty
// branch used for sessions with no recorded branch. This is the stable metadata
// contract consumed by clients that need opaque project-qualified tokens.
func (db *DB) GetBranches(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]BranchInfo, error) {
	q := `SELECT DISTINCT project, git_branch
		FROM sessions
		WHERE message_count > 0
		  AND relationship_type NOT IN ('subagent', 'fork')
		  AND deleted_at IS NULL`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	q += " ORDER BY project, git_branch"
	rows, err := db.getReader().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("querying branches: %w", err)
	}
	defer rows.Close()

	branches := []BranchInfo{}
	for rows.Next() {
		var branch BranchInfo
		if err := rows.Scan(&branch.Project, &branch.Branch); err != nil {
			return nil, fmt.Errorf("scanning branch: %w", err)
		}
		branch.Token = EncodeBranchFilterToken(branch.Project, branch.Branch)
		branches = append(branches, branch)
	}
	return branches, rows.Err()
}

// BranchScope selects which session relationships contribute (project,
// branch) pairs to SearchBranchNames.
type BranchScope int

const (
	// BranchScopeRoots counts only root sessions, matching
	// GetProjects/GetAgents, so sidebar dropdowns reflect real work
	// rather than subagents.
	BranchScopeRoots BranchScope = iota
	// BranchScopeAll also counts subagent and fork sessions, matching the
	// activity report and usage aggregation scope, so every branch that
	// can appear in those rollups is offered (and un-hidable) in their
	// filter controls.
	BranchScopeAll
)

const MaxBranchLimit = 100

// BranchQuery controls the branch-name picker query. Project filtering is
// applied before branch names are deduplicated across projects.
type BranchQuery struct {
	Projects []string
	// ExcludeProjects drops these projects before branch names are
	// deduplicated, so a name used only in an excluded project is not offered.
	ExcludeProjects  []string
	Search           string
	Limit            int
	Scope            BranchScope
	ExcludeOneShot   bool
	ExcludeAutomated bool
}

// BranchOption is one unqualified branch name offered by the picker.
type BranchOption struct {
	Branch string `json:"branch"`
}

// BranchResult is one bounded page of branch picker metadata.
type BranchResult struct {
	Branches []BranchOption `json:"branches"`
	HasMore  bool           `json:"has_more"`
}

// NormalizeBranchQuery applies the picker limit contract consistently across
// storage backends.
func NormalizeBranchQuery(q BranchQuery) BranchQuery {
	q.Search = strings.TrimSpace(q.Search)
	if q.Limit <= 0 || q.Limit > MaxBranchLimit {
		q.Limit = MaxBranchLimit
	}
	return q
}

// ScanBranchResult scans a limit+1 query and applies the shared has_more
// truncation contract. Rows must contain only git_branch in result order.
func ScanBranchResult(rows *sql.Rows, q BranchQuery) (BranchResult, error) {
	q = NormalizeBranchQuery(q)
	branches := []BranchOption{}
	for rows.Next() {
		var branch BranchOption
		if err := rows.Scan(&branch.Branch); err != nil {
			return BranchResult{}, fmt.Errorf("scanning branch: %w", err)
		}
		branches = append(branches, branch)
	}
	if err := rows.Err(); err != nil {
		return BranchResult{}, fmt.Errorf("iterating branches: %w", err)
	}
	hasMore := len(branches) > q.Limit
	if hasMore {
		branches = branches[:q.Limit]
	}
	return BranchResult{Branches: branches, HasMore: hasMore}, nil
}

// SearchBranchNames returns distinct git_branch values, including the empty
// branch, ordered by the latest matching session activity and then branch name.
func (db *DB) SearchBranchNames(
	ctx context.Context, query BranchQuery,
) (BranchResult, error) {
	query = NormalizeBranchQuery(query)
	q := `SELECT git_branch
		FROM sessions
		WHERE message_count > 0
		  AND deleted_at IS NULL`
	args := []any{}
	if query.Scope == BranchScopeRoots {
		q += " AND relationship_type NOT IN ('subagent', 'fork')"
	}
	if query.ExcludeOneShot {
		if !query.ExcludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if query.ExcludeAutomated {
		q += " AND is_automated = 0"
	}
	if len(query.Projects) > 0 {
		placeholders, projectArgs := InPlaceholders(query.Projects)
		q += " AND project IN " + placeholders
		args = append(args, projectArgs...)
	}
	if len(query.ExcludeProjects) > 0 {
		placeholders, projectArgs := InPlaceholders(query.ExcludeProjects)
		q += " AND project NOT IN " + placeholders
		args = append(args, projectArgs...)
	}
	if query.Search != "" {
		b := NewQueryBuilder(SQLiteQueryDialect(), 0)
		q += " AND " + searchtext.ContainsPredicate(b, "git_branch", query.Search)
		args = append(args, b.Args()...)
	}
	q += ` GROUP BY git_branch
		ORDER BY MAX(` + activityCoalesceSQLite + `) DESC,
			git_branch
		LIMIT ?`
	args = append(args, query.Limit+1)
	rows, err := db.getReader().QueryContext(ctx, q, args...)
	if err != nil {
		return BranchResult{}, fmt.Errorf("querying branches: %w", err)
	}
	defer rows.Close()
	return ScanBranchResult(rows, query)
}

// scanSessionRows iterates rows and scans each using
// scanSessionRow.
func scanSessionRows(rows *sql.Rows) ([]Session, error) {
	return ScanSessionRows(rows, false, false, scanSessionRowWithSource)
}

type activityRow struct {
	*sql.Rows
	activity sql.NullString
}

func (r *activityRow) Scan(dest ...any) error {
	return r.Rows.Scan(append(dest, &r.activity)...)
}

// ScanSessionRows reads a store's session projection and optional trailing recent sort key.
func ScanSessionRows(rows *sql.Rows, includeSource, activity bool, scan func(rowScanner, bool) (Session, error)) ([]Session, error) {
	var row rowScanner = rows
	var recent activityRow
	if activity {
		recent.Rows = rows
		row = &recent
	}

	sessions := []Session{}
	for rows.Next() {
		s, err := scan(row, includeSource)
		if err != nil {
			return nil, fmt.Errorf("scanning session: %w", err)
		}
		s.activityAt = recent.activity.String
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

// PruneFilter defines criteria for finding sessions to prune.
// Filters combine with AND. At least one must be set.
type PruneFilter struct {
	KeepIDs      []string // protect these sessions and their dependencies
	IDs          []string // exact session IDs
	Agent        string   // exact match
	Project      string   // substring match (LIKE '%x%')
	MaxMessages  *int     // user messages <= N (nil = no filter)
	Before       string   // ended_at < date (YYYY-MM-DD)
	FirstMessage string   // first_message LIKE 'prefix%'
}

// HasFilters reports whether at least one filter is set.
func (f PruneFilter) HasFilters() bool {
	return len(f.IDs) > 0 || f.Agent != "" ||
		f.Project != "" ||
		f.MaxMessages != nil ||
		f.Before != "" ||
		f.FirstMessage != ""
}

// escapeLike escapes SQL LIKE wildcard characters so user
// input is matched literally.
func escapeLike(s string) string {
	return EscapeLikePattern(s)
}

// FindPruneCandidates excludes ancestors of kept sessions and, unless
// selected by ID, their subagents.
func (db *DB) FindPruneCandidates(ctx context.Context, f PruneFilter) ([]Session, error) {
	if !f.HasFilters() {
		return nil, errors.New("at least one filter is required")
	}
	if f.Before != "" && !timeutil.IsValidDate(f.Before) {
		return nil, fmt.Errorf("invalid --before %q: use a valid calendar date as YYYY-MM-DD", f.Before)
	}

	where := "deleted_at IS NULL"
	args := []any{}
	if f.Agent != "" || len(f.IDs) > 0 {
		where = "1 = 1"
	}
	if f.Agent != "" {
		where += " AND agent = ?"
		args = append(args, f.Agent)
	}
	if len(f.IDs) > 0 {
		ids, err := json.Marshal(f.IDs)
		if err != nil {
			return nil, fmt.Errorf("encoding session IDs: %w", err)
		}
		where += " AND id IN (SELECT value FROM json_each(?))"
		args = append(args, string(ids))
	}
	if f.Project != "" {
		where += ` AND project LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(f.Project)+"%")
	}
	if f.MaxMessages != nil {
		where += ` AND (SELECT COUNT(*) FROM messages
			WHERE messages.session_id = sessions.id
			AND messages.role = 'user'
			AND messages.is_system = 0) <= ?`
		args = append(args, *f.MaxMessages)
	}
	if f.Before != "" {
		where += " AND COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, ''), created_at) < ?"
		args = append(args, f.Before)
	}
	if f.FirstMessage != "" {
		where += ` AND first_message LIKE ? ESCAPE '\'`
		args = append(args, escapeLike(f.FirstMessage)+"%")
	}

	if len(f.KeepIDs) > 0 {
		keep, err := json.Marshal(f.KeepIDs)
		if err != nil {
			return nil, fmt.Errorf("encoding kept session IDs: %w", err)
		}
		where += " AND id NOT IN (SELECT value FROM json_each(?))"
		args = append(args, string(keep))
	}

	// Kept sessions protect every ancestor, including through matching rows
	// and legacy whole-thread trash anchors.
	prefix := `WITH RECURSIVE matched(id) AS (
			SELECT id FROM sessions WHERE ` + where + `
		), protected(id) AS (
			SELECT id FROM sessions
			WHERE id NOT IN (SELECT id FROM matched)
			UNION
			SELECT s.parent_session_id FROM sessions AS s
			JOIN protected AS p ON s.id = p.id
			WHERE s.parent_session_id IS NOT NULL
			UNION
			SELECT s.id FROM protected AS p
			CROSS JOIN sessions AS s ON s.parent_session_id = p.id
			WHERE s.relationship_type = 'subagent' AND ?
			  AND EXISTS (SELECT 1 FROM sessions WHERE id = p.id)
			UNION
			SELECT a.id FROM sessions AS p
			JOIN protected ON p.id = protected.id
			JOIN sessions AS a ON a.id = substr(p.id, 1, length(p.id) - 37)
			WHERE substr(p.id, -37, 1) = '_'
			  AND a.deleted_at IS NOT NULL
			  AND a.trash_includes_codex_pages = 1
		) `
	args = append(args, len(f.IDs) == 0)
	query := prefix + "SELECT " + sessionPruneCols +
		" FROM sessions WHERE id IN (SELECT id FROM matched) AND id NOT IN (SELECT id FROM protected)" + `
		ORDER BY COALESCE(
			NULLIF(ended_at, ''),
			NULLIF(started_at, ''),
			created_at
		) DESC`

	rows, err := db.getReader().Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("finding prune candidates: %w", err)
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var s Session
		err := rows.Scan(
			&s.ID, &s.Project, &s.Machine, &s.Agent,
			&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
			&s.FirstMessage, &s.DisplayName, &s.StartedAt, &s.EndedAt,
			&s.MessageCount, &s.UserMessageCount,
			&s.ParentSessionID, &s.RelationshipType,
			&s.TotalOutputTokens, &s.PeakContextTokens,
			&s.HasTotalOutputTokens, &s.HasPeakContextTokens,
			&s.IsAutomated,
			&s.ToolFailureSignalCount, &s.ToolRetryCount,
			&s.EditChurnCount, &s.ConsecutiveFailureMax,
			&s.Outcome, &s.OutcomeConfidence,
			&s.EndedWithRole, &s.FinalFailureStreak,
			&s.SignalsPendingSince,
			&s.CompactionCount, &s.MidTaskCompactionCount,
			&s.ContextPressureMax,
			&s.HealthScore, &s.HealthGrade,
			&s.HasToolCalls, &s.HasContextData,
			&s.SecretLeakCount, &s.SecretsRulesVersion,
			&s.FrictionCount, &s.FrictionRulesVersion, &s.FrictionHash,
			&s.QualitySignalVersion,
			&s.ShortPromptCount, &s.UnstructuredStart,
			&s.MissingSuccessCriteriaCount,
			&s.MissingVerificationCount, &s.DuplicatePromptCount,
			&s.NoCodeContextCount, &s.RunawayToolLoopCount,
			&s.DataVersion,
			&s.Cwd, &s.GitBranch,
			&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion,
			&s.GroupKey, &s.TranscriptFidelity,
			&s.ParserMalformedLines, &s.IsTruncated,
			&s.DeletedAt, &s.TerminationStatus, &s.TranscriptRevision,
			&s.FilePath, &s.FileSize, &s.FileMtime, &s.CreatedAt,
			prLinksColumn{&s.PRLinks}, labelsColumn{&s.Labels},
		)
		if err != nil {
			return nil, fmt.Errorf("scanning prune candidate: %w", err)
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

// PruneSharedPaths returns source paths still referenced outside the candidates.
func (db *DB) PruneSharedPaths(ctx context.Context, candidates []Session) (map[string]bool, error) {
	counts := make(map[string]int)
	for _, s := range candidates {
		if s.FilePath != nil {
			counts[*s.FilePath]++
		}
	}
	paths := make(map[string]bool)
	if len(counts) == 0 {
		return paths, nil
	}
	// Indexed per-path lookups beat a full index scan for small selections.
	if len(counts) <= 1000 {
		for path, selected := range counts {
			var count int
			if err := db.getReader().QueryRow(ctx, `SELECT COUNT(*) FROM sessions WHERE file_path = ?`, path).Scan(&count); err != nil {
				return nil, fmt.Errorf("finding shared source paths: %w", err)
			}
			if count > selected {
				paths[path] = true
			}
		}
		return paths, nil
	}
	query := `SELECT file_path, COUNT(*) FROM sessions WHERE file_path IS NOT NULL GROUP BY file_path HAVING COUNT(*) > 1`
	rows, err := db.getReader().Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("finding shared source paths: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var count int
		if err := rows.Scan(&path, &count); err != nil {
			return nil, err
		}
		if counts[path] > 0 && count > counts[path] {
			paths[path] = true
		}
	}
	return paths, rows.Err()
}

// subagentTree follows only delegation edges. UNION stops malformed cycles.
func subagentTree(roots string) string {
	return filteredSubagentTree(roots, "")
}

func filteredSubagentTree(roots, childFilter string) string {
	return `id IN (
		WITH RECURSIVE tree(id) AS (
			SELECT id FROM sessions WHERE ` + roots + `
			UNION
			SELECT s.id FROM sessions s JOIN tree ON s.parent_session_id = tree.id
			WHERE s.relationship_type = 'subagent' ` + childFilter + `
		)
		SELECT id FROM tree
	)`
}

// Only restore or purge descendants trashed at the same time as the root.
var trashedSubagentTree = subagentTree("id = ?1") + `
	AND deleted_at = (SELECT deleted_at FROM sessions WHERE id = ?1)`

// SoftDeleteSession moves an active session and its subagents to user trash.
func (db *DB) SoftDeleteSession(ctx context.Context, id string) error {
	_, err := db.SoftDeleteSessions(ctx, []string{id})
	return err
}

// SoftDeleteSessions moves multiple sessions to user trash. Existing user
// deletions are skipped and source availability is left unchanged.
func (db *DB) SoftDeleteSessions(ctx context.Context, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning soft-delete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	deletedAt := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	total := 0
	const batchSize = 500
	for i := 0; i < len(ids); i += batchSize {
		end := min(i+batchSize, len(ids))
		batch := ids[i:end]

		args := make([]any, len(batch)+1)
		args[0] = deletedAt
		for j, id := range batch {
			args[j+1] = id
		}
		placeholders := strings.Repeat(",?", len(batch))[1:]

		res, err := tx.ExecContext(ctx,
			`UPDATE sessions
			 SET deleted_at = ?,
			     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE deleted_at IS NULL AND `+subagentTree("id IN ("+placeholders+") AND deleted_at IS NULL"),
			args...,
		)
		if err != nil {
			return 0, fmt.Errorf("soft-deleting batch: %w", err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing soft-delete tx: %w", err)
	}
	return total, nil
}

// RestoreSession clears deleted_at, makes the session visible again, and
// invalidates source freshness so changes made while it was trashed are parsed.
// Returns the number of rows affected (0 if session doesn't exist or is not in
// trash).
func (db *DB) RestoreSession(ctx context.Context, id string) (int64, error) {
	ids, err := db.RestoreSessionIDs(ctx, id)
	return int64(len(ids)), err
}

// RestoreSessionIDs returns the restored sessions for watcher refresh.
func (db *DB) RestoreSessionIDs(ctx context.Context, id string) ([]string, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := sessionIDsTx(ctx, tx, trashedSubagentTree, id)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		// Cap the version instead of overwriting it. Any version below
		// CurrentDataVersion marks the row stale for a reparse, but a session
		// parsed before a counting change (such as Claude split responses at
		// ClaudeSplitResponseDataVersion) must keep its older version so usage
		// readers still correct the totals it stored.
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions
			 SET deleted_at = NULL,
				 data_version = MIN(data_version, ?),
				 local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?`,
			max(CurrentDataVersion()-1, 0), id,
		); err != nil {
			return nil, err
		}
		if err := invalidateRestoredArchiveSourceTx(ctx, tx, id); err != nil {
			return nil, err
		}
		// Restoring a selected file ends the earlier whole-thread trash action.
		// Other materialized pages keep their own deleted_at values.
		if _, err := tx.ExecContext(ctx, `UPDATE sessions
			SET trash_includes_codex_pages = 0,
			    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			WHERE trash_includes_codex_pages = 1 AND (
				id = ?1 OR (substr(?1, -37, 1) = '_'
					AND id = substr(?1, 1, length(?1) - 37))
			)`, id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM local_session_source_baselines WHERE session_id = ?", id,
		); err != nil {
			return nil, err
		}
		// The source may have changed while this member was in trash. Force the
		// next sync to reparse it instead of trusting a digest persisted while
		// the member was intentionally skipped. Delete by path because a path can
		// have provider aliases in the freshness table.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM provider_freshness
			 WHERE file_path = (
				SELECT file_path FROM sessions WHERE id = ?
			 )
			 OR file_path = (
				SELECT CASE
					WHEN file_path LIKE '%.jsonl'
					THEN substr(file_path, 1, length(file_path) - 6) || '.meta.json'
					ELSE ''
				END
				FROM sessions WHERE id = ?
			 )`,
			id, id,
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// RenameSession sets or clears the display_name for a session.
// Pass nil to clear a custom name (reverts to session_name or first_message).
func (db *DB) RenameSession(ctx context.Context, id string, displayName *string) error {
	if db.usageOnlyStorage() {
		displayName = nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx,
		`UPDATE sessions
		 SET display_name = ?,
		     local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ? AND deleted_at IS NULL`,
		displayName, id,
	)
	if err != nil {
		return err
	}
	if db.usageOnlyStorage() {
		if err := clearUsageOnlyTextTx(tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TrashedWithParentSQL marks subagents trashed along with their parent. Trash
// lists them after the session that restores them.
const TrashedWithParentSQL = `EXISTS (SELECT 1 FROM sessions parent
	WHERE parent.id = sessions.parent_session_id AND parent.deleted_at = sessions.deleted_at
	  AND sessions.relationship_type = 'subagent')`

// ListTrashedSessions returns sessions that have been soft-deleted.
func (db *DB) ListTrashedSessions(
	ctx context.Context,
) ([]Session, error) {
	query := "SELECT " + sessionBaseCols +
		" FROM sessions WHERE deleted_at IS NOT NULL" +
		" ORDER BY deleted_at DESC, " + TrashedWithParentSQL
	rows, err := db.getReader().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("querying trashed sessions: %w", err)
	}
	defer rows.Close()
	return scanSessionRows(rows)
}

// EmptyTrash permanently deletes all soft-deleted sessions.
// Session IDs are recorded in excluded_sessions so the sync
// engine does not re-import them. Both operations run in a
// single transaction to prevent ghost exclusions when the
// delete fails. Returns the count of deleted rows.
func (db *DB) EmptyTrash(ctx context.Context) (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	w := db.getWriter()

	tx, err := w.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin empty-trash tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET deleted_at = deleted_at
		 WHERE deleted_at IS NOT NULL`,
	); err != nil {
		return 0, fmt.Errorf("locking trashed sessions: %w", err)
	}

	n, err := deleteSessionsTx(ctx, tx, "deleted_at IS NOT NULL")
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit empty-trash: %w", err)
	}
	return int(n), nil
}

// DeleteSessions removes multiple sessions by ID in a single
// transaction. Batches operations in groups of 500 to stay
// under SQLite variable limits. Deleted IDs are recorded in
// excluded_sessions so the sync engine does not re-import
// them. Returns count of deleted rows.
func (db *DB) DeleteSessions(ctx context.Context, ids []string) (int, error) {
	if err := db.requireWritable(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	total := 0
	const batchSize = 500
	for i := 0; i < len(ids); i += batchSize {
		end := min(i+batchSize, len(ids))
		batch := ids[i:end]

		args := make([]any, len(batch))
		for j, id := range batch {
			args[j] = id
		}
		placeholders := strings.Repeat(",?", len(batch))[1:]

		n, err := deleteSessionsTx(ctx, tx, "id IN ("+placeholders+")", args...)
		if err != nil {
			return 0, err
		}
		total += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing transaction: %w", err)
	}
	return total, nil
}

// ListSessionsModifiedBetween returns all sessions created or
// modified after since and at or before until.
//
// Uses file_mtime (nanoseconds since epoch from the source file)
// as the primary modification signal so that active sessions with
// new messages are detected even when ended_at has not changed.
// Falls back to session timestamps for rows without file_mtime.
//
// Precision note: file_mtime is compared as nanosecond integers,
// while text timestamps are normalized to millisecond precision
// (strftime '%f' -> 3 decimal places). Sub-millisecond differences
// in text timestamp fields are therefore truncated.
func (db *DB) ListSessionsModifiedBetween(
	ctx context.Context, since, until string,
	projects, excludeProjects []string,
) ([]Session, error) {
	query := "SELECT " + sessionMirrorCols + " FROM sessions"
	var (
		args  []any
		where []string
	)
	if since != "" {
		sinceTime, err := time.Parse(time.RFC3339Nano, since)
		if err != nil {
			return nil, fmt.Errorf(
				"parsing since timestamp %q: %w", since, err,
			)
		}
		sinceText := sinceTime.UTC().Format("2006-01-02T15:04:05.000Z")
		sinceNano := sinceTime.UnixNano()
		where = append(where, `(file_mtime > ?
			OR `+sqliteSyncTimestampExpr(colLocalModifiedAt)+` > ?
			OR `+sqliteSyncTimestampExpr(colBestTimestamp)+` > ?
			OR `+sqliteSyncTimestampExpr(colCreatedAt)+` > ?)`)
		args = append(args, sinceNano, sinceText, sinceText, sinceText)
	}
	if until != "" {
		untilTime, err := time.Parse(time.RFC3339Nano, until)
		if err != nil {
			return nil, fmt.Errorf(
				"parsing until timestamp %q: %w", until, err,
			)
		}
		untilText := untilTime.UTC().Format("2006-01-02T15:04:05.000Z")
		untilNano := untilTime.UnixNano()
		// COALESCE(file_mtime, -1) maps NULL to -1, which is always
		// <= untilNano. This is intentional: rows without file_mtime
		// should pass the upper-bound check and fall through to the
		// timestamp comparisons below. The since clause omits COALESCE
		// so that NULL file_mtime does not satisfy > sinceNano.
		where = append(where, `(COALESCE(file_mtime, -1) <= ?
			AND COALESCE(`+sqliteSyncTimestampExpr(colLocalModifiedAt)+`, '') <= ?
			AND `+sqliteSyncTimestampExpr(colBestTimestamp)+` <= ?
			AND `+sqliteSyncTimestampExpr(colCreatedAt)+` <= ?)`)
		args = append(args, untilNano, untilText, untilText, untilText)
	}
	if len(projects) > 0 {
		placeholders := make([]string, len(projects))
		for i, p := range projects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, "project IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(excludeProjects) > 0 {
		placeholders := make([]string, len(excludeProjects))
		for i, p := range excludeProjects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, "project NOT IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += ` ORDER BY created_at`

	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf(
			"listing sessions modified since %s: %w",
			since, err,
		)
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var s Session
		err := rows.Scan(
			&s.ID, &s.Project, &s.Machine, &s.Agent,
			&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
			&s.FirstMessage, &s.DisplayName, &s.SessionName, &s.StartedAt, &s.EndedAt,
			&s.MessageCount, &s.UserMessageCount,
			&s.ParentSessionID, &s.ParserParentSessionID, &s.RelationshipType,
			&s.TotalOutputTokens, &s.PeakContextTokens,
			&s.HasTotalOutputTokens, &s.HasPeakContextTokens,
			&s.IsAutomated,
			&s.ToolFailureSignalCount, &s.ToolRetryCount,
			&s.EditChurnCount, &s.ConsecutiveFailureMax,
			&s.Outcome, &s.OutcomeConfidence,
			&s.EndedWithRole, &s.FinalFailureStreak,
			&s.SignalsPendingSince,
			&s.CompactionCount, &s.MidTaskCompactionCount,
			&s.ContextPressureMax,
			&s.HealthScore, &s.HealthGrade,
			&s.HasToolCalls, &s.HasContextData,
			&s.SecretLeakCount, &s.SecretsRulesVersion,
			&s.FrictionCount, &s.FrictionRulesVersion, &s.FrictionHash,
			&s.QualitySignalVersion,
			&s.ShortPromptCount, &s.UnstructuredStart,
			&s.MissingSuccessCriteriaCount,
			&s.MissingVerificationCount, &s.DuplicatePromptCount,
			&s.NoCodeContextCount, &s.RunawayToolLoopCount,
			&s.DataVersion,
			&s.Cwd, &s.GitBranch,
			&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion,
			&s.GroupKey, &s.TranscriptFidelity,
			&s.ParserMalformedLines, &s.IsTruncated,
			&s.LastWriteIncremental, &s.grokLegacyTurns,
			&s.DeletedAt, &s.DeletionCause, &s.SourceMissingAt, &s.TrashIncludesCodexPages,
			&s.TerminationStatus, &s.FilePath, &s.FileSize,
			&s.FileMtime, &s.NextOrdinal, &s.LastEntryUUID,
			&s.FileInode, &s.FileDevice,
			&s.FileHash, &s.LocalModifiedAt,
			&s.TranscriptRevision, &s.CreatedAt, &s.ProjectAssigned,
			prLinksColumn{&s.PRLinks}, labelsColumn{&s.Labels},
			&s.storedParserRelationshipType, &s.relationshipInferred, &s.spawnLinked,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning session: %w", err)
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

// ListSessionsForMirrorWindow returns sessions whose sync_marker lies in
// [since, +inf); the lower bound is inclusive and an empty since is
// unbounded. The marker is the trigger-maintained max of the four sync
// signals, so "marker >= since" is equivalent to "any signal >= since".
// Inclusive selection is required for mirror pushes: a boundary-equal
// update must be re-selected (the caller dedupes with fingerprints).
//
// The window deliberately has no upper bound. The marker is a MAX over
// timestamp signals, so one future-dated signal (for example a
// clock-skewed file_mtime) pushes it past any wall-clock cutoff; an upper
// bound would then exclude the session from every incremental window
// until wall time caught up, leaving later real changes (content,
// local_modified_at) unmirrored. Without the bound such a session is
// merely a perpetual candidate whose unchanged fingerprint is cheaply
// skipped on each push.
func projectScopeWhere(col string, projects, excludeProjects []string) (string, []any) {
	var (
		where []string
		args  []any
	)
	if len(projects) > 0 {
		placeholders := make([]string, len(projects))
		for i, p := range projects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, col+" IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(excludeProjects) > 0 {
		placeholders := make([]string, len(excludeProjects))
		for i, p := range excludeProjects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, col+" NOT IN ("+strings.Join(placeholders, ", ")+")")
	}
	return strings.Join(where, " AND "), args
}

// ScopedRelationshipProvenance holds the ownership, exclusion, and normalized
// relationship provenance fields a targeted mirror backfill needs without
// loading messages or transcripts.
type ScopedRelationshipProvenance struct {
	ID                     string
	Machine                string
	Agent                  string
	FilePath               *string
	ParserRelationshipType string
	RelationshipInferred   bool
	SpawnLinked            bool
	RelationshipType       string
}

// ListScopedRelationshipProvenance returns ownership, exclusion, and
// relationship provenance fields for all sessions matching the project filter
// scope.
func (db *DB) ListScopedRelationshipProvenance(
	ctx context.Context, projects, excludeProjects []string,
) ([]ScopedRelationshipProvenance, error) {
	query := `SELECT id, machine, agent, file_path, parent_session_id,
		parser_parent_session_id, relationship_type, parser_relationship_type,
		relationship_inferred, spawn_linked, entrypoint, session_kind,
		source_session_id, is_automated
		FROM sessions`
	where, args := projectScopeWhere("project", projects, excludeProjects)
	if where != "" {
		query += " WHERE " + where
	}
	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing scoped relationship provenance: %w", err)
	}
	defer rows.Close()
	var out []ScopedRelationshipProvenance
	for rows.Next() {
		var (
			s          Session
			filePath   sql.NullString
			entrypoint sql.NullString
			kind       sql.NullString
			sourceID   sql.NullString
		)
		if err := rows.Scan(
			&s.ID, &s.Machine, &s.Agent, &filePath,
			&s.ParentSessionID, &s.ParserParentSessionID,
			&s.RelationshipType, &s.storedParserRelationshipType,
			&s.relationshipInferred, &s.spawnLinked,
			&entrypoint, &kind, &sourceID, &s.IsAutomated,
		); err != nil {
			return nil, fmt.Errorf("scanning scoped relationship provenance: %w", err)
		}
		if filePath.Valid {
			fp := filePath.String
			s.FilePath = &fp
		}
		s.Entrypoint = entrypoint.String
		s.SessionKind = kind.String
		s.SourceSessionID = sourceID.String
		out = append(out, ScopedRelationshipProvenance{
			ID:                     s.ID,
			Machine:                s.Machine,
			Agent:                  s.Agent,
			FilePath:               s.FilePath,
			ParserRelationshipType: PersistedParserRelationship(s),
			RelationshipInferred:   SessionRelationshipInferred(s),
			SpawnLinked:            s.SpawnLinked(),
			RelationshipType:       SessionRelationship(s),
		})
	}
	return out, rows.Err()
}

func (db *DB) ListSessionsForMirrorWindow(
	ctx context.Context, since string,
	projects, excludeProjects []string,
) ([]Session, error) {
	query := "SELECT " + sessionMirrorCols + " FROM sessions"
	var (
		args  []any
		where []string
	)
	if since != "" {
		normalized, err := normalizeMirrorWindowBound(since)
		if err != nil {
			return nil, err
		}
		where = append(where, "sync_marker >= ?")
		args = append(args, normalized)
	}
	if len(projects) > 0 {
		placeholders := make([]string, len(projects))
		for i, p := range projects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, "project IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(excludeProjects) > 0 {
		placeholders := make([]string, len(excludeProjects))
		for i, p := range excludeProjects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, "project NOT IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY created_at"

	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf(
			"listing sessions for mirror window since %s: %w", since, err,
		)
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var s Session
		err := rows.Scan(
			&s.ID, &s.Project, &s.Machine, &s.Agent,
			&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
			&s.FirstMessage, &s.DisplayName, &s.SessionName, &s.StartedAt, &s.EndedAt,
			&s.MessageCount, &s.UserMessageCount,
			&s.ParentSessionID, &s.ParserParentSessionID, &s.RelationshipType,
			&s.TotalOutputTokens, &s.PeakContextTokens,
			&s.HasTotalOutputTokens, &s.HasPeakContextTokens,
			&s.IsAutomated,
			&s.ToolFailureSignalCount, &s.ToolRetryCount,
			&s.EditChurnCount, &s.ConsecutiveFailureMax,
			&s.Outcome, &s.OutcomeConfidence,
			&s.EndedWithRole, &s.FinalFailureStreak,
			&s.SignalsPendingSince,
			&s.CompactionCount, &s.MidTaskCompactionCount,
			&s.ContextPressureMax,
			&s.HealthScore, &s.HealthGrade,
			&s.HasToolCalls, &s.HasContextData,
			&s.SecretLeakCount, &s.SecretsRulesVersion,
			&s.FrictionCount, &s.FrictionRulesVersion, &s.FrictionHash,
			&s.QualitySignalVersion,
			&s.ShortPromptCount, &s.UnstructuredStart,
			&s.MissingSuccessCriteriaCount,
			&s.MissingVerificationCount, &s.DuplicatePromptCount,
			&s.NoCodeContextCount, &s.RunawayToolLoopCount,
			&s.DataVersion,
			&s.Cwd, &s.GitBranch,
			&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion,
			&s.GroupKey, &s.TranscriptFidelity,
			&s.ParserMalformedLines, &s.IsTruncated,
			&s.LastWriteIncremental, &s.grokLegacyTurns,
			&s.DeletedAt, &s.DeletionCause, &s.SourceMissingAt, &s.TrashIncludesCodexPages,
			&s.TerminationStatus, &s.FilePath, &s.FileSize,
			&s.FileMtime, &s.NextOrdinal, &s.LastEntryUUID,
			&s.FileInode, &s.FileDevice,
			&s.FileHash, &s.LocalModifiedAt,
			&s.TranscriptRevision, &s.CreatedAt, &s.ProjectAssigned,
			prLinksColumn{&s.PRLinks}, labelsColumn{&s.Labels},
			&s.storedParserRelationshipType, &s.relationshipInferred, &s.spawnLinked,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning session: %w", err)
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

// CountSessionsForMirrorScope returns the number of sessions in the given
// project scope, matching ListSessionsForMirrorWindow's project filtering
// with no time bound. Mirror pushes use this for a cheap diagnostics count
// (Diagnostics.LocalSessionCount) without materializing every session.
func (db *DB) CountSessionsForMirrorScope(
	ctx context.Context, projects, excludeProjects []string,
) (int, error) {
	query := "SELECT COUNT(*) FROM sessions"
	var (
		args  []any
		where []string
	)
	if len(projects) > 0 {
		placeholders := make([]string, len(projects))
		for i, p := range projects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, "project IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(excludeProjects) > 0 {
		placeholders := make([]string, len(excludeProjects))
		for i, p := range excludeProjects {
			placeholders[i] = "?"
			args = append(args, p)
		}
		where = append(where, "project NOT IN ("+strings.Join(placeholders, ", ")+")")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	var count int
	if err := db.getReader().QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting sessions for mirror scope: %w", err)
	}
	return count, nil
}

// MirrorPushCutoff returns the cutoff a mirror push records as its next
// window's lower bound. It reads the clock while holding the write lock, so
// no write transaction is open: every write stamped before the cutoff has
// committed and is visible to the push's later listing, and every later write
// is stamped at or after the cutoff. A cutoff read without the lock can fall
// after the stamp of a write that commits only after the push lists sessions;
// no later window would list that write.
//
// It also waits while the writer is closed for a worker handoff. A sync-worker
// child writes the archive then, outside this process's write lock, so a
// cutoff taken during the handoff has the same gap. MirrorPushCutoff returns
// ctx.Err() if ctx ends first, including while a long write holds the lock.
func (db *DB) MirrorPushCutoff(ctx context.Context) (string, error) {
	for {
		if err := db.WaitForWriter(ctx); err != nil {
			return "", err
		}
		if err := db.lockWriterCtx(ctx); err != nil {
			return "", err
		}
		if !db.writerClosed.Load() {
			cutoff := time.Now().UTC().Format(mirrorWindowBoundLayout)
			db.mu.Unlock()
			return cutoff, nil
		}
		db.mu.Unlock()
	}
}

// lockWriterCtx takes the write lock, or returns once ctx ends.
func (db *DB) lockWriterCtx(ctx context.Context) error {
	if err := lockctx.Lock(ctx, &db.mu); err != nil {
		return fmt.Errorf("stopped while waiting for an archive write to finish: %w", err)
	}
	return nil
}

var (
	cacheWriteWait    = time.Second
	errCacheWriteBusy = errors.New("cache write skipped: archive writer busy")
)

// beginCacheWrite bounds writer acquisition but leaves the transaction on the request context.
func (db *DB) beginCacheWrite(ctx context.Context) (*sql.Tx, func(), error) {
	waitCtx, cancel := context.WithTimeout(ctx, cacheWriteWait)
	defer cancel()
	busy := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if waitCtx.Err() != nil {
			return errCacheWriteBusy
		}
		return err
	}
	if err := db.lockWriterCtx(waitCtx); err != nil {
		return nil, nil, busy(err)
	}
	conn, err := db.getWriter().Conn(waitCtx)
	if err != nil {
		db.mu.Unlock()
		return nil, nil, busy(err)
	}
	release := func() { _ = conn.Close(); db.mu.Unlock() }
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		release()
		return nil, nil, err
	}
	return tx, release, nil
}

// WaitForWriter blocks while the writer is closed for a worker handoff. It
// returns ctx.Err() if ctx ends first. A write can still fail if a new
// handoff starts after it returns. A wait that lasts writerHandoffNoticeAfter
// is logged and reported to the notice set by WithWriterWaitNotice.
func (db *DB) WaitForWriter(ctx context.Context) error {
	start := time.Now()
	announced := false
	for db.writerClosed.Load() {
		if !announced && time.Since(start) >= writerHandoffNoticeAfter {
			announced = true
			log.Printf("waiting for a local sync to finish before writing the archive")
			if notice, ok := ctx.Value(writerWaitNoticeKey{}).(func()); ok {
				notice()
			}
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("gave up waiting for the local sync to finish: %w", ctx.Err())
			}
			return fmt.Errorf("stopped while waiting for the local sync to finish: %w", ctx.Err())
		case <-time.After(writerHandoffPollInterval):
		}
	}
	return nil
}

// RetryAcrossHandoff retries a write rejected by a closed writer, waiting for
// the worker handoff to finish or ctx to end before trying again.
func RetryAcrossHandoff[T any](
	ctx context.Context, local *DB, write func() (T, error),
) (T, error) {
	for {
		value, err := write()
		if !errors.Is(err, ErrWriterClosed) {
			return value, err
		}
		if err := local.WaitForWriter(ctx); err != nil {
			return value, err
		}
	}
}

type writerWaitNoticeKey struct{}

// WithWriterWaitNotice returns a context whose WaitForWriter calls notice when
// a wait for a worker handoff lasts long enough to log. A daemon push uses it
// to tell its client why the push paused.
func WithWriterWaitNotice(ctx context.Context, notice func()) context.Context {
	return context.WithValue(ctx, writerWaitNoticeKey{}, notice)
}

// writerHandoffPollInterval spaces checks for the end of a worker handoff.
// Handoffs last seconds to minutes.
const writerHandoffPollInterval = 50 * time.Millisecond

// writerHandoffNoticeAfter is how long WaitForWriter waits before it logs that
// it is waiting, so a short handoff stays quiet.
const writerHandoffNoticeAfter = 5 * time.Second

// normalizeMirrorWindowBound parses an RFC3339Nano timestamp and formats it
// as ms-precision UTC text matching the sync_marker column format, so the
// bound compares correctly against trigger-maintained markers.
func normalizeMirrorWindowBound(bound string) (string, error) {
	parsed, err := time.Parse(time.RFC3339Nano, bound)
	if err != nil {
		return "", fmt.Errorf("parsing mirror window bound %q: %w", bound, err)
	}
	return parsed.UTC().Format(mirrorWindowBoundLayout), nil
}

// mirrorWindowBoundLayout matches the trigger-maintained sync_marker text.
const mirrorWindowBoundLayout = "2006-01-02T15:04:05.000Z"

// SessionProjectsByIDs returns each session's current project keyed by session
// ID. IDs with no sessions row are absent from the result, so a caller can tell
// "unknown session" (missing key) from "empty project" (present, empty value).
// It is the live-project source for scoping a filtered push by each session's
// current project rather than by a possibly stale mirror.
func (db *DB) SessionProjectsByIDs(
	ctx context.Context, ids []string,
) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	err := queryChunked(ids, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := db.getReader().QueryContext(ctx,
			"SELECT id, project FROM sessions WHERE id IN "+placeholders, args...)
		if err != nil {
			return fmt.Errorf("reading session projects: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, project string
			if err := rows.Scan(&id, &project); err != nil {
				return fmt.Errorf("scanning session project: %w", err)
			}
			out[id] = project
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// trustedSQLiteExpr is a string type for SQL expressions known to be safe
// (literals, column references). Using a distinct type prevents accidental
// injection of user input, mirroring the trustedSQL pattern in pgsync/time.go.
type trustedSQLiteExpr string

const (
	colLocalModifiedAt trustedSQLiteExpr = "NULLIF(local_modified_at, '')"
	colBestTimestamp   trustedSQLiteExpr = `COALESCE(
				NULLIF(ended_at, ''),
				NULLIF(started_at, ''),
				created_at
			)`
	colCreatedAt trustedSQLiteExpr = "created_at"
)

func sqliteSyncTimestampExpr(expr trustedSQLiteExpr) string {
	return "strftime('%Y-%m-%dT%H:%M:%fZ', " + string(expr) + ")"
}

// SessionMirrorSnapshot keeps the raw session names, dependent rows, and
// fingerprint inputs from the same committed archive version.
type SessionMirrorSnapshot struct {
	Session             Session
	IsLaunched          bool
	Messages            []Message
	Usage               []UsageEvent
	CommitLinks         []CommitLinkRow
	Findings            []SecretFinding
	Pins                []PinnedMessage
	PlanUsage           *SessionPlanUsage // nil when the session has none
	ImageText           []ImageTextRow
	UsageFingerprint    string
	ToolCallFingerprint string
}

func (db *DB) LoadSessionMirrorSnapshot(ctx context.Context, id string) (*SessionMirrorSnapshot, error) {
	return db.loadSessionMirrorSnapshot(ctx, id, nil)
}

func (db *DB) loadSessionMirrorSnapshot(ctx context.Context, id string, afterSession func()) (*SessionMirrorSnapshot, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("beginning mirror source snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	session, err := scanSessionFullRow(tx.QueryRowContext(ctx,
		"SELECT "+sessionMirrorCols+" FROM sessions WHERE id = ?", id), id)
	if err != nil || session == nil {
		return nil, err
	}
	if afterSession != nil {
		afterSession()
	}
	result := &SessionMirrorSnapshot{Session: *session}
	if err := tx.QueryRowContext(ctx, `SELECT `+activityLaunchedSQL()+` FROM sessions s WHERE s.id = ?`, id).Scan(&result.IsLaunched); err != nil {
		return nil, err
	}
	if result.Messages, err = allMessagesWithQuerier(ctx, tx, id, selectMessageCols); err != nil {
		return nil, err
	}
	if result.Usage, err = usageEventsWithQuerier(ctx, tx, id, 0); err != nil {
		return nil, err
	}
	if result.Findings, err = sessionSecretFindingsWithQuerier(ctx, tx, id); err != nil {
		return nil, err
	}
	identities, err := json.Marshal(sessionTrailerIdentities(id))
	if err != nil {
		return nil, err
	}
	owners, err := resolveTrailerOwners(ctx, tx, `session_id IN (SELECT value FROM json_each(?))`, string(identities))
	if err != nil {
		return nil, err
	}
	if result.CommitLinks, err = sessionCommitLinkRows(ctx, tx, owners, "l.session_id=?", id); err != nil {
		return nil, err
	}
	if result.Pins, err = pinnedMessagesWithQuerier(ctx, tx, id, ""); err != nil {
		return nil, err
	}
	if result.PlanUsage, err = sessionPlanUsageWithQuerier(ctx, tx, id); err != nil {
		return nil, err
	}
	if result.ImageText, err = sessionImageTextRows(ctx, tx, []string{id}); err != nil {
		return nil, err
	}
	usage := make(map[string]string, 1)
	if err := appendUsageEventFingerprints(ctx, tx, usage, []string{id}, nil, false); err != nil {
		return nil, err
	}
	result.UsageFingerprint = usage[id]
	if result.ToolCallFingerprint, err = toolCallFingerprintWithQuerier(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("finishing mirror source snapshot: %w", err)
	}
	return result, nil
}

// GetSessionTreeMarker reads the parent and its direct children in one snapshot.
func (db *DB) GetSessionTreeMarker(ctx context.Context, id string) (SessionTreeSnapshot, error) {
	rows, err := db.getReader().QueryContext(ctx, "SELECT id, "+sessionVersionColumns+" FROM sessions WHERE id = ? OR (parent_session_id = ? AND deleted_at IS NULL) ORDER BY CASE WHEN id = ? THEN 0 ELSE 1 END", id, id, id)
	if err != nil {
		return SessionTreeSnapshot{}, err
	}
	defer rows.Close()
	var entries []SessionTreeEntry
	for rows.Next() {
		var e SessionTreeEntry
		var v sessionVersionRow
		if err := rows.Scan(append([]any{&e.ID}, v.fields()...)...); err != nil {
			return SessionTreeSnapshot{}, err
		}
		e.Count, e.Version = v.count, v.version()
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return SessionTreeSnapshot{}, err
	}
	if len(entries) == 0 || entries[0].ID != id {
		return SessionTreeSnapshot{}, errors.New("session not found")
	}
	return NewSessionTreeSnapshot(entries)
}
