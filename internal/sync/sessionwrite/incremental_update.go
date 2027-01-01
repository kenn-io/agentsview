package sessionwrite

import (
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// IncrementalUpdate holds the delta produced by an
// incremental JSONL parse, used to partially update the
// session row without overwriting unrelated columns.
type IncrementalUpdate struct {
	Agent               parser.AgentType
	SessionID           string
	Project             string
	SourceProject       string
	Machine             string
	Cwd                 string
	RecordedGitRemote   string // appended lines never carry the source's URL
	Msgs                []parser.ParsedMessage
	LateHookMsgs        []parser.ParsedMessage
	LateHookSpliceFrom  *int
	PRLinks             []parser.PRLink
	Links               []parser.ClaudeSubagentLink
	PRLinks             []parser.PRLink
	ToolCallUpdates     []parser.ParsedToolCallUpdate
	MessageUsageUpdates []parser.ParsedMessageTokenUsageUpdate
	// SessionTotal is the last total the appended lines record for the whole
	// session. nil keeps the stored one.
	SessionTotal *parser.ParsedSessionTotal
	// checkpoint is the machine-local parser checkpoint to persist in the
	// same transaction as this incremental delta. nil keeps the existing
	// checkpoint (or leaves none).
	Checkpoint           *db.ParserCheckpoint
	CheckpointBlobs      *db.ParserCheckpointBlobs
	EndedAt              time.Time
	TerminationStatus    *string
	MsgCount             int // total (old + new)
	UserMsgCount         int // total (old + new)
	FileSize             int64
	FileMtime            int64
	FileHash             string
	NextOrdinal          int
	LastEntryUUID        string
	TotalOutputTokens    int // absolute (old + new)
	PeakContextTokens    int // absolute max(old, new)
	HasTotalOutputTokens bool
	HasPeakContextTokens bool
	ProviderStatHash     *PendingProviderStatHash
	// SuffixReplace marks a delta that re-parses the open same-message.id
	// assistant run from its first record. msgs replaces every stored row
	// from ReplaceFromOrdinal onward; rows below it are left untouched and
	// the write adjusts the session aggregates from the replaced range, so
	// the count and token fields above are unused on this path.
	SuffixReplace bool
	// ReplaceFromOrdinal is the ordinal of the run's merged message: the
	// first stored ordinal the re-parsed suffix replaces.
	ReplaceFromOrdinal int
}

// hasSubstantiveUserMessage reports whether the delta contains a user
// message with non-whitespace content. Such deltas can change prompt-derived
// heuristics, which the incremental signal maintainer does not fold; they
// fall back to the debounced full recompute.
func (inc *IncrementalUpdate) hasSubstantiveUserMessage() bool {
	for _, m := range inc.Msgs {
		if m.Role == parser.RoleUser && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult &&
			strings.TrimSpace(m.Content) != "" {
			return true
		}
	}
	return false
}
