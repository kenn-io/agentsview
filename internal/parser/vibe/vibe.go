package vibe

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// VibeMessage represents a single message in a Mistral Vibe session
type VibeMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []VibeToolCall `json:"tool_calls,omitempty"`
	Name             string         `json:"name,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	MessageID        string         `json:"message_id,omitempty"`
	Injected         bool           `json:"injected,omitempty"`
	Model            string         `json:"model,omitempty"`
}

// VibeToolCall represents a tool invocation in Vibe
type VibeToolCall struct {
	ID       string               `json:"id"`
	Index    int                  `json:"index,omitempty"`
	Function VibeToolCallFunction `json:"function"`
}

// VibeToolCallFunction represents the function details of a tool call
type VibeToolCallFunction struct {
	Name      string         `json:"name"`
	Arguments jsontext.Value `json:"arguments"`
}

// VibeSessionMetadata represents session-level metadata from meta.json
type VibeSessionMetadata struct {
	SessionID       string    `json:"session_id"`
	ParentSessionID *string   `json:"parent_session_id"`
	StartTime       time.Time `json:"start_time"`
	EndTime         time.Time `json:"end_time"`
	GitCommit       string    `json:"git_commit,omitempty"`
	GitBranch       string    `json:"git_branch,omitempty"`
	Model           string    `json:"model,omitempty"`
	WorkingDir      string    `json:"working_dir,omitempty"`
	Title           string    `json:"title,omitempty"`
	Stats           VibeStats `json:"stats,omitempty"`
	Environment     struct {
		WorkingDirectory string `json:"working_directory,omitempty"`
	} `json:"environment,omitempty"`
	Config struct {
		ActiveModel string `json:"active_model,omitempty"`
	} `json:"config,omitempty"`
}

// VibeStats represents token usage statistics from meta.json
type VibeStats struct {
	Steps                    int   `json:"steps"`
	SessionPromptTokens      int   `json:"session_prompt_tokens"`
	SessionCompletionTokens  int   `json:"session_completion_tokens"`
	SessionCachedTokens      int   `json:"session_cached_tokens"`
	ContextTokens            int   `json:"context_tokens"`
	LastTurnPromptTokens     int   `json:"last_turn_prompt_tokens"`
	LastTurnCompletionTokens int   `json:"last_turn_completion_tokens"`
	LastTurnCachedTokens     int   `json:"last_turn_cached_tokens"`
	SessionTotalLLMTokens    int64 `json:"session_total_llm_tokens"`
	LastTurnTotalTokens      int   `json:"last_turn_total_tokens"`
}

// parseVibeResult parses a Mistral Vibe messages.jsonl file into a ParseResult.
// It owns the on-disk shape (messages.jsonl plus the sibling meta.json) for the
// Vibe provider; the package-level entrypoint was folded onto the provider.
func parseVibeResultFile(ctx context.Context, path string, fileInfo parser.FileInfo) (parser.ParseResult, error) {
	result := parser.ParseResult{
		Session: parser.ParsedSession{
			Agent:     parser.AgentVibe,
			File:      fileInfo,
			StartedAt: time.Unix(0, fileInfo.Mtime),
			EndedAt:   time.Unix(0, fileInfo.Mtime),
		},
	}

	// Extract session ID from directory name as a fallback. The "vibe:"
	// prefix is always applied so prefix-based routing (AgentByPrefix,
	// FindSourceFile) works even when meta.json is missing.
	// Path format: .../session/session_YYYYMMDD_HHMMSS_uuid/messages.jsonl
	dir := filepath.Dir(path)
	result.Session.ID = "vibe:" + filepath.Base(dir)
	result.Session.Project = "vibe"

	sessionModel, sessionStats, hasMetaData, err := applyVibeMetadata(ctx, &result, dir)
	if err != nil {
		return result, err
	}
	if sessionStats.ContextTokens > 0 {
		result.Session.HasPeakContextTokens = true
		result.Session.PeakContextTokens = sessionStats.ContextTokens
	} else if sessionStats.SessionPromptTokens > 0 {
		result.Session.HasPeakContextTokens = true
		result.Session.PeakContextTokens = sessionStats.SessionPromptTokens
	}

	// Parse messages.jsonl
	file, err := os.Open(path)
	if err != nil {
		return result, fmt.Errorf("failed to open Vibe session file: %w", err)
	}
	defer file.Close()

	lr := parser.NewLineReaderContext(ctx, file, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	messageOrdinal := 0

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}

		var vibeMsg VibeMessage
		if err := json.Unmarshal([]byte(line), &vibeMsg); err != nil {
			result.Session.MalformedLines++
			continue
		}

		// Try to extract session model from first assistant message if not set yet
		if sessionModel == "" && vibeMsg.Role == "assistant" && vibeMsg.Model != "" {
			sessionModel = vibeMsg.Model
		}

		// Tool results are separate "tool" records linked back to the
		// assistant's tool call via tool_call_id. Emit them as an empty
		// RoleUser carrier message (matching the Hermes/QClaw/OpenClaw
		// convention) so the sync engine's pairToolResults can attach the
		// result to the originating tool call by ID; the carrier message
		// itself is filtered out of the visible transcript afterward.
		if vibeMsg.Role == "tool" {
			if vibeMsg.ToolCallID == "" {
				continue
			}
			quoted, err := json.Marshal(vibeMsg.Content)
			if err != nil {
				continue
			}
			result.Messages = append(result.Messages, parser.ParsedMessage{
				Ordinal:       messageOrdinal,
				Role:          parser.RoleUser,
				Content:       "",
				ContentLength: len(vibeMsg.Content),
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID:     vibeMsg.ToolCallID,
					ContentRaw:    string(quoted),
					ContentLength: len(vibeMsg.Content),
				}},
			})
			messageOrdinal++
			continue
		}

		// Convert Vibe message to AgentsView ParsedMessage
		msg, _ := convertVibeMessage(vibeMsg, messageOrdinal, sessionModel)
		result.Messages = append(result.Messages, msg)

		messageOrdinal++
	}

	if err := lr.Err(); err != nil {
		return result, fmt.Errorf("failed to read Vibe session file: %w", err)
	}
	result.Session.MalformedLines += lr.SkippedLines()

	setVibeMessageMetadata(&result)

	// Create usage events from session stats if we have stats, a model, and any token data
	if hasMetaData && sessionModel != "" {
		if usageEvents := vibeUsageEvents(
			sessionStats, sessionModel, result.Session.ID,
			result.Session.StartedAt, result.Session.EndedAt,
		); len(usageEvents) > 0 {
			result.UsageEvents = usageEvents
		}
	}

	return result, nil
}

func applyVibeMetadata(ctx context.Context, result *parser.ParseResult, dir string) (string, VibeStats, bool, error) {
	var sessionModel string
	var sessionStats VibeStats
	var hasMetaData bool
	metaPath := filepath.Join(dir, "meta.json")
	metaData, metaErr := parseVibeMetadata(metaPath)
	switch {
	case metaErr != nil && errors.Is(metaErr, os.ErrNotExist):
		// meta.json has not been written yet (a freshly created session):
		// keep the directory-name fallback ID set above.
	case metaErr != nil:
		// meta.json exists but the full parse failed: a partial write or a
		// single malformed optional field. Recover the identity-bearing fields
		// through a tolerant minimal parse so a transient error cannot replace
		// the canonical row or its repository classification with fallbacks. If
		// even the minimal parse fails, surface the error so sync retries and
		// leaves the existing row untouched.
		identity, identityErr := parseVibeIdentityMetadata(metaPath)
		if identityErr != nil {
			return "", VibeStats{}, false, fmt.Errorf(
				"parsing Vibe meta.json %s: %w", metaPath, metaErr,
			)
		}
		if identity.SessionID != "" {
			result.Session.ID = "vibe:" + identity.SessionID
			result.Session.SourceSessionID = identity.SessionID
		}
		if identity.WorkingDir != "" {
			result.Session.Cwd = identity.WorkingDir
			if project := parser.ExtractProjectFromCwdWithBranchContext(
				ctx, identity.WorkingDir, identity.GitBranch,
			); project != "" {
				result.Session.Project = project
			}
		}
		if identity.GitBranch != "" {
			result.Session.GitBranch = identity.GitBranch
		}
	default:
		hasMetaData = true
		sessionStats = metaData.Stats
		// Use the actual session_id from meta.json as the canonical ID
		if metaData.SessionID != "" {
			result.Session.ID = "vibe:" + metaData.SessionID
			result.Session.SourceSessionID = metaData.SessionID
		}
		if metaData.Title != "" {
			result.Session.SessionName = metaData.Title
		}
		if !metaData.StartTime.IsZero() {
			result.Session.StartedAt = metaData.StartTime
		}
		if !metaData.EndTime.IsZero() {
			result.Session.EndedAt = metaData.EndTime
		}
		if metaData.Model != "" {
			sessionModel = metaData.Model
		}
		if metaData.WorkingDir != "" {
			result.Session.Cwd = metaData.WorkingDir
			// Derive a human-readable project name from the working
			// directory (the enclosing git repo, or its basename),
			// matching how Claude sessions are grouped. Falls back to
			// "vibe" when no working directory is recorded.
			if p := parser.ExtractProjectFromCwdWithBranchContext(
				ctx, metaData.WorkingDir, metaData.GitBranch,
			); p != "" {
				result.Session.Project = p
			}
		}
		if metaData.GitBranch != "" {
			result.Session.GitBranch = metaData.GitBranch
		}
		if metaData.GitCommit != "" {
			result.Session.SourceVersion = metaData.GitCommit
		}
		// Extract token usage from stats
		if metaData.Stats.SessionCompletionTokens > 0 {
			result.Session.HasTotalOutputTokens = true
			result.Session.TotalOutputTokens = metaData.Stats.SessionCompletionTokens
		}

		// Handle parent session relationship. The parent reference is a
		// bare session_id, so prefix it to match the canonical ID scheme.
		if metaData.ParentSessionID != nil && *metaData.ParentSessionID != "" {
			result.Session.ParentSessionID = "vibe:" + *metaData.ParentSessionID
			result.Session.RelationshipType = parser.RelContinuation
		}
	}

	// Vibe 2 stores subagents under <parent_session>/agents/<subagent>/.
	// Mark them as subagents and resolve the parent ID (plus fallback cwd/project)
	// from the enclosing session directory when meta.json omits them.
	if filepath.Base(filepath.Dir(dir)) == "agents" {
		parentDir := filepath.Dir(filepath.Dir(dir))
		parentMeta, parentErr := parseVibeMetadata(filepath.Join(parentDir, "meta.json"))
		if result.Session.ParentSessionID == "" {
			var parentID string
			if parentErr == nil && parentMeta.SessionID != "" {
				parentID = parentMeta.SessionID
			} else if idMeta, err := parseVibeIdentityMetadata(filepath.Join(parentDir, "meta.json")); err == nil && idMeta.SessionID != "" {
				parentID = idMeta.SessionID
			} else {
				parentID = filepath.Base(parentDir)
			}
			if parentID != "" && "vibe:"+parentID != result.Session.ID {
				result.Session.ParentSessionID = "vibe:" + parentID
			}
		}
		if result.Session.ParentSessionID != "" {
			result.Session.RelationshipType = parser.RelSubagent
		}
		if result.Session.Cwd == "" && parentErr == nil && parentMeta.WorkingDir != "" {
			result.Session.Cwd = parentMeta.WorkingDir
			if p := parser.ExtractProjectFromCwdWithBranchContext(
				ctx, parentMeta.WorkingDir, parentMeta.GitBranch,
			); p != "" {
				result.Session.Project = p
			}
		}
	}

	return sessionModel, sessionStats, hasMetaData, nil
}

func setVibeMessageMetadata(result *parser.ParseResult) {
	result.Session.MessageCount = len(result.Messages)
	for _, msg := range result.Messages {
		if msg.Role == parser.RoleUser && !msg.IsSystem && len(msg.ToolResults) == 0 {
			result.Session.UserMessageCount++
			if result.Session.FirstMessage == "" && msg.Content != "" {
				result.Session.FirstMessage = msg.Content
			}
		}
	}
}

// parseVibeMetadata parses the meta.json file for session-level metadata
func parseVibeMetadata(path string) (VibeSessionMetadata, error) {
	var meta VibeSessionMetadata
	data, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, err
	}

	// Extract working directory from environment if not at top level
	if meta.WorkingDir == "" && meta.Environment.WorkingDirectory != "" {
		meta.WorkingDir = meta.Environment.WorkingDirectory
	}

	// Vibe records the model under config.active_model rather than a
	// top-level "model" field, so fall back to it. Without this the
	// session has no model and no usage event is emitted.
	if meta.Model == "" && meta.Config.ActiveModel != "" {
		meta.Model = meta.Config.ActiveModel
	}

	return meta, nil
}

type vibeIdentityMetadata struct {
	SessionID   string `json:"session_id"`
	WorkingDir  string `json:"working_dir,omitempty"`
	GitBranch   string `json:"git_branch,omitempty"`
	Environment struct {
		WorkingDirectory string `json:"working_directory,omitempty"`
	} `json:"environment,omitempty"`
}

// parseVibeIdentityMetadata extracts the canonical id and repository-bearing
// fields with a minimal tolerant struct. A malformed optional field (for
// example a timestamp) can fail the full metadata parse without invalidating
// these independent strings. Corrupt JSON still returns an error so sync leaves
// the existing row untouched and retries the source later.
func parseVibeIdentityMetadata(path string) (vibeIdentityMetadata, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return vibeIdentityMetadata{}, err
	}
	var meta vibeIdentityMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return vibeIdentityMetadata{}, err
	}
	if meta.WorkingDir == "" {
		meta.WorkingDir = meta.Environment.WorkingDirectory
	}
	return meta, nil
}

// convertVibeMessage converts a VibeMessage to a ParsedMessage
func convertVibeMessage(vibeMsg VibeMessage, ordinal int, defaultModel string) (parser.ParsedMessage, []parser.ParsedToolCall) {
	msg := parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          parser.RoleType(vibeMsg.Role),
		Content:       vibeMsg.Content,
		ContentLength: len(vibeMsg.Content),
		Model:         vibeMsg.Model,
		SourceUUID:    vibeMsg.MessageID,
	}

	// Use default model if message doesn't have one
	if msg.Model == "" && defaultModel != "" {
		msg.Model = defaultModel
	}

	// Handle reasoning content as thinking
	if vibeMsg.ReasoningContent != "" {
		msg.ThinkingText = vibeMsg.ReasoningContent
		msg.HasThinking = true
	}

	// Handle system messages. Injected records carry system context (often
	// under a user role), so mark them system too; they are then excluded from
	// first-message and user-message-count derivation.
	if vibeMsg.Role == "system" || vibeMsg.Injected {
		msg.IsSystem = true
	}

	var toolCalls []parser.ParsedToolCall

	// Convert tool calls
	for _, tc := range vibeMsg.ToolCalls {
		toolCall := parser.ParsedToolCall{
			ToolUseID: tc.ID,
			ToolName:  tc.Function.Name,
			Category:  vibeToolCategory(tc.Function.Name),
			InputJSON: vibeToolArguments(tc.Function.Arguments),
		}
		toolCalls = append(toolCalls, toolCall)
	}

	if len(toolCalls) > 0 {
		msg.HasToolUse = true
		msg.ToolCalls = toolCalls
	}

	return msg, toolCalls
}

func vibeToolCategory(name string) string {
	name = strings.TrimPrefix(name, "file_system.")
	if name == "search_replace" {
		return "Edit"
	}
	return parser.NormalizeToolCategory(name)
}

// vibeToolArguments normalizes a tool call's arguments to a raw JSON object.
// Vibe (like the OpenAI/Mistral wire format) may encode arguments either as a
// nested JSON object or as a JSON-encoded string; the latter is unwrapped so
// InputJSON is always the underlying object.
func vibeToolArguments(args jsontext.Value) string {
	if len(args) > 0 && args[0] == '"' {
		var s string
		if err := json.Unmarshal(args, &s); err == nil {
			return s
		}
	}
	return string(args)
}

// parseVibeSession parses a Vibe session at path and returns the session, messages,
// and usage events in the shape the provider consumes: (*ParsedSession,
// []ParsedMessage, []ParsedUsageEvent, error). It stats the file to build
// FileInfo and optionally overrides the project and machine.
func parseVibeSession(ctx context.Context, path, project, machine string) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	fileInfo := parser.FileInfo{
		Path:  path,
		Size:  info.Size(),
		Mtime: info.ModTime().UnixNano(),
	}

	var result parser.ParseResult
	if vibeIsUnifiedAnchor(path) {
		result, err = parseVibeUnifiedResultFile(ctx, path, fileInfo)
	} else {
		result, err = parseVibeResultFile(ctx, path, fileInfo)
	}
	if err != nil {
		return nil, nil, nil, err
	}

	// Override project if provided
	if project != "" {
		result.Session.Project = project
	}

	// Override machine if provided
	if machine != "" {
		result.Session.Machine = machine
	}

	return &result.Session, result.Messages, result.UsageEvents, nil
}

// vibeUsageEvents creates usage events from Vibe session stats.
// Vibe stores aggregate token usage in meta.json stats, so we emit a single
// session-level usage event similar to Hermes.
func vibeUsageEvents(
	stats VibeStats, model, sessionID string, startedAt, endedAt time.Time,
) []parser.ParsedUsageEvent {
	if stats.SessionPromptTokens == 0 && stats.SessionCompletionTokens == 0 &&
		stats.ContextTokens == 0 && stats.SessionTotalLLMTokens == 0 {
		return nil
	}

	// Use SessionPromptTokens for input tokens and SessionCompletionTokens for output tokens.
	// SessionTotalLLMTokens appears to be the sum of input + output tokens,
	// so we don't use it as a direct source but it can serve as validation.
	//
	// SessionCachedTokens is the provider cache-hit (read) count, reported as a
	// subset of SessionPromptTokens (OpenAI/Mistral wire shape). Split it out
	// so cache reads are priced at the discounted cache-read rate and not
	// double-counted against the full input rate.
	cacheReadTokens := max(stats.SessionCachedTokens, 0)
	inputTokens := max(stats.SessionPromptTokens-cacheReadTokens, 0)
	outputTokens := stats.SessionCompletionTokens

	return []parser.ParsedUsageEvent{{
		SessionID:    sessionID,
		Source:       "session",
		Model:        model,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		// Vibe doesn't currently expose cache-creation breakdown
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     cacheReadTokens,
		ReasoningTokens:          0,
		// Vibe doesn't currently expose cost information
		Cost:       nil,
		CostStatus: "",
		CostSource: "",
		OccurredAt: vibeTimeString(endedAt, startedAt),
		DedupKey:   "session:" + sessionID,
	}}
}

// vibeTimeString returns the RFC3339Nano formatted string for primary time,
// falling back to fallback if primary is zero.
func vibeTimeString(primary, fallback time.Time) string {
	if !primary.IsZero() {
		return primary.Format(time.RFC3339Nano)
	}
	if !fallback.IsZero() {
		return fallback.Format(time.RFC3339Nano)
	}
	return ""
}
