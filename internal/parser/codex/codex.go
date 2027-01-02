package codex

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/stringutil"
)

// Codex JSONL entry types.
const (
	codexTypeSessionMeta  = "session_meta"
	codexTypeResponseItem = "response_item"

	codexTypeEventMsg         = "event_msg"
	codexTypeHistoryMutation  = "history_mutation"
	codexTypeTokenUsageRecord = "token_usage_record"
	codexTypeCompacted        = "compacted"
	codexOriginatorExec       = "codex_exec"
)

var errTraeXHistoryMutationUnsupported = errors.New("invalid TraeX history_mutation")

const codexGoalContextSourceAttr = `source="goal"`

var codexGoalContextSourceAttrRe = regexp.MustCompile(`(?:^|\s)` +
	regexp.QuoteMeta(codexGoalContextSourceAttr) + `(?:\s|/|$)`)

var codexSessionIndexCache = struct {
	mu      sync.Mutex
	entries map[string]codexSessionIndexEntry
}{
	entries: make(map[string]codexSessionIndexEntry),
}

type codexSessionIndexEntry struct {
	mtime          int64
	size           int64
	changeTime     int64
	changeTimeOkay bool
	titles         map[string]string
}

// codexSessionBuilder accumulates state while scanning a Codex
// JSONL session file line by line.
type codexSessionBuilder struct {
	sourceLine         int
	sourceTurnID       string
	sourceInTurn       bool
	sourceTurnContexts []string
	// sourceTimestamp is the envelope timestamp of the line being processed.
	sourceTimestamp time.Time
	parser.CodexCursorState
	agent       parser.AgentType
	incremental bool
	// sink receives every normalized operation; the collecting
	// implementation keeps the slice-based behavior, the streaming one
	// batches into a scratch store.
	sink               CodexSessionSink
	resolveParentTurns codexParentTurnResolver
	parentHistory      codexParentHistory
	usageHistory       codexParentHistory
	usageThread        string
	inheritedUsage     *parser.ParsedMessage
	historyEndByte     int64
	historyEndOrdinal  int
	firstMessage       string
	previewOrdinal     int
	turnStarts         []int

	startedAt                   time.Time
	endedAt                     time.Time
	sessionID                   string
	startCwd                    string
	startCwdSeen                bool
	parentSessionID             string
	relationshipType            parser.RelationshipType
	historyBase                 string
	metaSessionID               string
	forkedFromID                string
	forkBaseInherited           bool
	forkBaseOwn                 bool
	sessionKind                 string
	project                     string
	gitBranch                   string
	gitRemote                   string
	callNames                   map[string]string
	failedCommands              map[string]bool
	storedCommand               func(string) (*parser.ParsedToolCallPosition, bool, error)
	earlierUsageTarget          func(int) (*int, error)
	consumedUsageOrdinal        *int
	launchedCalls               map[string]*codexLaunchCall
	launchedRuns                []string
	agentSpawnCalls             map[string]string
	agentWaitCalls              map[string]string
	pendingAgentEvents          map[string][]codexPendingEvent
	unattachedTokenUsage        bool
	skillNeedsPrompt            bool
	promptIndex                 int // One-based index in this parse; zero if the prompt precedes the offset.
	committedUsageTarget        *int
	committedReasoningTarget    *int
	committedUsageExact         bool
	committedUsageBlockedByUser bool
	messageUsageUpdates         []parser.ParsedMessageTokenUsageUpdate
	checkpointUnsafe            bool
	// Calls beyond the persisted cursor's capacity remain parse-local until
	// enough results arrive to fit the bounded checkpoint again.
	overflowPendingCalls map[string]parser.CodexPendingToolCall
}

type codexParentTurnResolver func(parentID string, counts bool) (codexParentHistory, bool)

type codexToolCallRef struct {
	messageIndex int
	callIndex    int
}

type codexPendingEvent struct {
	origin    parser.CodexMessageOrigin
	agentID   string
	source    string
	status    string
	text      string
	timestamp time.Time
	ordinal   int
}

func newCodexSessionBuilder(
	agent parser.AgentType,
	_ bool,
	resolveParentTurns codexParentTurnResolver,
	sink CodexSessionSink,
) *codexSessionBuilder {
	return &codexSessionBuilder{
		agent:              agent,
		sink:               sink,
		resolveParentTurns: resolveParentTurns,
		project:            "unknown",
		callNames:          make(map[string]string),
		failedCommands:     make(map[string]bool),
		agentSpawnCalls:    make(map[string]string),
		agentWaitCalls:     make(map[string]string),
		pendingAgentEvents: make(map[string][]codexPendingEvent),
	}
}

func (b *codexSessionBuilder) armForkGate(payload gjson.Result) {
	parentID := strings.TrimSpace(payload.Get("forked_from_id").Str)
	if parentID == "" {
		parentID = parser.CodexSubagentParentThreadID(payload)
	}
	resolved := false
	if parentID != "" && b.resolveParentTurns != nil {
		b.parentHistory, resolved = b.resolveParentTurns(parentID, b.historyBase != "")
	}
	b.ForkGate.ArmFromMeta(payload, resolved)
	b.resolveForkUsageHistory()
}

func (b *codexSessionBuilder) suppresses(
	lineType string,
	payload gjson.Result,
) bool {
	if b.ForkGate.Active && b.parentHistory.turnIDs == nil &&
		b.resolveParentTurns != nil {
		b.parentHistory, _ = b.resolveParentTurns(b.ForkGate.ParentSessionID, b.historyBase != "")
		b.resolveForkUsageHistory()
	}
	wasActive := b.ForkGate.Active
	suppressed := b.ForkGate.Suppresses(lineType, payload, b.parentHistory.turnIDs)
	if wasActive && !b.ForkGate.Active {
		b.ClearUsageDedupKeys()
	}
	return suppressed
}

func (b *codexSessionBuilder) incrementalSeed() codexIncrementalSeed {
	return codexIncrementalSeed{
		CodexCursorState:     b.CodexCursorState,
		overflowPendingCalls: b.overflowPendingCalls,
	}
}

func (b *codexSessionBuilder) toolCallPosition(id string) (*parser.ParsedToolCallPosition, bool) {
	if pending, ok := b.overflowPendingCalls[id]; ok {
		if !pending.PositionKnown {
			return nil, false
		}
		return &parser.ParsedToolCallPosition{
			MessageOrdinal: pending.MessageOrdinal,
			CallIndex:      pending.CallIndex,
		}, true
	}
	return b.ToolCallPosition(id)
}

func (b *codexSessionBuilder) rememberToolCall(
	id, name string, position *parser.ParsedToolCallPosition,
) bool {
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" || name == "" {
		return false
	}
	b.forgetToolCall(id)
	if b.RememberToolCall(id, name, position) {
		return true
	}
	if b.overflowPendingCalls == nil {
		b.overflowPendingCalls = make(map[string]parser.CodexPendingToolCall)
	}
	pending := parser.CodexPendingToolCall{ID: id, Name: name}
	if position != nil {
		pending.MessageOrdinal = position.MessageOrdinal
		pending.CallIndex = position.CallIndex
		pending.PositionKnown = true
	}
	b.overflowPendingCalls[id] = pending
	return true
}

func (b *codexSessionBuilder) forgetToolCall(id string) {
	b.ForgetToolCall(id)
	delete(b.overflowPendingCalls, id)
	for key, pending := range b.overflowPendingCalls {
		if int(b.PendingCallCount) == len(b.PendingCalls) {
			break
		}
		b.PendingCalls[b.PendingCallCount] = pending
		b.PendingCallCount++
		delete(b.overflowPendingCalls, key)
	}
	b.PendingCallsOverflow = len(b.overflowPendingCalls) > 0
}

func (b *codexSessionBuilder) refreshPendingCallPositions() {
	positionsByID := make(map[string][]parser.ParsedToolCallPosition)
	for _, msg := range b.sink.Messages() {
		for callIndex, call := range msg.ToolCalls {
			if call.ToolUseID == "" {
				continue
			}
			positionsByID[call.ToolUseID] = append(
				positionsByID[call.ToolUseID],
				parser.ParsedToolCallPosition{
					MessageOrdinal: msg.Ordinal,
					CallIndex:      callIndex,
				},
			)
		}
	}

	pendingByID := make(map[string][]int)
	for i := range int(b.PendingCallCount) {
		b.PendingCalls[i].PositionKnown = false
		pendingByID[b.PendingCalls[i].ID] = append(
			pendingByID[b.PendingCalls[i].ID], i,
		)
	}
	for id, pendingIndexes := range pendingByID {
		positions, ok := positionsByID[id]
		if !ok || len(positions) < len(pendingIndexes) {
			b.checkpointUnsafe = true
			return
		}
		positions = positions[len(positions)-len(pendingIndexes):]
		for i, pendingIndex := range pendingIndexes {
			b.PendingCalls[pendingIndex].MessageOrdinal = positions[i].MessageOrdinal
			b.PendingCalls[pendingIndex].CallIndex = positions[i].CallIndex
			b.PendingCalls[pendingIndex].PositionKnown = true
		}
	}
}

// processLine handles a single non-empty, valid JSON line.
func (b *codexSessionBuilder) processLine(ctx context.Context,
	line string,
) (skip bool, err error) {
	b.sourceLine++
	lineType := gjson.Get(line, "type").Str
	// A token_usage_record is commonly followed by response_item and
	// item_completed lines before Codex emits the mirrored token_count, so the
	// record stays pending across those lines. The next non-repeat token_count
	// resolves it, and a new turn expires it.
	if lineType == parser.CodexTypeTurnContext {
		b.ExpireUsageRecordAtTurn()
	}
	if lineType == parser.CodexTypeTurnContext {
		b.sourceTurnID = strings.Clone(gjson.Get(line, "payload.turn_id").Str)
		b.sourceTurnContexts = append(b.sourceTurnContexts, b.sourceTurnID)
		b.sourceInTurn = true
	}
	tsStr := gjson.Get(line, "timestamp").Str
	ts := parser.ParseTimestamp(tsStr)
	b.sourceTimestamp = ts
	if ts.IsZero() {
		if tsStr != "" {
			parser.LogParseError(tsStr)
		}
	} else {
		if b.startedAt.IsZero() {
			b.startedAt = ts
		}
		b.endedAt = ts
	}

	payload := gjson.Get(line, "payload")

	switch gjson.Get(line, "type").Str {
	case codexTypeSessionMeta:
		if b.ForkGate.SuppressesSessionMeta(payload) {
			// A forked rollout replays the parent's session_meta
			// too — the fork's own meta came first and wins.
			return false, nil
		}
		return b.handleSessionMeta(ctx, payload, ts), nil
	case parser.CodexTypeTurnContext:
		if b.suppresses(parser.CodexTypeTurnContext, payload) {
			return false, nil
		}
		b.ImportedTurn = false
		b.Model = strings.Clone(payload.Get("model").Str)
		b.ReasoningEffort = strings.Clone(payload.Get("effort").Str)
	case codexTypeResponseItem:
		if b.suppresses(codexTypeResponseItem, payload) {
			return false, nil
		}
		b.handleResponseItem(ctx, payload, ts)
	case codexTypeEventMsg:
		if payload.Get("type").Str == "thread_settings_applied" {
			b.applyThreadSettings(payload)
			return false, nil
		}
		if b.suppresses(codexTypeEventMsg, payload) {
			if payload.Get("type").Str == "token_count" {
				b.observeTokenCountPayload(payload)
			}
			return false, nil
		}
		if payload.Get("type").Str == "item_completed" {
			if item := payload.Get("item"); item.Get("type").Str == "CommandExecution" {
				return false, b.recordCommandExit(ctx, item)
			}
		}
		b.handleEventMsg(ctx, payload)
	case codexTypeHistoryMutation:
		return false, b.handleHistoryMutation(ctx, payload, ts)
	case codexTypeTokenUsageRecord:
		if b.suppresses(codexTypeTokenUsageRecord, payload) {
			b.observeTokenUsageRecordPayload(payload)
			return false, nil
		}
		b.handleTokenUsageRecord(payload)
	case codexTypeCompacted:
		if b.suppresses(codexTypeCompacted, payload) {
			b.ObserveCompacted(payload.Get("compaction_response_id").Str)
			return false, nil
		}
		b.handleCompacted(payload, ts)
	}
	return false, nil
}

// handleCompacted records a compaction as a system boundary carrying the
// summary Codex keeps in place of the earlier history. Remote compaction
// writes no summary; its boundary stays empty, because the divider already
// labels every compaction. The record's
// replacement_history repeats messages already in the transcript and is not
// replayed. The boundary is never a usage target: the compaction call's usage
// belongs to the response that produced it.
func (b *codexSessionBuilder) handleCompacted(payload gjson.Result, ts time.Time) {
	b.ObserveCompacted(payload.Get("compaction_response_id").Str)
	// A copy keeps the stored row from holding the whole line, which carries
	// replacement_history, in memory.
	content := strings.Clone(strings.TrimSpace(payload.Get("message").Str))
	b.sink.AppendMessage(parser.ParsedMessage{
		CodexOrigin:       parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		Role:              parser.RoleAssistant,
		Content:           content,
		Timestamp:         ts,
		IsSystem:          true,
		ContentLength:     len(content),
		SourceType:        "system",
		SourceSubtype:     "compact_boundary",
		IsCompactBoundary: true,
	})
}

// codexAcceptSessionMetaID keeps the first nonempty ID as the file's owner.
// Repeated metadata for that owner can still update the session.
func codexAcceptSessionMetaID(sessionID *string, id string) bool {
	if *sessionID != "" && id != *sessionID {
		return false
	}
	*sessionID = id
	return true
}

func (b *codexSessionBuilder) handleSessionMeta(
	ctx context.Context, payload gjson.Result, envelopeTS time.Time,
) (skip bool) {
	// Legacy forks copy foreign metadata without explicit lineage fields.
	if !codexAcceptSessionMetaID(&b.sessionID, strings.Clone(payload.Get("id").Str)) {
		return false
	}
	if !b.startCwdSeen {
		b.startCwd = strings.Clone(payload.Get("cwd").Str)
		b.startCwdSeen = true
	}
	b.metaSessionID = strings.Clone(payload.Get("session_id").Str)
	b.historyBase = strings.Clone(strings.TrimSpace(payload.Get("history_base.thread_id").Str))
	b.historyEndByte = payload.Get("history_base.end_byte_offset").Int()
	b.historyEndOrdinal = int(payload.Get("history_base.end_ordinal_exclusive").Int())
	b.forkedFromID = strings.Clone(strings.TrimSpace(payload.Get("forked_from_id").Str))
	b.forkBaseInherited = codexForkBaseInherited(payload, b.historyBase, b.forkedFromID)
	b.forkBaseOwn = codexForkBaseOwn(payload, b.sessionID, b.historyBase, b.forkedFromID)
	b.AgentPath = strings.Clone(strings.TrimSpace(payload.Get("agent_path").Str))
	if b.AgentPath == "" {
		b.AgentPath = strings.Clone(strings.TrimSpace(
			payload.Get("source.subagent.thread_spawn.agent_path").Str,
		))
	}
	b.parentSessionID = parser.CodexSubagentParentThreadID(payload)
	b.IsSubagent = parser.CodexIsSubagent(payload)
	if b.parentSessionID != "" {
		b.parentSessionID = codexSubagentSessionID(b.parentSessionID)
		b.relationshipType = parser.RelSubagent
	} else if b.forkedFromID != "" {
		// An ordinary fork names the thread it was forked from. Revert pages
		// replace this with their continuation parent after parsing.
		b.parentSessionID = codexSubagentSessionID(b.forkedFromID)
		b.relationshipType = parser.RelFork
	}
	if payload.Get("originator").Str == codexOriginatorExec && b.sessionKind != parser.SessionKindRoborev {
		b.sessionKind = parser.SessionKindNonInteractive
	}
	if payload.Get("thread_source").Str == parser.SessionKindRoborev {
		b.sessionKind = parser.SessionKindRoborev
	}

	if cwd := payload.Get("cwd").Str; cwd != "" {
		b.Cwd = strings.Clone(cwd)
		branch := strings.Clone(payload.Get("git.branch").Str)
		b.gitBranch = branch
		// Codex replays omit git to keep the previous repository; only a
		// git object replaces the recorded URL.
		if git := payload.Get("git"); git.Exists() {
			b.gitRemote = strings.Clone(export.SanitizeGitRemoteForStorage(git.Get("repository_url").Str))
		}
		if proj := parser.ExtractProjectFromCwdWithBranchContext(
			ctx, b.Cwd, branch,
		); proj != "" {
			b.project = proj
		} else {
			b.project = "unknown"
		}
	}

	b.armForkGate(payload)

	return false
}

func (b *codexSessionBuilder) handleResponseItem(ctx context.Context,
	payload gjson.Result, ts time.Time,
) {
	switch payload.Get("type").Str {
	case "function_call", "custom_tool_call", "web_search_call", "local_shell_call", "tool_search_call":
		b.handleFunctionCall(ctx, payload, ts)
		return
	case "function_call_output", "custom_tool_call_output":
		b.handleFunctionCallOutput(ctx, payload, ts)
		return
	case "agent_message":
		b.turnStarts = append(b.turnStarts, b.sink.NextOrdinal())
		b.handleAgentMessage(payload, ts)
		return
	case "image_generation_call":
		b.handleImageGenerationCall(ctx, payload, ts)
		return
	case "reasoning":
		b.handleReasoning(payload, ts)
		return
	}

	var msgRole parser.RoleType
	switch payload.Get("role").Str {
	case "user":
		msgRole = parser.RoleUser
	case "assistant":
		msgRole = parser.RoleAssistant
	default:
		return
	}

	textBlocks := extractCodexTextBlocks(payload)
	if msgRole == parser.RoleUser && !isCodexContextualUserMessage(payload) {
		b.turnStarts = append(b.turnStarts, b.sink.NextOrdinal())
	}
	content := strings.Join(textBlocks, "\n")
	if msgRole == parser.RoleUser && (isCodexInjectedImage(payload) || b.handleSubagentNotification(ctx, content, ts)) {
		return
	}

	var images parser.PromptImages
	var skills []parser.SkillInvocation
	if msgRole == parser.RoleUser {
		images = codexPromptImages(payload)
		if isCodexTurnAbortedMessage(content) {
			b.markFirstUserReplayPossible()
		}
		content, skills = b.preprocessCodexUserTextBlocks(ctx, textBlocks)
		if len(skills) != 0 && content == "" && images.Empty() {
			// Codex normally sends expansions just after the visible prompt.
			if prompt := b.skillPrompt(); prompt != nil {
				for _, skill := range skills {
					if !hasCodexDirectSkill(prompt, skill.SkillName) {
						prompt.DirectSkills = append(prompt.DirectSkills, skill)
					}
				}
			}
			return
		}
	}
	if strings.TrimSpace(content) == "" {
		if images.Empty() {
			return
		}
		content = ""
	}

	msg := parser.ParsedMessage{
		CodexOrigin:   parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		CodexImported: b.ImportedTurn,
		Role:          msgRole,
		Content:       content,
		DialogueText:  new(content),
		Timestamp:     ts,
		ContentLength: len(content),
		Model:         b.Model,
	}
	images.AppendTo(&msg)
	var shellRecord string
	if msgRole == parser.RoleUser {
		_, msg.IsSystem = parser.WrappedText(content, "user_action")
		if command, ok := parser.CodexShellPrompt(content); ok {
			shellRecord = content
			content = command
			msg.Content = content
			msg.ContentLength = len(msg.Content)
			msg.DialogueText = new(msg.Content)
			msg.SourceSubtype = parser.SourceSubtypeLocalCommand
		}
		if !msg.IsSystem {
			if b.ObserveUserPrompt(msg.Content) {
				// Codex can re-emit the initial prompt verbatim after a
				// turn_aborted continuation signal. Drop only that positively
				// identified replay; otherwise an identical second prompt is
				// real transcript content. The digest covers the full content,
				// not the truncated first-message preview.
				return
			}
			b.observeFirstMessage(content)
			msg.DirectSkills = skills
		}
		b.committedUsageTarget = nil
		b.committedReasoningTarget = nil
		b.committedUsageBlockedByUser = true
	}

	if msgRole == parser.RoleUser && parser.IsHarnessMessage(content) {
		msg.SourceSubtype = parser.SourceSubtypeHarnessMessage
	}
	if msgRole == parser.RoleAssistant {
		msg.ReasoningEffort = b.ReasoningEffort
		msg.ProviderID = b.ServiceTierProviderID
	}
	b.sink.AppendMessage(msg)
	if msgRole == parser.RoleUser && !msg.IsSystem {
		b.promptIndex = len(b.sink.Messages())
	}
	if shellRecord != "" {
		output := parser.AttachedText(msg, shellRecord)
		output.CodexOrigin, output.CodexImported = msg.CodexOrigin, msg.CodexImported
		b.sink.AppendMessage(output)
	}
}

func isCodexInjectedImage(payload gjson.Result) bool {
	content := payload.Get("content")
	return !content.Get(`#(type=="input_text")`).Exists() && content.Get(`#(type=="input_image")`).Exists() && !content.Get(`#(type=="input_image")#|#(detail==~*)`).Exists()
}

func (b *codexSessionBuilder) handleAgentMessage(
	payload gjson.Result, ts time.Time,
) {
	content := extractCodexInboundAgentMessage(payload, b.AgentPath)
	if strings.TrimSpace(content) == "" {
		return
	}
	if b.ObserveUserPrompt(content) {
		return
	}
	b.observeFirstMessage(content)
	b.committedUsageTarget = nil
	b.committedReasoningTarget = nil
	b.committedUsageBlockedByUser = true
	msg := parser.ParsedMessage{
		CodexOrigin:   parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		CodexImported: b.ImportedTurn,
		Role:          parser.RoleUser,
		Content:       content,
		DialogueText:  new(content),
		Timestamp:     ts,
		ContentLength: len(content),
		Model:         b.Model,
	}
	if parser.IsHarnessMessage(content) {
		msg.SourceSubtype = parser.SourceSubtypeHarnessMessage
	}
	b.sink.AppendMessage(msg)
	b.promptIndex = len(b.sink.Messages())
}

// CodexPreviewText derives a title from the stored transcript.
func CodexPreviewText(content string, imported bool) string {
	content, _ = parser.SplitUserImageLines(content)
	return codexPreviewText(content, imported)
}

func codexPreviewText(content string, imported bool) string {
	if !imported {
		return content
	}
	rest := parser.TrimClaudeSystemMessagePrefix(content)
	for {
		end, ok := parser.CodexControlWrapperEnd(rest)
		if !ok {
			rest = strings.TrimSpace(rest)
			for _, tag := range parser.CodexControlWrappers {
				if strings.HasPrefix(rest, "<"+tag+">") {
					return rest
				}
			}
			if parser.IsClaudeSystemMessage(rest) {
				return ""
			}
			return rest
		}
		rest = parser.TrimClaudeSystemMessagePrefix(rest[end:])
	}
}

func (b *codexSessionBuilder) observeFirstMessage(content string) {
	if b.firstMessage != "" {
		return
	}
	preview := codexPreviewText(content, b.ImportedTurn)
	if preview != "" {
		b.previewOrdinal = b.sink.NextOrdinal()
		b.firstMessage = parser.Truncate(strings.ReplaceAll(preview, "\n", " "), 300)
	}
}

// Codex checks each input fragment before any transcript filtering.
func isCodexContextualUserMessage(payload gjson.Result) bool {
	for _, part := range payload.Get("content").Array() {
		if part.Get("type").Str == "input_text" && isCodexContextualFragment(strings.TrimSpace(part.Get("text").Str)) {
			return true
		}
	}
	return false
}

var codexInternalContext = regexp.MustCompile(`^<codex_internal_context source="[a-z][a-z0-9_]*">`)

func isCodexContextualFragment(text string) bool {
	if strings.HasPrefix(text, "Warning: The maximum number of unified exec processes you can keep open is") ||
		strings.HasPrefix(text, "Warning: Your account was flagged for potentially high-risk cyber activity") ||
		strings.HasPrefix(text, "Warning: apply_patch was requested via ") && strings.HasSuffix(text, "Use the apply_patch tool instead of exec_command.") {
		return true
	}
	if strings.HasPrefix(text, "<hook_prompt") {
		var hook struct {
			XMLName xml.Name `xml:"hook_prompt"`
			RunID   string   `xml:"hook_run_id,attr"`
		}
		return strings.HasSuffix(text, "</hook_prompt>") && xml.Unmarshal([]byte(text), &hook) == nil && strings.TrimSpace(hook.RunID) != ""
	}
	if rest, ok := strings.CutPrefix(text, "<external_"); ok {
		key, body, found := strings.Cut(rest, ">")
		return found && strings.HasSuffix(body, "</external_"+key+">")
	}
	if codexInternalContext.MatchString(text) && strings.HasSuffix(text, "</codex_internal_context>") ||
		strings.HasPrefix(text, "<goal_context>") && strings.HasSuffix(text, "</goal_context>") {
		return true
	}
	for _, pair := range [][2]string{
		{"# AGENTS.md instructions", "</INSTRUCTIONS>"},
		{"<environment_context>", "</environment_context>"},
		{"<agent_message_board_notification>", "</agent_message_board_notification>"},
		{"<skill>", "</skill>"},
		{"<user_shell_command>", "</user_shell_command>"},
		{"<turn_aborted>", "</turn_aborted>"},
		{"<subagent_notification>", "</subagent_notification>"},
		{"<recommended_plugins>", "</recommended_plugins>"},
	} {
		start, end := pair[0], pair[1]
		if len(text) >= max(len(start), len(end)) && strings.EqualFold(text[:len(start)], start) && strings.EqualFold(text[len(text)-len(end):], end) {
			return true
		}
	}
	return false
}

// handleReasoning keeps a reasoning item's readable text as a thinking row.
// Codex writes the summary under summary[].text and, for models that expose
// it, raw reasoning under content[].text; the summary wins, as in Codex Cloud.
// Encrypted reasoning with no readable text adds no row.
func (b *codexSessionBuilder) handleReasoning(payload gjson.Result, ts time.Time) {
	thinking := codexReasoningText(payload.Get("summary"))
	if thinking == "" {
		thinking = codexReasoningText(payload.Get("content"))
	}
	if thinking == "" {
		return
	}
	content := "[Thinking]\n" + thinking + "\n[/Thinking]"
	b.sink.AppendMessage(parser.ParsedMessage{
		CodexOrigin:     parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		Role:            parser.RoleAssistant,
		Content:         content,
		DialogueText:    new(""),
		ThinkingText:    thinking,
		HasThinking:     true,
		Timestamp:       ts,
		ContentLength:   len(content),
		Model:           b.Model,
		ReasoningEffort: b.ReasoningEffort,
		ProviderID:      b.ServiceTierProviderID,
	})
}

// codexReasoningText joins the nonblank text parts of a reasoning summary or
// content array with blank lines, the thinking-block boundary used elsewhere.
func codexReasoningText(parts gjson.Result) string {
	var texts []string
	for _, part := range parts.Array() {
		if text := strings.TrimSpace(part.Get("text").Str); text != "" {
			texts = append(texts, text)
		}
	}
	// Join returns a lone part as is; the copy keeps the row from holding
	// the whole line, encrypted reasoning included, in memory.
	return strings.Clone(strings.Join(texts, "\n\n"))
}

func (b *codexSessionBuilder) applyThreadSettings(payload gjson.Result) {
	b.ServiceTierProviderID = ""
	if payload.Get("thread_settings.model_provider_id").Str == "openai" && payload.Get("thread_settings.service_tier").Str == "priority" {
		b.ServiceTierProviderID = pricing.OpenAIPriorityProviderID
	}
}

func (b *codexSessionBuilder) handleEventMsg(ctx context.Context, payload gjson.Result) {
	eventType := payload.Get("type").Str
	switch eventType {
	case "thread_rolled_back":
		n, err := strconv.Atoi(payload.Get("num_turns").Raw)
		if err != nil || n <= 0 || len(b.turnStarts) == 0 {
			return
		}
		if err := b.flushPendingAgentResultsContext(ctx); err != nil {
			return
		}
		cut := max(0, len(b.turnStarts)-n)
		start := b.turnStarts[cut]
		b.turnStarts = b.turnStarts[:cut]
		b.sink.WithdrawFrom(start)
		if b.previewOrdinal >= start {
			b.firstMessage = ""
			b.FirstUserSeen = false
			b.SawUserTurnAfterFirst = false
			b.MayReplayFirstUserPrompt = false
		}
	case "task_started", "task_complete", "turn_aborted":
		b.ImportedTurn = eventType == "task_started" && strings.HasPrefix(payload.Get("turn_id").Str, "external-import-turn-")
		b.ObserveTaskEvent(eventType)
		// The paired <turn_aborted> message is synthetic. Only the event
		// tells us whether the user interrupted the turn.
		if eventType == "turn_aborted" && !b.IsSubagent && payload.Get("reason").Str == "interrupted" && !payload.Get("error").Exists() {
			const content = "[Request interrupted by user]"
			b.sink.AppendMessage(parser.ParsedMessage{
				CodexOrigin:   parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
				Role:          parser.RoleSystem,
				Content:       content,
				ContentLength: len(content),
				Timestamp:     b.sourceTimestamp,
				IsSystem:      true,
				SourceType:    "system",
				SourceSubtype: parser.SourceSubtypeInterrupted,
			})
		}
	case "token_count":
		b.handleTokenCountEvent(payload)
	case "patch_apply_end", "item_completed":
		b.handleCompletedPatch(ctx, payload)
	case "collab_agent_spawn_end":
		b.handleCollabAgentSpawnEnd(payload)
	case "sub_agent_activity":
		b.handleSubagentActivity(payload)
	}
}

func (b *codexSessionBuilder) recordCommandExit(ctx context.Context, item gjson.Result) error {
	id, code := item.Get("id").Str, item.Get("exit_code")
	if id == "" || code.Type != gjson.Number || code.Int() == 0 || b.failedCommands[id] {
		return nil
	}
	// The cursor holds pending calls only. Look up just this ID before
	// synthesizing a nested command or counting a replay as another error.
	if b.incremental {
		if b.storedCommand == nil {
			return parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "command failure")
		}
		pos, failed, err := b.storedCommand(id)
		if err != nil {
			return err
		}
		if failed {
			b.failedCommands[strings.Clone(id)] = true
			return nil
		}
		if pos != nil && b.toolCallNameForOutput(id) == "" {
			b.rememberToolCall(strings.Clone(id), "exec_command", pos)
		}
	}
	id = strings.Clone(id)
	b.failedCommands[id] = true
	ev := parser.ParsedToolResultEvent{
		ToolUseID: id, Source: "item_completed", Status: "errored", Timestamp: b.sourceTimestamp,
	}
	if b.toolCallNameForOutput(id) == "" {
		// Keep a nested command separate from the model's response and usage.
		input := codexLocalShellInput(item.Get("command"))
		text := parser.CodexHostedRendering("local_shell", input)
		b.sink.AppendMessage(parser.ParsedMessage{
			CodexOrigin: parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
			Role:        parser.RoleSystem, IsSystem: true, Timestamp: b.sourceTimestamp,
			Model: b.Model, SourceSubtype: parser.SourceSubtypeCodexCommandFailure,
			Content: text, ContentLength: len(text), HasToolUse: true,
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: id, ToolName: "exec_command", Category: "Bash",
				InputJSON: input, Rendering: text,
			}},
		})
		ev.Content = "Exit code: " + code.Raw
	}
	b.appendToolResultEvent(ctx, id, ev)
	b.forgetToolCall(id)
	return nil
}

func (b *codexSessionBuilder) handleCompletedPatch(ctx context.Context, payload gjson.Result) {
	event := payload
	id := payload.Get("call_id").Str
	if payload.Get("type").Str == "item_completed" {
		event = payload.Get("item")
		if event.Get("type").Str != "FileChange" || event.Get("status").Str != "completed" {
			return
		}
		id = event.Get("id").Str
	} else if !event.Get("success").Bool() || (event.Get("status").Exists() && event.Get("status").Str != "completed") {
		return
	}
	if id == "" || b.toolCallNameForOutput(id) == "apply_patch" {
		return
	}
	changes := event.Get("changes").Map()
	paths := make([]string, 0, len(changes))
	for path := range changes {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	calls := make([]parser.ParsedToolCall, 0, len(paths))
	renderings := make([]string, 0, len(paths))
	for i, path := range paths {
		change := changes[path]
		type patchKind struct {
			Type     string `json:"type"`
			MovePath any    `json:"move_path"`
		}
		input, err := json.Marshal(struct {
			Path string    `json:"path"`
			Kind patchKind `json:"kind"`
			Diff string    `json:"diff"`
		}{path, patchKind{change.Get("type").Str, change.Get("move_path").Value()}, parser.FirstNonEmpty(change.Get("unified_diff").Str, change.Get("content").Str)})
		if err != nil {
			continue
		}
		callID := fmt.Sprintf("%s#%d", id, i+1)
		rendering := parser.FormatToolHeader("Edit", path)
		calls = append(calls, parser.ParsedToolCall{ToolUseID: callID, ToolName: "apply_patch", Category: "Edit", InputJSON: string(input), FilePath: path, Rendering: rendering})
		renderings = append(renderings, rendering)
	}
	if len(calls) == 0 {
		return
	}
	content := strings.Join(renderings, "\n")
	b.sink.AppendMessage(parser.ParsedMessage{CodexOrigin: parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)}, Role: parser.RoleAssistant, Content: content, DialogueText: new(""), Timestamp: b.sourceTimestamp, HasToolUse: true, ContentLength: len(content), Model: b.Model, ReasoningEffort: b.ReasoningEffort, ProviderID: b.ServiceTierProviderID, SourceSubtype: parser.SourceSubtypeCodexPatchEvent, ToolCalls: calls})
	for _, call := range calls {
		b.sink.AppendToolResultEvent(ctx, call.ToolUseID, nil, parser.ParsedToolResultEvent{ToolUseID: call.ToolUseID, Source: "tool_result", Status: "completed", Content: event.Get("stdout").Str, Timestamp: b.sourceTimestamp})
	}
}

func (b *codexSessionBuilder) handleHistoryMutation(
	ctx context.Context, payload gjson.Result, ts time.Time,
) error {
	if b.agent != parser.AgentTraeX {
		return nil
	}
	if b.suppresses(codexTypeHistoryMutation, payload) {
		return nil
	}
	if version := payload.Get("version"); version.Exists() &&
		(version.Type != gjson.Number || version.Num != 1) {
		return fmt.Errorf("%w: version is %s", errTraeXHistoryMutationUnsupported, strings.ToLower(version.Type.String()))
	}
	if operation := payload.Get("operation"); operation.Str != "append" {
		return fmt.Errorf("%w: operation is %s", errTraeXHistoryMutationUnsupported, strings.ToLower(operation.Type.String()))
	}
	items := payload.Get("items")
	if items.Exists() && !items.IsArray() {
		return fmt.Errorf("%w: items is %s", errTraeXHistoryMutationUnsupported, strings.ToLower(items.Type.String()))
	}
	for _, item := range items.Array() {
		if b.incremental && b.codexResponseItemNeedsFullParse(item) {
			return parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "subagent event")
		}
		b.handleResponseItem(ctx, item, ts)
	}
	return nil
}

func codexUsageRecordHasCounter(usage gjson.Result) bool {
	if !usage.IsObject() {
		return false
	}
	for _, counter := range []string{"input_tokens", "cached_input_tokens", "output_tokens", "cache_write_input_tokens"} {
		if usage.Get(counter).Type == gjson.Number {
			return true
		}
	}
	return false
}

func (b *codexSessionBuilder) observeTokenUsageRecordPayload(
	payload gjson.Result,
) (string, bool) {
	usage := payload.Get("usage")
	if !codexUsageRecordHasCounter(usage) {
		return "", false
	}
	threadTotal := payload.Get("thread_token_usage.total_tokens")
	if b.ObserveTokenUsageRecord(usage.Raw, payload.Get("response_id").Str, threadTotal.Int(), threadTotal.Exists()) {
		return "", false
	}
	return usage.Raw, true
}

func (b *codexSessionBuilder) handleTokenUsageRecord(
	payload gjson.Result,
) {
	if raw, ok := b.observeTokenUsageRecordPayload(payload); ok {
		b.attachTokenUsage(raw, "")
	}
}

func (b *codexSessionBuilder) observeTokenCountPayload(
	payload gjson.Result,
) (string, bool) {
	info := payload.Get("info")
	raw := info.Get("last_token_usage").Raw
	if raw == "" {
		return "", false
	}
	total := info.Get("total_token_usage.total_tokens")
	if b.ObserveTokenUsage(raw, info.Raw, total.Int(), total.Exists()) {
		return "", false
	}
	return raw, true
}

func (b *codexSessionBuilder) markFirstUserReplayPossible() {
	b.MarkFirstUserReplayPossible()
}

func (b *codexSessionBuilder) handleTokenCountEvent(
	payload gjson.Result,
) {
	first := !b.LastTokenCountSeen
	if raw, ok := b.observeTokenCountPayload(payload); ok {
		info := ""
		if first {
			info = payload.Get("info").Raw
		}
		b.attachTokenUsage(raw, info)
	}
}

// handleTokenUsageRecord and handleTokenCountEvent dedupe first, then
// attachTokenUsage attaches one call's usage.
func (b *codexSessionBuilder) attachTokenUsage(raw, info string) {
	// Attach usage to the last assistant message without usage in the
	// current turn; the sink stops at the user boundary so turns are
	// never crossed.
	applied, sawResponse := b.sink.ApplyTokenUsageToLastAssistant(raw)
	if applied {
		return
	}
	if b.consumedUsageOrdinal != nil && !b.committedUsageBlockedByUser && b.earlierUsageTarget != nil {
		prev, err := b.earlierUsageTarget(*b.consumedUsageOrdinal)
		if err == nil {
			b.committedUsageTarget = prev
			b.committedUsageExact = true
		}
		b.consumedUsageOrdinal = nil
	}
	target := b.committedUsageTarget
	if !sawResponse && b.committedReasoningTarget != nil {
		target = b.committedReasoningTarget
	}
	if target == nil {
		if b.incremental && !b.committedUsageBlockedByUser && !b.committedUsageExact {
			// The target may precede the resume offset; a full parse
			// decides whether one exists.
			b.unattachedTokenUsage = true
			return
		}
		// Keep unattached child usage on a hidden row.
		if info != "" && b.inheritedTokenCount(info) {
			b.inheritedUsage = b.unattachedUsage(raw)
			return
		}
		if msg, ok := parser.UsageOnlyMessage(*b.unattachedUsage(raw)); ok {
			b.sink.AppendMessage(msg)
		}
		return
	}
	msg := parser.ParsedMessage{}
	applyCodexTokenUsage(&msg, raw)
	b.messageUsageUpdates = append(
		b.messageUsageUpdates,
		parser.ParsedMessageTokenUsageUpdate{
			Ordinal:          *target,
			TokenUsage:       append([]byte(nil), msg.TokenUsage...),
			ContextTokens:    msg.ContextTokens,
			OutputTokens:     msg.OutputTokens,
			HasContextTokens: msg.HasContextTokens,
			HasOutputTokens:  msg.HasOutputTokens,
		},
	)
	if target == b.committedUsageTarget {
		b.consumedUsageOrdinal = target
		b.committedUsageTarget = nil
		b.committedUsageExact = false
	}
	b.committedReasoningTarget = nil
}

// resolveForkUsageHistory finds the thread whose files hold the recorded
// base. A fork can inherit history from an ancestor above its direct parent,
// so the base may name that ancestor's rollout. Replay turn membership stays
// tied to the direct parent; each ancestor inventory is cached on its own.
// Bases in the thread's own history (revert pages) aren't inherited and are
// not looked up. Only the direct parent can trigger a retry.
func (b *codexSessionBuilder) resolveForkUsageHistory() {
	b.usageThread = ""
	b.usageHistory = codexParentHistory{}
	if b.historyBase == "" || b.forkedFromID == "" || b.forkBaseOwn || b.parentHistory.rollouts == nil {
		return
	}
	history, thread := b.parentHistory, b.forkedFromID
	seen := map[string]bool{thread: true}
	for {
		for _, key := range history.rollouts {
			if codexRolloutMatchesBase(key, thread, b.historyBase) {
				b.usageHistory, b.usageThread = history, thread
				return
			}
		}
		parent := history.parentID
		if parent == "" || seen[parent] || b.resolveParentTurns == nil {
			return
		}
		seen[parent] = true
		var ok bool
		history, ok = b.resolveParentTurns(parent, true)
		if !ok {
			return
		}
		thread = parent
	}
}

func codexRolloutMatchesBase(key, thread, base string) bool {
	return key == base || key == thread+"_"+base
}

func (b *codexSessionBuilder) inheritedTokenCount(info string) bool {
	if b.historyBase == "" || b.usageThread == "" {
		return false
	}
	digest := parser.CodexTokenCountDigest(info)
	for _, count := range b.usageHistory.tokenCounts {
		key := b.usageHistory.rollouts[count.rollout]
		if count.digest != [8]byte(digest[:8]) || !codexRolloutMatchesBase(key, b.usageThread, b.historyBase) {
			continue
		}
		if b.historyEndByte > 0 {
			if count.endByte <= b.historyEndByte {
				return true
			}
			continue
		}
		if count.line > 0 && int64(count.line) <= int64(b.historyEndOrdinal) {
			return true
		}
	}
	return false
}

func (b *codexSessionBuilder) unattachedUsage(raw string) *parser.ParsedMessage {
	msg := parser.ParsedMessage{
		CodexOrigin:     parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		Timestamp:       b.sourceTimestamp,
		Model:           b.Model,
		ReasoningEffort: b.ReasoningEffort,
		ProviderID:      b.ServiceTierProviderID,
	}
	applyCodexTokenUsage(&msg, raw)
	return &msg
}

func (b *codexSessionBuilder) handleCollabAgentSpawnEnd(
	payload gjson.Result,
) {
	callID := strings.Clone(payload.Get("call_id").Str)
	agentID := strings.Clone(strings.TrimSpace(payload.Get("new_thread_id").Str))
	if callID == "" || agentID == "" {
		return
	}
	b.agentSpawnCalls[agentID] = callID
	position, _ := b.toolCallPosition(callID)
	b.sink.SetCallSubagentSessionID(
		callID, position, codexSubagentSessionID(agentID),
	)
}

func (b *codexSessionBuilder) handleSubagentActivity(
	payload gjson.Result,
) {
	if payload.Get("kind").Str != "started" {
		return
	}
	callID := strings.Clone(payload.Get("event_id").Str)
	agentID := strings.Clone(strings.TrimSpace(payload.Get("agent_thread_id").Str))
	if callID == "" || agentID == "" {
		return
	}
	b.agentSpawnCalls[agentID] = callID
	position, _ := b.toolCallPosition(callID)
	b.sink.SetCallSubagentSessionID(
		callID, position, codexSubagentSessionID(agentID),
	)
}

func codexLocalShellInput(argv gjson.Result) string {
	commands, ok := parser.ShellInputCommands(`{"command":` + argv.Raw + "}")
	if !ok || len(commands) != 1 || !argv.IsArray() {
		return "{}"
	}
	return `{"command":` + argv.Raw + `,"cmd":` + stringutil.QuoteJSON(commands[0]) + "}"
}

func (b *codexSessionBuilder) handleFunctionCall(
	ctx context.Context, payload gjson.Result, ts time.Time,
) {
	kind := payload.Get("type").Str
	name := strings.Clone(payload.Get("name").Str)
	callID := strings.Clone(payload.Get("call_id").Str)
	var category, inputJSON, content string
	switch kind {
	case "web_search_call", "local_shell_call", "tool_search_call":
		name = strings.Clone(strings.TrimSuffix(kind, "_call"))
		if callID == "" {
			callID = strings.Clone(payload.Get("id").Str)
		}
		category = "Tool"
		switch kind {
		case "web_search_call":
			inputJSON = strings.Clone(payload.Get("action").Raw)
		case "local_shell_call":
			category = "Bash"
			inputJSON = codexLocalShellInput(payload.Get("action.command"))
		case "tool_search_call":
			inputJSON = extractCodexInputJSON(payload)
		}
		content = parser.CodexHostedRendering(name, inputJSON)
	default:
		category = parser.NormalizeToolCategory(name)
		inputJSON = extractCodexInputJSON(payload)
		content = parser.FormatCodexFunctionCall(name, payload)
	}
	if name == "" {
		return
	}
	skill := parser.InferCodexSkillNameWithBase(ctx, name, inputJSON, b.Cwd)
	if skill != "" && b.turnInvokedSkill(skill) {
		skill = ""
	}
	waitAgentIDs := []string(nil)
	outputName := name
	if isCodexWaitAgentCall(name) && callID != "" {
		args, _ := parser.ParseCodexFunctionArgs(payload)
		waitAgentIDs = codexWaitAgentIDs(args)
		if name == "wait" && strings.TrimSpace(args.Get("cell_id").Str) != "" &&
			!args.Get("ids").Exists() && !args.Get("targets").Exists() {
			// Keep the display name, but route code-mode polls as ordinary results.
			outputName = "code_mode_wait"
		}
	}
	waitForOutput := callID != "" && kind != "web_search_call" && kind != "tool_search_call"
	if waitForOutput {
		b.callNames[callID] = outputName
	}

	call := parser.ParsedToolCall{
		ToolUseID: callID,
		ToolName:  name,
		Category:  category,
		InputJSON: inputJSON,
		Rendering: content,
		SkillName: skill,
	}
	// A reused call ID starts a new call, so judge the previous one now.
	b.judgeLaunchCall(callID)
	if callID != "" && call.Category == "Bash" && parser.MentionsLauncher(inputJSON) {
		if b.launchedCalls == nil {
			b.launchedCalls = make(map[string]*codexLaunchCall)
		}
		b.launchedCalls[callID] = &codexLaunchCall{input: inputJSON}
	}
	toolCalls := []parser.ParsedToolCall{call}
	if name == "apply_patch" {
		// The patch body is the only place the paths appear, and one
		// patch can touch several files. Emit a call per file so
		// file-keyed views such as Recent Edits can group by path.
		if files := codexApplyPatchFiles(payload); len(files) > 0 {
			toolCalls = make([]parser.ParsedToolCall, len(files))
			for i, file := range files {
				toolCalls[i] = call
				toolCalls[i].FilePath = file
			}
		}
	}

	messageOrdinal := b.sink.AppendMessage(parser.ParsedMessage{
		CodexOrigin:     parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		Role:            parser.RoleAssistant,
		Content:         content,
		DialogueText:    new(""),
		Timestamp:       ts,
		HasToolUse:      true,
		ContentLength:   len(content),
		Model:           b.Model,
		ReasoningEffort: b.ReasoningEffort,
		ProviderID:      b.ServiceTierProviderID,
		ToolCalls:       toolCalls,
	})
	if waitForOutput {
		position := &parser.ParsedToolCallPosition{
			MessageOrdinal: messageOrdinal,
			CallIndex:      0,
		}
		if !b.rememberToolCall(callID, outputName, position) {
			b.checkpointUnsafe = true
		}
	}

	if isCodexWaitAgentCall(name) && callID != "" {
		for _, agentID := range waitAgentIDs {
			b.agentWaitCalls[agentID] = callID
			// Its only error is cancellation, which processLine's caller
			// observes on the next line or flush.
			_ = b.claimPendingAgentEventsContext(ctx, callID, agentID)
		}
	}
}

// handleImageGenerationCall records a generated image as a call whose result
// holds the image. The response item carries both the call and its outcome;
// the image_generation_end event that follows repeats them and is not read.
func (b *codexSessionBuilder) handleImageGenerationCall(ctx context.Context,
	payload gjson.Result, ts time.Time,
) {
	// The id is a slice of the whole line, image included; a copy keeps the
	// stored call from holding the payload in memory.
	callID := strings.Clone(payload.Get("id").Str)
	inputJSON := payload.Raw
	image, hasImage := parser.GeneratedImageResult(payload.Get("result").Str)
	// A result attaches to its call by id, so an item without one keeps the
	// image in its input.
	if hasImage && callID != "" {
		input, ok := parser.JSONWithoutField(jsontext.Value(payload.Raw), "result")
		hasImage = ok
		if ok {
			inputJSON = input
		}
	}
	// The viewer hides tool markers, so the call shows once, as its block.
	content := parser.FormatToolHeader("Tool", parser.GeneratedImageCallName)
	messageOrdinal := b.sink.AppendMessage(parser.ParsedMessage{
		CodexOrigin:     parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
		Role:            parser.RoleAssistant,
		Content:         content,
		DialogueText:    new(""),
		Timestamp:       ts,
		HasToolUse:      true,
		ContentLength:   len(content),
		Model:           b.Model,
		ProviderID:      b.ServiceTierProviderID,
		ReasoningEffort: b.ReasoningEffort,
		ToolCalls: []parser.ParsedToolCall{{
			ToolUseID: callID,
			ToolName:  parser.GeneratedImageCallName,
			Category:  "Tool",
			InputJSON: inputJSON,
			Rendering: content,
		}},
	})
	if !hasImage || callID == "" {
		return
	}
	b.sink.AppendToolResultEvent(ctx, callID, &parser.ParsedToolCallPosition{
		MessageOrdinal: messageOrdinal,
	}, parser.ParsedToolResultEvent{
		ToolUseID: callID,
		Source:    "image_generation_call",
		Status:    "completed",
		Content:   image,
		Timestamp: ts,
	})
}

func (b *codexSessionBuilder) handleFunctionCallOutput(ctx context.Context,
	payload gjson.Result, ts time.Time,
) {
	callID := strings.Clone(payload.Get("call_id").Str)
	if callID == "" {
		return
	}
	defer b.forgetToolCall(callID)

	output, raw := parseCodexFunctionOutput(payload, b.agent)
	// A call can report several results; its launch is judged on all of them.
	if call := b.launchedCalls[callID]; call != nil {
		call.output += codexOutputText(output, raw) + "\n"
	}
	if !output.Exists() {
		if strings.TrimSpace(raw) == "" {
			return
		}
	}

	name := b.toolCallNameForOutput(callID)
	if !output.Exists() {
		name = ""
	}
	switch name {
	case "spawn_agent":
		agentID := strings.Clone(strings.TrimSpace(output.Get("agent_id").Str))
		if agentID == "" {
			return
		}
		b.agentSpawnCalls[agentID] = callID
		position, _ := b.toolCallPosition(callID)
		b.sink.SetCallSubagentSessionID(
			callID, position, codexSubagentSessionID(agentID),
		)
	case "wait", "wait_agent":
		status := output.Get("status")
		if !status.Exists() || !status.IsObject() {
			return
		}
		status.ForEach(func(key, entry gjson.Result) bool {
			agentID := strings.Clone(key.Str)
			statusName, text := codexTerminalSubagentEvent(entry)
			if text == "" {
				return true
			}
			b.appendToolResultEvent(ctx, callID, parser.ParsedToolResultEvent{
				ToolUseID:         callID,
				AgentID:           agentID,
				SubagentSessionID: codexSubagentSessionID(agentID),
				Source:            "wait_output",
				Status:            statusName,
				Content:           text,
				Timestamp:         ts,
			})
			return true
		})
	default:
		if text := strings.TrimSpace(raw); text != "" {
			source := "function_call_output"
			status := ""
			if payload.Get("type").Str == "custom_tool_call_output" {
				source = "custom_tool_call_output"
				status = strings.Clone(payload.Get("status").Str)
				if status == "" {
					status = "completed"
				}
			}
			// Tool health uses the last result, even when output follows the exit.
			if b.failedCommands[callID] {
				status = "errored"
			}
			b.appendToolResultEvent(ctx, callID, parser.ParsedToolResultEvent{
				ToolUseID: callID,
				Source:    source,
				Status:    status,
				Content:   text,
				Timestamp: ts,
			})
		}
	}
}

// codexOutputText unwraps the {"output": ...} envelope of shell results and
// joins the text blocks code-mode results carry.
func codexOutputText(output gjson.Result, raw string) string {
	if wrapped := output.Get("output"); wrapped.Type == gjson.String {
		return wrapped.Str
	}
	if output.IsArray() {
		var text strings.Builder
		for _, block := range output.Array() {
			text.WriteString(block.Get("text").Str)
		}
		return text.String()
	}
	return raw
}

// codexLaunchCall is a shell call that may start a run and the output of
// every result it has reported so far.
type codexLaunchCall struct {
	input, output string
}

// judgeLaunchCall records the run a finished call started, if any.
func (b *codexSessionBuilder) judgeLaunchCall(callID string) {
	call := b.launchedCalls[callID]
	if call == nil {
		return
	}
	delete(b.launchedCalls, callID)
	if id := parser.LaunchedRunID(call.input, call.output); id != "" && !slices.Contains(b.launchedRuns, id) {
		b.launchedRuns = append(b.launchedRuns, id)
	}
}

// finishLaunchedRuns judges every call once all results are in and returns
// the session's runs in a stable order.
func (b *codexSessionBuilder) finishLaunchedRuns() []string {
	for callID := range b.launchedCalls {
		b.judgeLaunchCall(callID)
	}
	slices.Sort(b.launchedRuns)
	return b.launchedRuns
}

func (b *codexSessionBuilder) appendToolResultEvent(ctx context.Context,
	callID string, ev parser.ParsedToolResultEvent,
) {
	position, _ := b.toolCallPosition(callID)
	b.sink.AppendToolResultEvent(ctx, callID, position, ev)
}

func (b *codexSessionBuilder) toolCallNameForOutput(callID string) string {
	if pending, ok := b.overflowPendingCalls[callID]; ok {
		return pending.Name
	}
	if name, ok := b.ToolCallName(callID); ok {
		return name
	}
	return b.callNames[callID]
}

// handleSubagentNotification attributes a subagent notification either
// to a known wait call (a result event) or to a pending slot that holds
// its ordinal position until the wait call shows up or EOF flushes it as
// an orphan message.
func (b *codexSessionBuilder) handleSubagentNotification(ctx context.Context,
	content string, ts time.Time,
) bool {
	agentID, statusName, text := parseCodexSubagentNotification(content)
	if agentID == "" || text == "" {
		return false
	}
	if callID := b.agentWaitCalls[agentID]; callID != "" {
		b.appendToolResultEvent(ctx, callID, parser.ParsedToolResultEvent{
			AgentID:           agentID,
			SubagentSessionID: codexSubagentSessionID(agentID),
			Source:            "subagent_notification",
			Status:            statusName,
			Content:           text,
			Timestamp:         ts,
		})
		return true
	}

	b.pendingAgentEvents[agentID] = append(
		b.pendingAgentEvents[agentID], codexPendingEvent{
			origin:    parser.CodexMessageOrigin{Line: b.sourceLine, TurnID: b.sourceTurnID, InTurn: b.sourceInTurn, TurnContext: len(b.sourceTurnContexts)},
			agentID:   agentID,
			source:    "subagent_notification",
			status:    statusName,
			text:      text,
			timestamp: ts,
			ordinal:   b.sink.ReserveOrdinal(),
		},
	)
	return true
}

func (b *codexSessionBuilder) claimPendingAgentEventsContext(
	ctx context.Context, callID, agentID string,
) error {
	pending := b.pendingAgentEvents[agentID]
	if len(pending) == 0 {
		return ctx.Err()
	}
	for i, ev := range pending {
		if err := parser.ContextErrEvery(ctx, i); err != nil {
			return err
		}
		b.appendToolResultEvent(ctx, callID, parser.ParsedToolResultEvent{
			AgentID:           ev.agentID,
			SubagentSessionID: codexSubagentSessionID(ev.agentID),
			Source:            ev.source,
			Status:            ev.status,
			Content:           ev.text,
			Timestamp:         ev.timestamp,
		})
	}
	delete(b.pendingAgentEvents, agentID)
	return ctx.Err()
}

func (b *codexSessionBuilder) flushPendingAgentResultsContext(
	ctx context.Context,
) error {
	if len(b.pendingAgentEvents) == 0 {
		return ctx.Err()
	}
	agentIDs := make([]string, 0, len(b.pendingAgentEvents))
	for agentID := range b.pendingAgentEvents {
		agentIDs = append(agentIDs, agentID)
	}
	sort.Strings(agentIDs)
	if err := ctx.Err(); err != nil {
		return err
	}
	for i, agentID := range agentIDs {
		if err := parser.ContextErrEvery(ctx, i); err != nil {
			return err
		}
		pending := b.pendingAgentEvents[agentID]
		switch {
		case b.agentWaitCalls[agentID] != "":
			if err := b.claimPendingAgentEventsContext(
				ctx, b.agentWaitCalls[agentID], agentID,
			); err != nil {
				return err
			}
		case b.agentSpawnCalls[agentID] != "":
			if err := b.claimPendingAgentEventsContext(
				ctx, b.agentSpawnCalls[agentID], agentID,
			); err != nil {
				return err
			}
		default:
			for j, ev := range pending {
				if err := parser.ContextErrEvery(ctx, j); err != nil {
					return err
				}
				key := agentID + "\x00" + ev.status + "\x00" + ev.text
				b.sink.InsertOrphanMessage(key, parser.ParsedMessage{
					CodexOrigin:   ev.origin,
					Ordinal:       ev.ordinal,
					Role:          parser.RoleUser,
					Content:       ev.text,
					DialogueText:  new(""),
					SourceSubtype: parser.SourceSubtypeToolResult,
					Timestamp:     ev.timestamp,
					Model:         b.Model,
					ContentLength: len(ev.text),
				})

			}
			delete(b.pendingAgentEvents, agentID)
		}
	}
	return ctx.Err()
}

func codexSubagentSessionID(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return ""
	}
	if strings.HasPrefix(agentID, "codex:") {
		return agentID
	}
	return "codex:" + agentID
}

// extractCodexInputJSON returns the raw JSON string of the
// function call arguments from the payload. It checks
// "arguments" then "input", normalizing string-encoded JSON
// to an object string.
func extractCodexInputJSON(payload gjson.Result) string {
	for _, key := range []string{"arguments", "input"} {
		arg := payload.Get(key)
		if !arg.Exists() {
			continue
		}

		switch arg.Type {
		case gjson.String:
			s := strings.TrimSpace(arg.Str)
			if s == "" {
				continue
			}
			if parser.ValidJSONText(s) {
				if s == "{}" || s == "[]" {
					continue
				}
				return s
			}
			return arg.Str
		default:
			raw := strings.TrimSpace(arg.Raw)
			if raw == "" || raw == "{}" || raw == "[]" {
				continue
			}
			return arg.Raw
		}
	}
	return ""
}

// codexApplyPatchFiles returns the files an apply_patch call names, in
// patch order. Codex carries the patch either as a JSON "patch" or "input" argument
// or, for custom_tool_call items, as raw patch text in "input"; the paths
// appear only inside the patch body.
func codexApplyPatchFiles(payload gjson.Result) []string {
	args, rawArgs := parser.ParseCodexFunctionArgs(payload)
	return parser.ExtractPatchedFiles(parser.CodexApplyPatchText(args, rawArgs))
}

func parseCodexFunctionOutput(
	payload gjson.Result, agent parser.AgentType,
) (gjson.Result, string) {
	out := payload.Get("output")
	if !out.Exists() {
		return gjson.Result{}, ""
	}

	// Codex keeps raw JSON for array outputs.
	if agent == parser.AgentTraeX && out.IsArray() && len(out.Array()) > 0 {
		allText := true
		var texts []string
		for _, block := range out.Array() {
			switch block.Get("type").Str {
			case "input_text", "output_text", "text":
				text := block.Get("text")
				allText = allText && text.Type == gjson.String
				texts = append(texts, text.Str)
			default:
				allText = false
			}
		}
		if allText {
			out = gjson.Result{Type: gjson.String, Str: strings.Join(texts, "")}
		}
	}

	switch out.Type {
	case gjson.String:
		s := strings.TrimSpace(out.Str)
		if s == "" {
			return gjson.Result{}, ""
		}
		if parser.ValidJSONText(s) {
			return gjson.Parse(s), s
		}
		return gjson.Result{}, s
	default:
		raw := strings.TrimSpace(out.Raw)
		if raw == "" {
			return gjson.Result{}, ""
		}
		if parser.ValidJSONText(raw) {
			return gjson.Parse(raw), raw
		}
		return gjson.Result{}, raw
	}
}

func codexWaitAgentIDs(args gjson.Result) []string {
	if !args.Exists() {
		return nil
	}
	ids := args.Get("ids")
	if !ids.Exists() {
		ids = args.Get("targets")
	}
	if !ids.Exists() || !ids.IsArray() {
		return nil
	}

	var out []string
	for _, item := range ids.Array() {
		id := strings.TrimSpace(item.Str)
		if id == "" {
			continue
		}
		out = append(out, id)
	}
	return out
}

func isCodexWaitAgentCall(name string) bool {
	return name == "wait" || name == "wait_agent"
}

// Code-mode wait resumes an exec cell and binds no agents.
func isCodexExecCellWait(name string, args gjson.Result) bool {
	return name == "wait" && args.Get("cell_id").Str != "" &&
		len(codexWaitAgentIDs(args)) == 0
}

func parseCodexSubagentNotification(
	content string,
) (agentID, statusName, text string) {
	if !isCodexSubagentNotification(content) {
		return "", "", ""
	}
	body := strings.TrimSpace(content)
	body = strings.TrimPrefix(body, "<subagent_notification>")
	body = strings.TrimSuffix(body, "</subagent_notification>")
	body = strings.TrimSpace(body)
	if !parser.ValidJSONText(body) {
		return "", "", ""
	}
	parsed := gjson.Parse(body)
	agentID = parser.FirstNonEmpty(
		parsed.Get("agent_id").Str,
		parsed.Get("agent_path").Str,
	)
	status := parsed.Get("status")
	statusName, text = codexTerminalSubagentEvent(status)
	return agentID, statusName, text
}

func codexTerminalSubagentEvent(status gjson.Result) (string, string) {
	if text := strings.TrimSpace(status.Get("completed").Str); text != "" {
		return "completed", text
	}
	if text := strings.TrimSpace(status.Get("errored").Str); text != "" {
		return "errored", text
	}
	if text := strings.TrimSpace(status.Get("running").Str); text != "" {
		return "running", text
	}
	return "", ""
}

func codexTerminalSubagentStatus(status gjson.Result) string {
	_, text := codexTerminalSubagentEvent(status)
	return text
}

func isCodexSubagentFunctionOutput(output gjson.Result) bool {
	if !output.Exists() {
		return false
	}
	if strings.TrimSpace(output.Get("agent_id").Str) != "" {
		return true
	}

	status := output.Get("status")
	if !status.Exists() || !status.IsObject() {
		return false
	}
	entries := status.Map()
	if len(entries) == 0 {
		return false
	}
	for agentID, entry := range entries {
		if strings.TrimSpace(agentID) == "" || !entry.IsObject() {
			return false
		}
		if codexTerminalSubagentStatus(entry) != "" {
			continue
		}
		if strings.TrimSpace(entry.Get("running").Str) != "" {
			continue
		}
		return false
	}
	return true
}

func extractCodexTextBlocks(payload gjson.Result) []string {
	var texts []string
	blocks := payload.Get("content").Array()
	for i := 0; i < len(blocks); i++ {
		block := blocks[i]
		switch block.Get("type").Str {
		case "input_text", "output_text", "text":
			t := block.Get("text").Str
			// Codex CLI wraps local images with input_text markers that
			// contain the local filename. The image itself is a separate block.
			if payload.Get("role").Str == "user" && parser.IsCodexImageOpening(t) && i+2 < len(blocks) &&
				blocks[i+1].Get("type").Str == "input_image" &&
				blocks[i+2].Get("type").Str == "input_text" && blocks[i+2].Get("text").Str == "</image>" {
				i += 2
				continue
			}
			if t != "" {
				texts = append(texts, t)
			}
		}
	}
	return texts
}

// extractCodexContent joins all text blocks from a Codex
// response item's content array.
func extractCodexContent(payload gjson.Result) string {
	return strings.Join(extractCodexTextBlocks(payload), "\n")
}

func extractCodexInboundAgentMessage(
	payload gjson.Result, agentPath string,
) string {
	if agentPath == "" ||
		strings.TrimSpace(payload.Get("recipient").Str) != agentPath {
		return ""
	}
	var texts []string
	payload.Get("content").ForEach(
		func(_, block gjson.Result) bool {
			if block.Get("type").Str == "encrypted_content" {
				text := block.Get("encrypted_content").Str
				if text != "" && !isCodexEncryptedToolContent(text) {
					texts = append(texts, text)
				}
			}
			return true
		},
	)
	return strings.Join(texts, "\n")
}

// isCodexEncryptedToolContent recognizes the URL-safe base64 envelope used
// by Fernet without attempting to decrypt it. Current Codex multi-agent tools
// can emit either plaintext or an opaque Fernet value in encrypted_content,
// so the content type alone is not enough to decide whether it is displayable.
func isCodexEncryptedToolContent(content string) bool {
	if !strings.HasPrefix(content, "gAAAAA") {
		return false
	}
	decoded, err := base64.URLEncoding.DecodeString(content)
	if err != nil {
		decoded, err = base64.RawURLEncoding.DecodeString(content)
	}
	if err != nil || len(decoded) < 73 || decoded[0] != 0x80 {
		return false
	}
	const fernetEnvelopeBytes = 1 + 8 + 16 + 32
	ciphertextBytes := len(decoded) - fernetEnvelopeBytes
	return ciphertextBytes >= 16 && ciphertextBytes%16 == 0
}

func codexAgentPathLeaf(agentPath string) string {
	trimmed := strings.Trim(agentPath, "/")
	if _, after, ok := strings.CutLast(trimmed, "/"); ok {
		return after
	}
	return trimmed
}

// A tail parse can't update or inspect a prompt already in the archive.
func (b *codexSessionBuilder) skillPrompt() *parser.ParsedMessage {
	if msgs := b.sink.Messages(); b.promptIndex != 0 && msgs != nil {
		return &msgs[b.promptIndex-1]
	}
	b.skillNeedsPrompt = b.incremental && b.FirstUserSeen
	return nil
}

func hasCodexDirectSkill(prompt *parser.ParsedMessage, name string) bool {
	return slices.ContainsFunc(prompt.DirectSkills, func(skill parser.SkillInvocation) bool { return skill.SkillName == name })
}

// A steering prompt can separate the expansion from its read in the same turn.
func (b *codexSessionBuilder) turnInvokedSkill(skill string) bool {
	msgs := b.sink.Messages()
	for i := b.promptIndex - 1; i >= 0 && msgs != nil; i-- {
		if b.sourceTurnID != "" && msgs[i].CodexOrigin.TurnID != b.sourceTurnID {
			return false
		}
		if hasCodexDirectSkill(&msgs[i], skill) {
			return true
		}
		if b.sourceTurnID == "" {
			// Without a turn ID only the latest prompt counts. A tail with no
			// turn_context at all may still belong to the archived turn.
			if !b.incremental || len(b.sourceTurnContexts) != 0 {
				return false
			}
			break
		}
	}
	b.skillNeedsPrompt = b.TypedSkillSeen && b.incremental && b.FirstUserSeen
	return false
}

var codexSkillHeader = regexp.MustCompile(`(?s)^<skill>\s*<name>([^<]+)</name>\s*<path>((?:[^<]*[/\\])?SKILL\.md)</path>.*</skill>$`)

// typedSkill returns the skill a <skill> block expands, if any.
func (b *codexSessionBuilder) typedSkill(ctx context.Context, text string) parser.SkillInvocation {
	match := codexSkillHeader.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return parser.SkillInvocation{}
	}
	b.TypedSkillSeen = true
	name := cmp.Or(parser.SkillNameFromPath(ctx, match[2], b.Cwd), parser.ValidSkillName(strings.TrimSpace(match[1])))
	return parser.SkillInvocation{SkillName: name}
}

// preprocessCodexUserTextBlocks removes recognized injected context from each
// block before display and prompt classification. Plugin
// discovery remains initial-only so later user quotations are preserved.
func (b *codexSessionBuilder) preprocessCodexUserTextBlocks(ctx context.Context, texts []string) (string, []parser.SkillInvocation) {
	var skills []parser.SkillInvocation
	if !b.FirstUserSeen && len(texts) > 0 {
		texts[0] = stripCodexRecommendedPlugins(texts[0])
	}
	kept := texts[:0]
	for _, text := range texts {
		text = stripCodexSystemPrefix(text)
		if skill := b.typedSkill(ctx, text); skill.SkillName != "" {
			skills = append(skills, skill)
		}
		if strings.TrimSpace(text) == "" || isCodexSystemMessage(text) {
			continue
		}
		kept = append(kept, text)
	}
	return strings.Join(kept, "\n"), skills
}

// IsCodexExecSessionFile reports whether any session_meta
// line in a Codex JSONL file has originator=="codex_exec".
// The pre-bulk-sync parser called handleSessionMeta on every
// session_meta line and flagged the whole session as exec if
// any of them carried that originator, so a one-shot check
// of only the first session_meta would miss files that were
// originally skipped because a later session_meta set the
// originator. Scan all session_meta lines to match the old
// skip condition exactly.
func IsCodexExecSessionFile(path string) bool {
	f, err := openCodexRolloutLines(path)
	if err != nil {
		return false
	}
	defer f.Close()

	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 0, 64*1024), parser.MaxLineSize)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || !parser.ValidJSONText(line) {
			continue
		}
		if gjson.Get(line, "type").Str != codexTypeSessionMeta {
			continue
		}
		if gjson.Get(line, "payload.originator").Str ==
			codexOriginatorExec {
			return true
		}
	}
	return false
}

// parseSession parses a Codex JSONL session file into a session and its
// messages. The includeExec parameter is retained for backward compatibility;
// exec-originated sessions are now always parsed and imported. This is the
// provider-owned parse entrypoint; the package-level free function was folded
// onto the provider.
func (p *codexProvider) parseSession(
	path, machine string, includeExec bool,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	return p.parseSessionContext(
		context.Background(), path, machine, includeExec,
	)
}

func (p *codexProvider) parseSessionContext(
	ctx context.Context, path, machine string, includeExec bool,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	snapshot, err := openCodexRollout(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	defer snapshot.Close()
	sess, msgs, _, _, _, _, _, err := p.parseSessionSnapshotWithCursor(
		ctx, path, machine, includeExec, *snapshot,
	)
	return sess, msgs, err
}

// parseSessionWithCursor is parseSession plus the end-of-snapshot
// continuation cursor (and whether the end is a safe resume boundary).
func (p *codexProvider) parseSessionWithCursor(
	ctx context.Context, path, machine string, includeExec bool,
) (*parser.ParsedSession, []parser.ParsedMessage, parser.CodexCursorState, bool, []byte, string, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
	}
	snapshot, err := openCodexRollout(ctx, path)
	if err != nil {
		return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
	}
	defer snapshot.Close()
	return p.parseSessionSnapshotWithCursor(
		ctx, path, machine, includeExec, *snapshot,
	)
}

// parentTurnResolver returns the turn ids of a replay parent thread. A fork
// copies the thread's live history, which spans its own rollout and every
// revert page (<thread>_<rollout>), so the ids come from all of those files.
// Directory identities validate the file inventory once per sync batch (or
// per standalone parse), so later batches discover new undo pages. Warm
// parses only check this parent's files, not every unrelated directory.
// Cache the combined set by the inventory's file identities so each fork
// avoids copying every parent turn and large inventories do not evict
// their own rollout entries before the next fork uses them.
func (p *codexProvider) parentTurnResolver(
	ctx context.Context, childPath string,
) codexParentTurnResolver {
	ctx = p.parentInventoryContext(ctx)
	roots := p.parentRoots(childPath)
	return func(parentID string, counts bool) (codexParentHistory, bool) {
		var paths []string
		hasOriginal := false
		for _, root := range roots {
			if ctx.Err() != nil {
				return codexParentHistory{}, false
			}
			parentPaths, err := p.sources.findThreadSourceFiles(ctx, root, parentID)
			if err != nil {
				return codexParentHistory{}, false
			}
			p.sources.threadFiles.recordParent(ctx, root, parentID, parentPaths, CodexParentInventorySource{Agent: p.spec.agent, Path: childPath})
			for _, path := range parentPaths {
				if filepath.Clean(path) != filepath.Clean(childPath) {
					paths = append(paths, path)
					if parser.CodexSessionUUIDFromFilename(filepath.Base(path)) == parentID {
						hasOriginal = true
					}
				}
			}
		}
		// A page alone cannot identify turns copied from the original rollout.
		// Keep the fork eligible for retry until that file becomes available.
		if !hasOriginal {
			// The original can return within the same filesystem timestamp
			// tick. Let the next parse rediscover it instead of caching absence.
			p.sources.threadFiles.invalidate(roots)
			return codexParentHistory{}, false
		}
		files := make([]codexParentTurnCacheKey, 0, len(paths))
		for _, path := range paths {
			if ctx.Err() != nil {
				return codexParentHistory{}, false
			}
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				return codexParentHistory{}, false
			}
			files = append(files, codexParentTurnCacheKeyFor(path, info))
		}
		if history, ok := p.parentTurnCache.Get(files); ok && (history.counts || !counts) {
			return history, true
		}
		history, ok := scanCodexParentHistory(ctx, paths, parentID, counts)
		if !ok {
			return codexParentHistory{}, false
		}
		p.parentTurnCache.Put(files, history)
		return history, true
	}
}

// scanCodexParentHistory reads the parent's rollouts for turn ids and, when
// counts is set, the token count digests a based fork matches against.
func scanCodexParentHistory(
	ctx context.Context, paths []string, parentID string, counts bool,
) (codexParentHistory, bool) {
	history := codexParentHistory{turnIDs: make(map[string]struct{}), counts: counts}
	for _, path := range paths {
		record := 0
		inherited := false
		key := parser.CodexSessionUUIDFromFilename(filepath.Base(path))
		rollout := len(history.rollouts)
		history.rollouts = append(history.rollouts, key)
		_, err := readCodexJSONLFromPositionWithMode(ctx, path, 0, codexReadFullHistory, func(line string, end int64) {
			record++
			if record == 1 {
				inherited = gjson.Get(line, "payload.history_base").Exists()
				if key == parentID {
					history.parentID = strings.Clone(strings.TrimSpace(gjson.Get(line, "payload.forked_from_id").Str))
				}
			}
			if counts && strings.Contains(line, `"token_count"`) && gjson.Get(line, "type").Str == "event_msg" && gjson.Get(line, "payload.type").Str == "token_count" {
				info := gjson.Get(line, "payload.info")
				if info.Get("total_token_usage.total_tokens").Exists() {
					ordinal := record
					// Page ordinals include inherited records, not just local lines.
					if inherited || strings.Contains(key, "_") {
						ordinal = 0
					}
					digest := parser.CodexTokenCountDigest(info.Raw)
					history.tokenCounts = append(history.tokenCounts, codexParentTokenCount{digest: [8]byte(digest[:8]), rollout: uint32(rollout), endByte: end, line: uint32(ordinal)})
				}
			}
			if turnID, ok := codexTurnContextID(line); ok {
				history.turnIDs[turnID] = struct{}{}
			}
		})
		if err != nil && !errors.Is(err, parser.ErrCodexIncrementalNeedsFullParse) {
			return codexParentHistory{}, false
		}
	}
	return history, true
}

func codexTurnContextID(line string) (string, bool) {
	if gjson.Get(line, "type").Str != parser.CodexTypeTurnContext {
		return "", false
	}
	// Clone the turn ID so the cached set does not pin the full
	// turn_context line (which can hold large developer instructions).
	return strings.Clone(gjson.Get(line, "payload.turn_id").Str), true
}

func (p *codexProvider) parentInventoryContext(ctx context.Context) context.Context {
	if !p.Config.StableSourceSnapshots {
		return ctx
	}
	return context.WithValue(ctx, codexThreadInventoryContextKey{}, &codexThreadInventoryBatch{stable: true})
}

// CodexReplayParentID returns the explicit parent only when the rollout has a
// positive replay-prefix signal: forked_from_id, or a copied parent
// session_meta after subagent lineage metadata. Child-only subagents return no
// replay parent and remain current without resolving their parent transcript.
func CodexReplayParentID(childPath string) (string, bool) {
	return codexReplayParentIDContext(context.Background(), childPath)
}

func codexReplayParentIDContext(
	ctx context.Context, childPath string,
) (string, bool) {
	l := codexScanForkLineage(ctx, childPath)
	return l.parentID, l.parentID != ""
}

// CodexForkReplay returns a rollout's replay parent and the inherited
// history_base its usage matching must find in the parent's ancestors' files
// ("" when it needs none), from a single read of the rollout.
func CodexForkReplay(ctx context.Context, childPath string) (parentID, usageBase string) {
	l := codexScanForkLineage(ctx, childPath)
	return l.parentID, l.usageBase
}

// codexForkLineage is what one pass over a rollout's session_meta records
// learns: the replay parent, the first record's explicit fork parent, and the
// history_base its usage matching must find in ancestors' files.
type codexForkLineage struct {
	parentID   string
	forkedFrom string
	usageBase  string
}

func codexScanForkLineage(ctx context.Context, childPath string) codexForkLineage {
	if ctx.Err() != nil {
		return codexForkLineage{}
	}
	f, err := openCodexRolloutLines(childPath)
	if err != nil {
		return codexForkLineage{}
	}
	defer f.Close()

	var lineage codexForkLineage
	sessionID := ""
	parentID := ""
	resolutionNeeded := false
	fileSessionID := parser.CodexSessionUUIDFromFilename(filepath.Base(childPath))
	scanner := bufio.NewScanner(ctxio.Reader{Context: ctx, Reader: f})
	scanner.Buffer(make([]byte, 0, 64*1024), parser.MaxLineSize)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return codexForkLineage{}
		}
		line := strings.TrimSpace(scanner.Text())
		var lineBatch []string
		fromRecovered := false
		if parser.ValidJSONText(line) {
			lineBatch = []string{line}
		} else {
			fromRecovered = true
			lineBatch = parser.RecoverTrailingJSONObjects(line)
		}
		for _, line := range lineBatch {
			if fromRecovered && !codexAllowRecoveredLine(line, sessionID, fileSessionID) {
				continue
			}
			if resolutionNeeded || gjson.Get(line, "type").Str != codexTypeSessionMeta {
				continue
			}
			payload := gjson.Get(line, "payload")
			id := payload.Get("id").Str
			first := sessionID == ""
			if !codexAcceptSessionMetaID(&sessionID, id) {
				// Copied parent metadata proves replay only when the owning
				// header already declared that parent. Its lineage is foreign.
				if parentID != "" && id == parentID {
					resolutionNeeded = true
				}
				continue
			}
			forkedFromID := strings.TrimSpace(payload.Get("forked_from_id").Str)
			if first {
				lineage.forkedFrom = strings.Clone(forkedFromID)
				base := strings.TrimSpace(payload.Get("history_base.thread_id").Str)
				if forkedFromID != "" && !codexForkBaseOwn(payload, id, base, forkedFromID) {
					lineage.usageBase = strings.Clone(base)
				}
			}
			if forkedFromID != "" {
				parentID = forkedFromID
				resolutionNeeded = true
				continue
			}
			if parentID == "" {
				parentID = parser.CodexSubagentParentThreadID(payload)
				continue
			}
		}
	}
	if scanner.Err() != nil {
		return codexForkLineage{}
	}
	if parentID != "" && resolutionNeeded {
		lineage.parentID = strings.Clone(parentID)
	}
	return lineage
}

// CodexForkUsageNextAncestor returns the thread whose files must be read
// next to reach base, given every file of thread, mirroring the parser's
// ancestor walk. It returns "" once a file holds base or the chain ends.
func CodexForkUsageNextAncestor(ctx context.Context, base, thread string, threadPaths []string) string {
	if base == "" {
		return ""
	}
	next := ""
	for _, path := range threadPaths {
		key := parser.CodexSessionUUIDFromFilename(filepath.Base(path))
		if codexRolloutMatchesBase(key, thread, base) {
			return ""
		}
		if key == thread {
			next = codexScanForkLineage(ctx, path).forkedFrom
		}
	}
	return next
}

// parseSessionSnapshot parses exactly the raw-size snapshot captured from f.
// Limiting the reader prevents an append racing the scan from being folded into
// a cursor keyed by the earlier size.
func (p *codexProvider) parseSessionSnapshot(
	path, machine string, includeExec bool, f *os.File, info os.FileInfo,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	return p.parseSessionSnapshotContext(
		context.Background(), path, machine, includeExec, f, info,
	)
}

func (p *codexProvider) parseSessionSnapshotContext(
	ctx context.Context, path, machine string,
	includeExec bool,
	f *os.File,
	info os.FileInfo,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	sess, msgs, _, _, _, _, _, err := p.parseSessionSnapshotWithCursor(
		ctx, path, machine, includeExec, plainCodexRolloutSnapshot(f, info),
	)
	return sess, msgs, err
}

// parseSessionSnapshotWithCursor is parseSessionSnapshot plus the
// continuation state at the end of the parsed snapshot. safe reports whether
// the file's end is a safe resume boundary; a false safe means the returned
// cursor must not be persisted. hashState and anchorDigest cover the whole
// snapshot [0, info.Size()) from the same read pass the parser performed;
// they are meaningful only when safe is true.
func (p *codexProvider) parseSessionSnapshotWithCursor(
	ctx context.Context, path, machine string,
	includeExec bool,
	snapshot codexRolloutSnapshot,
) (*parser.ParsedSession, []parser.ParsedMessage, parser.CodexCursorState, bool, []byte, string, string, error) {
	return p.parseCodexSessionSnapshotStreaming(
		ctx, path, machine, includeExec, snapshot, NewCodexCollectingSink(0),
	)
}

// codexForkBaseInherited reports whether a forked thread's history_base names
// a rollout the thread inherited from the one it was forked from. Codex records
// the page's fork cutoff as min(source cutoff, base end), so an inherited base
// ends exactly at forked_from_ordinal_exclusive while the thread's own rollouts
// end past it.
func codexForkBaseInherited(payload gjson.Result, base, forkedFromID string) bool {
	if forkedFromID == "" || base == "" {
		return false
	}
	if base == forkedFromID {
		return true
	}
	cutoff := payload.Get("forked_from_ordinal_exclusive")
	end := payload.Get("history_base.end_ordinal_exclusive")
	return cutoff.Exists() && end.Exists() && cutoff.Int() == end.Int()
}

// codexForkBaseOwn reports whether a fork's history_base is known to name
// the thread's own rollout: its original file, or an earlier page whose end
// lies past the recorded fork cutoff. Unlike codexForkBaseInherited, a base
// without a recorded cutoff isn't classed as own history.
func codexForkBaseOwn(payload gjson.Result, sessionID, base, forkedFromID string) bool {
	if base == "" || base == forkedFromID {
		return false
	}
	if base == sessionID {
		return true
	}
	cutoff := payload.Get("forked_from_ordinal_exclusive")
	end := payload.Get("history_base.end_ordinal_exclusive")
	return cutoff.Exists() && end.Exists() && cutoff.Int() != end.Int()
}

// codexRevertPageThreadID resolves the thread a revert page belongs to. Codex
// Desktop 0.148.0-alpha.15 through 0.154.0-alpha.6.2 wrote the page's own
// rollout id in session_meta.id and the thread id in session_meta.session_id;
// current builds write the thread id in id. The older shape counts only when
// the file name is exactly <session_id>_<id>.
func codexRevertPageThreadID(key, id, sessionID string) string {
	if sessionID != "" && key == sessionID+"_"+id {
		return sessionID
	}
	return id
}

// codexRevertPage returns the session id and parent of a rollout Codex
// thread/revert wrote as rollout-<ts>-<thread>_<rollout>.jsonl. The page
// continues the session of the rollout its history_base names; without a base
// (a revert to the thread's start) it continues the thread's own session. A
// forked thread's base can lie in history it inherited, which may belong to a
// thread further up the fork chain; the page then continues the thread it was
// forked from.
func codexRevertPage(
	path, threadID, baseRollout, forkedFromID string, inherited bool,
) (id, parentID string, ok bool) {
	key := parser.CodexSessionUUIDFromFilename(filepath.Base(path))
	if threadID == "" || key == threadID || parser.CodexThreadIDFromSessionKey(key) != threadID {
		return "", "", false
	}
	parent := threadID
	if baseRollout != "" && baseRollout != threadID {
		parent = threadID + "_" + baseRollout
		if inherited {
			parent = forkedFromID
		}
	}
	return key, "codex:" + parent, true
}

// parseCodexSessionSnapshotStreaming decodes one snapshot, emitting every
// normalized operation into the caller's sink instead of accumulating a
// full message slice inside the parser. The returned message slice comes
// from the sink (for a collecting sink it is the complete transcript; for
// a staging sink it omits result-event content).
func (p *codexProvider) parseCodexSessionSnapshotStreaming(
	ctx context.Context, path, machine string,
	includeExec bool,
	snapshot codexRolloutSnapshot,
	sink CodexSessionSink,
) (*parser.ParsedSession, []parser.ParsedMessage, parser.CodexCursorState, bool, []byte, string, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
	}
	// The tee hashes decoded bytes; the snapshot separately hashes the source.
	f, info := snapshot.File, snapshot.Source
	tee := newCodexHashAnchorTee(snapshot.Reader)
	lr := parser.NewLineReaderContext(ctx, tee, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	b := newCodexSessionBuilder(
		p.spec.agent, includeExec, p.parentTurnResolver(ctx, path), sink,
	)
	fileSessionID := parser.CodexSessionUUIDFromFilename(filepath.Base(path))
	malformedLines := 0

	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
		}
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			// A writer may leave its final JSON record incomplete while the
			// session is live. Count terminated malformed records, and count an
			// unterminated tail only when the caller owns a stable snapshot.
			if lr.Terminated || p.Config.StableSourceSnapshots {
				malformedLines++
			}
			for _, rec := range parser.RecoverTrailingJSONObjects(line) {
				if !codexAllowRecoveredLine(rec, b.sessionID, fileSessionID) {
					continue
				}
				skip, err := b.processLine(ctx, rec)
				if err != nil {
					return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
				}
				if skip {
					return nil, nil, parser.CodexCursorState{}, false, nil, "", "", nil
				}
			}
			continue
		}
		skip, err := b.processLine(ctx, line)
		if err != nil {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
		}
		if skip {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "", nil
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil,
			parser.CodexCursorState{}, false, nil, "", "",
			fmt.Errorf("reading codex %s: %w", path, err)
	}

	if err := b.flushPendingAgentResultsContext(ctx); err != nil {
		return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
	}
	b.sink.Finalize()
	b.refreshPendingCallPositions()
	msgs := b.sink.Messages()
	seed := b.CodexCursorState
	inode, device := parser.SourceFileIdentityForFile(f, info)
	changeTime, _ := parser.CodexIndexChangeTimeForFile(f, info)
	safe := false
	// Fork usage boundaries and parent history are needed until the first
	// count is classified. An active replay gate also needs a prefix rescan.
	// Compressed source sizes are not offsets into decoded bytes either.
	if !snapshot.Compressed && !b.ForkGate.Active && (b.historyBase == "" || b.forkedFromID == "" || b.LastTokenCountSeen) && !b.PendingCallsOverflow && !b.checkpointUnsafe {
		if safeCheck, safeErr := codexSafeResumeOffsetFile(
			f, info.Size(),
		); safeErr == nil && safeCheck {
			safe = true
			p.cursorCache.Put(
				path,
				info.Size(),
				inode,
				device,
				seed,
			)
		}
	}

	sessionID := b.sessionID
	titleKey := b.sessionID
	parentSessionID, relationshipType := b.parentSessionID, b.relationshipType
	if pageID, pageParent, ok := codexRevertPage(
		path, codexRevertPageThreadID(
			parser.CodexSessionUUIDFromFilename(filepath.Base(path)),
			b.sessionID, b.metaSessionID,
		), b.historyBase, b.forkedFromID, b.forkBaseInherited,
	); ok {
		sessionID = pageID
		titleKey = pageID
		parentSessionID, relationshipType = pageParent, parser.RelContinuation
	}
	// Keep the rollout ID even if new messages arrive without a header.
	if sessionID == "" {
		sessionID = parser.CodexSessionUUIDFromFilename(filepath.Base(path))
	}
	if sessionID == "" {
		sessionID = parser.CodexRolloutStem(filepath.Base(path))
	}
	sessionID = "codex:" + sessionID

	userCount := 0
	for i, m := range msgs {
		if err := parser.ContextErrEvery(ctx, i); err != nil {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
		}
		if m.Role == parser.RoleUser && !m.IsSystem && m.SourceSubtype != parser.SourceSubtypeToolResult && m.Content != "" {
			userCount++
		}
	}

	// The session records the rollout as it is on disk, so a later pass that
	// stats an unchanged compressed file finds it fresh.
	mtime := snapshot.Source.ModTime().UnixNano()
	if p.spec.agent == parser.AgentCodex {
		// Include session_index.jsonl mtime so Codex renames trigger a re-parse.
		mtime = p.sources.metadata.EffectiveMtime(path, mtime)
	}

	sessionName := ""
	sessionNamePresent := false
	if p.spec.agent == parser.AgentCodex {
		sessionName, sessionNamePresent, _ = p.sources.metadata.ReadThreadName(path, titleKey)
	}
	if !sessionNamePresent && sessionName == "" && b.firstMessage == "" &&
		b.relationshipType == parser.RelSubagent {
		sessionName = codexAgentPathLeaf(b.AgentPath)
	}

	recordedLabel := ""
	if p.spec.agent == parser.AgentCodex {
		var err error
		recordedLabel, err = CodexRecordedLabel(ctx, path)
		if err != nil {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
		}
		label := recordedLabel
		if label == "" {
			label = CodexSourceLabelForRoots(p.sources.roots, path)
		}
		if label != "" {
			b.project = label
		}
		if (label != "" || parser.CodexRunHome(path) != "") && b.sessionKind == parser.SessionKindNonInteractive && b.relationshipType == "" {
			b.sessionKind = parser.SessionKindRoborev
		}
	}

	sess := &parser.ParsedSession{
		RecordedProject:    recordedLabel != "",
		ID:                 sessionID,
		Project:            b.project,
		Machine:            machine,
		Agent:              parser.AgentCodex,
		ParentSessionID:    parentSessionID,
		RelationshipType:   relationshipType,
		SessionKind:        b.sessionKind,
		Cwd:                b.Cwd,
		StartCwd:           b.startCwd,
		GitBranch:          b.gitBranch,
		GitRemote:          b.gitRemote,
		FirstMessage:       b.firstMessage,
		SessionName:        sessionName,
		SessionNamePresent: sessionNamePresent,
		MalformedLines:     malformedLines + lr.SkippedLines(),
		StartedAt:          b.startedAt,
		EndedAt:            b.endedAt,
		MessageCount:       len(msgs),
		UserMessageCount:   userCount,
		TerminationStatus:  classifyCodexTermination(b.LastTaskEvent),
		LaunchedRuns:       b.finishLaunchedRuns(),
		File: parser.FileInfo{
			Path:       path,
			Size:       snapshot.Source.Size(),
			Mtime:      mtime,
			Inode:      int64(inode),
			Device:     int64(device),
			ChangeTime: changeTime,
		},
	}

	if b.ForkGate.LineagePositive {
		sess.CodexFork = &parser.CodexForkInfo{ParentID: b.ForkGate.ParentSessionID, Resolved: b.ForkGate.ResolvedOnce, ParentTurns: b.parentHistory.turnIDs, TurnContexts: b.sourceTurnContexts, InheritedUsage: b.inheritedUsage}
	}
	if err := parser.AccumulateMessageTokenUsageContext(ctx, sess, msgs); err != nil {
		return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
	}
	// A complete source hash is useful even when continuation state cannot
	// fit a checkpoint or the snapshot ends in a partial JSONL record.
	fullHash, err := tee.HashDigest()
	if err != nil {
		return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
	}
	sess.File.Hash = fullHash
	if snapshot.Compressed {
		// The session records the compressed file's own hash, which is what
		// Fingerprint computes for the path on every later pass.
		sess.File.Hash, err = snapshot.sourceHash(ctx)
		if err != nil {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "", err
		}
	}

	var hashState []byte
	var anchorDigest string
	if safe {
		state, err := tee.HashState()
		if err != nil {
			return nil, nil, parser.CodexCursorState{}, false, nil, "", "",
				fmt.Errorf("capturing codex hash state %s: %w", path, err)
		}
		hashState = state
		anchorDigest = tee.AnchorDigest()
	}

	return sess, msgs, seed, safe, hashState, anchorDigest,
		b.ForkGate.RetryReason(), nil
}

// CodexSessionIndexTitles returns the session UUID to thread-title map from
// a Codex session_index.jsonl file, or nil when it cannot be read. The
// underlying read is cached by path, mtime, and size.
func CodexSessionIndexTitles(indexPath string) map[string]string {
	titles, err := loadCodexSessionIndex(indexPath)
	if err != nil {
		return nil
	}
	return titles
}

// EvictCodexSessionIndex removes one cached session_index.jsonl entry. Callers
// use it when an explicit change event makes the sidecar stat tuple insufficient
// and when transient hydrated indexes should not outlive their parse.
func EvictCodexSessionIndex(indexPath string) {
	codexSessionIndexCache.mu.Lock()
	delete(codexSessionIndexCache.entries, indexPath)
	codexSessionIndexCache.mu.Unlock()
}

// EvictAllCodexSessionIndexes removes every cached session_index.jsonl entry.
// Watcher overflow recovery uses this before a force-reverification pass,
// because the individual index paths that changed were deliberately coalesced.
func EvictAllCodexSessionIndexes() {
	codexSessionIndexCache.mu.Lock()
	clear(codexSessionIndexCache.entries)
	codexSessionIndexCache.mu.Unlock()
}

// EvictCodexSessionIndexForSession removes the cached sidecar associated with
// one Codex transcript. Explicit full-parse callers use this when an external
// event says the sidecar changed even if its stat tuple did not.
func EvictCodexSessionIndexForSession(sessionPath string) {
	for _, indexPath := range (CodexMetadata{}).IndexPaths(sessionPath) {
		EvictCodexSessionIndex(indexPath)
	}
}

// LookupCodexThreadName returns the current Codex thread name for a session
// from the session_index.jsonl file next to the session root.
func LookupCodexThreadName(sessionPath, sessionID string) string {
	name, _ := LookupCodexThreadNameEntry(sessionPath, sessionID)
	return name
}

// LookupCodexThreadNameEntry returns the session_index.jsonl title for the
// session and whether the index actually holds an entry for it. A missing or
// unreadable index, or an index without this session, reports ok=false so
// callers can distinguish "renamed to empty" from "no rename signal at all" —
// modern Codex releases no longer write session_index.jsonl.
func LookupCodexThreadNameEntry(
	sessionPath, sessionID string,
) (string, bool) {
	name, ok, _ := ReadCodexThreadNameEntry(sessionPath, sessionID)
	return name, ok
}

// ReadCodexThreadNameEntry returns the session_index.jsonl title for the
// session, whether the index holds an entry, and any read or scan failure.
// A missing index is a verified absence and returns no error; modern Codex
// releases no longer create this file. Callers that persist freshness state
// use the error to distinguish that normal absence from a transient failure.
func ReadCodexThreadNameEntry(sessionPath, sessionID string) (string, bool, error) {
	return (CodexMetadata{}).ReadThreadName(sessionPath, sessionID)
}

// VerifyCodexSessionIndex reports whether the title index associated with a
// rollout was read successfully or confirmed absent. It preserves non-ENOENT
// failures so callers cannot persist a freshness digest for unchecked title
// metadata.
func VerifyCodexSessionIndex(sessionPath string) error { return (CodexMetadata{}).Verify(sessionPath) }

// CodexEffectiveMtime returns the effective mtime for a Codex session file,
// incorporating session_index.jsonl so renames invalidate the cache.
func CodexEffectiveMtime(sessionPath string, fileMtime int64) int64 {
	return (CodexMetadata{}).EffectiveMtime(sessionPath, fileMtime)
}

// CodexSessionIndexPath returns the local session_index.jsonl path associated
// with a Codex transcript, or an empty string when the transcript is outside a
// recognized Codex session directory.
func CodexSessionIndexPath(sessionPath string) string {
	return parser.CodexSessionIndexPath(sessionPath)
}

func loadCodexSessionIndex(indexPath string) (map[string]string, error) {
	info, err := os.Stat(indexPath)
	if err != nil {
		return nil, err
	}

	mtime := info.ModTime().UnixNano()
	size := info.Size()
	changeTime, changeTimeOkay := parser.CodexIndexChangeTime(indexPath, info)

	codexSessionIndexCache.mu.Lock()
	if entry, ok := codexSessionIndexCache.entries[indexPath]; ok &&
		entry.mtime == mtime && entry.size == size &&
		(!changeTimeOkay ||
			(entry.changeTimeOkay && entry.changeTime == changeTime)) {
		codexSessionIndexCache.mu.Unlock()
		return entry.titles, nil
	}
	codexSessionIndexCache.mu.Unlock()

	f, err := os.Open(indexPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	titles, err := ParseCodexSessionIndexTitles(f)
	if err != nil {
		return nil, err
	}

	codexSessionIndexCache.mu.Lock()
	codexSessionIndexCache.entries[indexPath] = codexSessionIndexEntry{
		mtime:          mtime,
		size:           size,
		changeTime:     changeTime,
		changeTimeOkay: changeTimeOkay,
		titles:         titles,
	}
	codexSessionIndexCache.mu.Unlock()

	return titles, nil
}

// ParseCodexSessionIndexTitles reads a Codex session_index.jsonl stream and
// returns session UUIDs mapped to their thread titles. Explicit blank titles
// remain present so callers can distinguish them from absent entries.
func ParseCodexSessionIndexTitles(r io.Reader) (map[string]string, error) {
	titles := make(map[string]string)
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 64*1024), parser.MaxLineSize)
	for s.Scan() {
		line := s.Text()
		if !parser.ValidJSONText(line) {
			continue
		}
		id := gjson.Get(line, "id").Str
		threadName := gjson.Get(line, "thread_name")
		if id == "" || !threadName.Exists() {
			continue
		}
		titles[strings.Clone(id)] = strings.Clone(strings.TrimSpace(threadName.Str))
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	return titles, nil
}

// classifyCodexTermination maps the most recent task lifecycle
// event seen on a Codex session file to a TerminationStatus.
// Codex emits explicit task_started / task_complete / turn_aborted
// events, so the classification is unambiguous when any are
// present. Returns "" (unknown) for files where no task event
// was seen — typically very short or malformed sessions.
func classifyCodexTermination(lastTaskEvent string) parser.TerminationStatus {
	switch lastTaskEvent {
	case "task_complete":
		return parser.TerminationAwaitingUser
	case "task_started", "turn_aborted":
		// task_started without a matching task_complete after
		// means the agent was mid-turn when the file last
		// flushed — treat the same as an orphan tool call.
		// turn_aborted means the user interrupted; same shape.
		return parser.TerminationToolCallPending
	}
	return ""
}

// codexIncrementalSeed carries the builder state recovered from the
// already-parsed prefix [0, offset) of a Codex JSONL file so an
// incremental parse resumes with the same view a full parse would
// have at that offset: the current model, the re-emitted-prompt
// dedup state, task lifecycle marker, and the fork replay gate (#643).
type codexIncrementalSeed struct {
	parser.CodexCursorState
	// A prefix scan may need more unresolved calls than a persisted cursor
	// can retain. This map lives only through that parse, never in the cache.
	overflowPendingCalls map[string]parser.CodexPendingToolCall
}

// seedCodexIncrementalState scans a Codex JSONL prefix [0, offset)
// and mirrors processLine's dispatch: every turn_context overwrites
// the model (including empty strings), user messages feed the
// re-emitted-prompt dedup exactly as handleResponseItem would, and
// the fork gate arms/opens on the same lines as a full parse. A gate
// still active at the end of the scan means the stored offset landed
// inside the replayed parent history of a forked rollout, so the
// incremental parse must keep suppressing appended replay lines.
func (p *codexProvider) seedCodexIncrementalState(ctx context.Context,
	path string, offset int64,
) (codexIncrementalSeed, error) {
	f, err := os.Open(path)
	if err != nil {
		return codexIncrementalSeed{}, fmt.Errorf(
			"open codex prefix %s: %w", path, err,
		)
	}
	defer f.Close()
	seed, err := seedCodexIncrementalStateFromReaderForFile(ctx, p.spec.agent,
		io.LimitReader(f, offset),
		p.parentTurnResolver(ctx, path),
		parser.CodexSessionUUIDFromFilename(filepath.Base(path)),
	)
	if err != nil {
		return codexIncrementalSeed{}, fmt.Errorf(
			"read codex prefix %s: %w", path, err,
		)
	}
	return seed, nil
}

func seedCodexIncrementalStateFromReader(ctx context.Context, agent parser.AgentType,
	r io.Reader,
	resolveParentTurns codexParentTurnResolver,
) (codexIncrementalSeed, error) {
	return seedCodexIncrementalStateFromReaderForFile(ctx, agent, r, resolveParentTurns, "")
}

func seedCodexIncrementalStateFromReaderForFile(ctx context.Context, agent parser.AgentType,
	r io.Reader,
	resolveParentTurns codexParentTurnResolver,
	fileSessionID string,
) (codexIncrementalSeed, error) {
	sink := newCodexSeedSink()
	b := newCodexSessionBuilder(
		agent, false, resolveParentTurns, sink,
	)
	lr := parser.NewLineReaderContext(ctx, r, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			for _, rec := range parser.RecoverTrailingJSONObjects(line) {
				if !codexAllowRecoveredLine(rec, b.sessionID, fileSessionID) {
					continue
				}
				if _, err := b.processLine(ctx, rec); err != nil {
					return codexIncrementalSeed{}, err
				}
			}
			continue
		}
		if _, err := b.processLine(ctx, line); err != nil {
			return codexIncrementalSeed{}, err
		}
	}
	if err := lr.Err(); err != nil {
		return codexIncrementalSeed{}, err
	}
	if err := b.flushPendingAgentResultsContext(ctx); err != nil {
		return codexIncrementalSeed{}, err
	}
	if b.checkpointUnsafe {
		return codexIncrementalSeed{}, parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "unsafe checkpoint")
	}
	// Recorded boundaries and parent history are needed for the first child
	// count. Counts seen during replay are cleared when the gate opens.
	if b.historyBase != "" && b.forkedFromID != "" && (!b.LastTokenCountSeen || b.ForkGate.Active) {
		return codexIncrementalSeed{}, parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "Codex fork source")
	}
	if sink.hadReservation {
		// ReserveOrdinal may later be claimed without materializing a message,
		// so a constant-memory prefix scan cannot prove final coordinates.
		// Keep the cursor usable for other continuation state while forcing a
		// full parse if a later tail needs one of these pending targets.
		b.ClearPendingCallPositions()
		for id, pending := range b.overflowPendingCalls {
			pending.PositionKnown = false
			b.overflowPendingCalls[id] = pending
		}
	}
	return b.incrementalSeed(), nil
}

// CodexTranscriptConsumedSize returns the byte offset after the last complete,
// valid JSON line in a Codex transcript. Bytes after this offset are ignored by
// the Codex JSONL parser, so partial trailing writes are not part of the parsed
// source snapshot.
func CodexTranscriptConsumedSize(path string) (int64, error) {
	consumed, err := readCodexJSONLFrom(path, 0, func(line string) {})
	if errors.Is(err, parser.ErrCodexIncrementalNeedsFullParse) {
		return consumed, nil
	}
	return consumed, err
}

// readCodexJSONLFrom is the Codex-specific conservative tail reader. Codex may
// expose syntactically valid JSON before the writer appends its record newline;
// such an EOF record requires a full-parse fallback and is never staged as a
// safe continuation cursor.
func readCodexJSONLFrom(
	path string,
	offset int64,
	fn func(line string),
) (consumed int64, err error) {
	return readCodexJSONLFromContext(
		context.Background(), path, offset, fn,
	)
}

func readCodexJSONLFromContext(
	ctx context.Context,
	path string,
	offset int64,
	fn func(line string),
) (consumed int64, err error) {
	return readCodexJSONLFromPositionContext(ctx, path, offset, func(line string, _ int64) { fn(line) })
}

type codexJSONLReadMode int

const (
	// codexReadOffsetProbe stops conservatively at unterminated valid/recoverable
	// EOF records while recovering terminated malformed lines.
	codexReadOffsetProbe codexJSONLReadMode = iota
	// codexReadIncremental requests a full-parse fallback on any unterminated
	// valid/recoverable EOF record or recoverable malformed line.
	codexReadIncremental
	// codexReadFullHistory processes all valid and recovered records, including
	// an unterminated final record, for full parent-history scans.
	codexReadFullHistory
)

func readCodexJSONLFromPositionContext(
	ctx context.Context,
	path string,
	offset int64,
	fn func(line string, end int64),
) (consumed int64, err error) {
	return readCodexJSONLFromPositionWithMode(ctx, path, offset, codexReadOffsetProbe, fn)
}

func readCodexJSONLFromPositionWithMode(
	ctx context.Context,
	path string,
	offset int64,
	mode codexJSONLReadMode,
	fn func(line string, end int64),
) (consumed int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	snapshot, err := openCodexRollout(ctx, path)
	if err != nil {
		return 0, err
	}
	defer snapshot.Close()
	if snapshot.Compressed && offset != 0 {
		return 0, fmt.Errorf("read %s: a compressed rollout has no byte offset %d", path, offset)
	}
	if snapshot.Compressed {
		consumed, err = readCodexJSONLReaderPositionContext(ctx, snapshot.Reader, mode, fn)
		if err != nil && !errors.Is(err, parser.ErrCodexIncrementalNeedsFullParse) {
			return consumed, err
		}
		// An unfinished JSONL tail can stop the scan before a deferred
		// checksum error. Finish this decoder to validate the whole frame.
		if _, decodeErr := io.Copy(io.Discard, ctxio.Reader{Context: ctx, Reader: snapshot.Reader}); decodeErr != nil {
			return consumed, decodeErr
		}
		return consumed, err
	}
	if offset < 0 || snapshot.Source.Size() < offset {
		return 0, fmt.Errorf("invalid codex JSONL section [%d,%d)", offset, snapshot.Source.Size())
	}
	return readCodexJSONLReaderPositionContext(ctx, io.NewSectionReader(snapshot.File, offset, snapshot.Source.Size()-offset), mode, fn)
}

// readCodexJSONLSectionContext applies the conservative Codex JSONL rules to
// the exact byte range [offset, limit). A SectionReader makes the captured
// limit a real EOF even if the underlying descriptor has since grown.
func readCodexJSONLSectionContext(
	ctx context.Context,
	f *os.File,
	offset int64,
	limit int64,
	fn func(line string),
) (consumed int64, err error) {
	if offset < 0 || limit < offset {
		return 0, fmt.Errorf(
			"invalid codex JSONL section [%d,%d)", offset, limit,
		)
	}
	section := io.NewSectionReader(f, offset, limit-offset)
	return readCodexJSONLReaderPositionContext(ctx, section, codexReadIncremental, func(line string, _ int64) { fn(line) })
}

func readCodexJSONLReader(
	r io.Reader,
	fn func(line string),
) (consumed int64, err error) {
	return readCodexJSONLReaderContext(
		context.Background(), r, fn,
	)
}

func readCodexJSONLReaderContext(
	ctx context.Context,
	r io.Reader,
	fn func(line string),
) (consumed int64, err error) {
	return readCodexJSONLReaderPositionContext(ctx, r, codexReadOffsetProbe, func(line string, _ int64) { fn(line) })
}

func readCodexJSONLReaderPositionContext(
	ctx context.Context,
	r io.Reader,
	mode codexJSONLReadMode,
	fn func(line string, end int64),
) (consumed int64, err error) {
	lr := parser.NewLineReaderContext(ctx, r, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		if err := ctx.Err(); err != nil {
			return consumed, err
		}
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !lr.Terminated && mode != codexReadFullHistory {
			if gjson.Valid(line) || len(parser.RecoverTrailingJSONObjects(line)) > 0 {
				return consumed, parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "unterminated JSON record")
			}
			break
		}
		if gjson.Valid(line) {
			fn(line, lr.BytesRead)
			consumed = lr.BytesRead
		} else if recovered := parser.RecoverTrailingJSONObjects(line); len(recovered) > 0 {
			if mode == codexReadIncremental {
				return consumed, parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "recoverable malformed JSON record")
			}
			for _, rec := range recovered {
				fn(rec, lr.BytesRead)
			}
			consumed = lr.BytesRead
		}
	}
	return consumed, lr.Err()
}

// codexAllowRecoveredLine rejects recovered session_meta records whose session
// ID does not match the rollout's filename owner before a session ID has been
// established, so a copied parent session_meta trailing a cut-off first header
// cannot hijack another session's identity. Once b.sessionID is established,
// foreign session_meta records are passed through to ForkGate so copied parent
// replay is suppressed. Revert-page filenames ("<thread>_<rollout>") match
// session_meta records carrying their owning "<thread>" ID.
func codexAllowRecoveredLine(rec, currentSessionID, fileSessionID string) bool {
	if gjson.Get(rec, "type").Str != codexTypeSessionMeta {
		return true
	}
	if currentSessionID != "" {
		return true
	}
	payload := gjson.Get(rec, "payload")
	id := strings.TrimSpace(payload.Get("id").Str)
	if id == "" || fileSessionID == "" {
		return false
	}
	if id == fileSessionID {
		return true
	}
	metaSessionID := strings.TrimSpace(payload.Get("session_id").Str)
	threadID := codexRevertPageThreadID(fileSessionID, id, metaSessionID)
	return threadID != "" && parser.CodexThreadIDFromSessionKey(fileSessionID) == threadID
}

// codexSafeResumeOffset checks in O(1) that offset starts at a physical line
// boundary. Offset zero is always safe; every nonzero offset must immediately
// follow a newline byte.
func codexSafeResumeOffset(path string, offset int64) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return codexSafeResumeOffsetFile(f, offset)
}

func codexSafeResumeOffsetFile(f *os.File, offset int64) (bool, error) {
	if offset == 0 {
		return true, nil
	}
	if offset < 0 {
		return false, nil
	}
	var previous [1]byte
	if _, err := f.ReadAt(previous[:], offset-1); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	return previous[0] == '\n', nil
}

type codexIncrementalParseResult struct {
	messages            []parser.ParsedMessage
	toolCallUpdates     []parser.ParsedToolCallUpdate
	messageUsageUpdates []parser.ParsedMessageTokenUsageUpdate
	endedAt             time.Time
	consumedBytes       int64
	initialCursor       parser.CodexCursorState
	cursor              parser.CodexCursorState
	inode               uint64
	device              uint64
}

// parseSessionFromDetailed parses only new lines from a Codex JSONL file. It
// resumes from an exact cached cursor when one exists and otherwise reconstructs
// the same state by scanning the prefix. A successful result carries the exact
// cursor the provider may stage at offset+consumed; the prior offset remains
// eligible until the caller persists the new offset.
func (p *codexProvider) parseSessionFromDetailed(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
) (codexIncrementalParseResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return codexIncrementalParseResult{}, fmt.Errorf(
			"open codex %s: %w", path, err,
		)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return codexIncrementalParseResult{}, fmt.Errorf(
			"stat codex %s: %w", path, err,
		)
	}
	return p.parseSessionFromSnapshot(ctx,
		path, offset, startOrdinal, includeExec, f, info, info.Size(), true, codexStoredUsageTargets{},
	)
}

func (p *codexProvider) parseSessionFromSnapshot(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
	f *os.File,
	info os.FileInfo,
	limit int64,
	prefixReserved bool,
	targets codexStoredUsageTargets,
) (codexIncrementalParseResult, error) {
	return p.parseSessionFromWithSources(ctx,
		path,
		offset,
		startOrdinal,
		includeExec,
		info,
		func(fn func(string)) (int64, error) {
			return readCodexJSONLSectionContext(ctx, f, offset, limit, fn)
		},
		func() (codexIncrementalSeed, error) {
			if !prefixReserved {
				return codexIncrementalSeed{}, parser.ErrIncrementalPrefixNotReserved
			}
			return seedCodexIncrementalStateFromReaderForFile(ctx, p.spec.agent,
				io.NewSectionReader(f, 0, offset),
				p.parentTurnResolver(ctx, path),
				parser.CodexSessionUUIDFromFilename(filepath.Base(path)),
			)
		},
		targets,
	)
}

// parseSessionFromCheckpoint is parseSessionFromSnapshot with the committed
// prefix's continuation state supplied from a persisted checkpoint instead
// of a prefix rescan.
func (p *codexProvider) parseSessionFromCheckpoint(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
	f *os.File,
	info os.FileInfo,
	limit int64,
	seed parser.CodexCursorState,
	targets codexStoredUsageTargets,
) (codexIncrementalParseResult, error) {
	return p.parseSessionFromWithSources(ctx,
		path,
		offset,
		startOrdinal,
		includeExec,
		info,
		func(fn func(string)) (int64, error) {
			return readCodexJSONLSectionContext(ctx, f, offset, limit, fn)
		},
		func() (codexIncrementalSeed, error) {
			return codexIncrementalSeed{CodexCursorState: seed}, nil
		},
		targets,
	)
}

func (p *codexProvider) parseSessionFromWithReader(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
	readLines func(string, int64, func(string)) (int64, error),
) (codexIncrementalParseResult, error) {
	return p.parseSessionFromWithReaders(ctx,
		path,
		offset,
		startOrdinal,
		includeExec,
		readLines,
		p.seedCodexIncrementalState,
	)
}

func (p *codexProvider) parseSessionFromWithReaders(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
	readLines func(string, int64, func(string)) (int64, error),
	readSeed func(context.Context, string, int64) (codexIncrementalSeed, error),
) (codexIncrementalParseResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return codexIncrementalParseResult{}, fmt.Errorf(
			"stat codex %s: %w", path, err,
		)
	}
	return p.parseSessionFromWithSources(ctx,
		path,
		offset,
		startOrdinal,
		includeExec,
		info,
		func(fn func(string)) (int64, error) {
			return readLines(path, offset, fn)
		},
		func() (codexIncrementalSeed, error) {
			return readSeed(ctx, path, offset)
		},
		codexStoredUsageTargets{},
	)
}

type codexStoredUsageTargets struct {
	pending, reasoning *int
	exact              bool
	command            func(string) (*parser.ParsedToolCallPosition, bool, error)
	earlier            func(int) (*int, error)
}

func (p *codexProvider) parseSessionFromWithSources(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
	info os.FileInfo,
	readLines func(func(string)) (int64, error),
	readSeed func() (codexIncrementalSeed, error),
	targets codexStoredUsageTargets,
) (codexIncrementalParseResult, error) {
	inode, device := parser.SourceFileIdentityForPath(path, info)
	cached, cacheHit := p.cursorCache.Get(path, offset, inode, device)
	seed := codexIncrementalSeed{CodexCursorState: cached}
	if !cacheHit {
		var err error
		seed, err = readSeed()
		if err != nil {
			return codexIncrementalParseResult{}, fmt.Errorf(
				"seed codex %s at offset %d: %w",
				path, offset, err,
			)
		}
	}

	b := newCodexSessionBuilder(
		p.spec.agent, includeExec,
		p.parentTurnResolver(ctx, path),
		NewCodexCollectingSink(startOrdinal),
	)
	b.incremental = true
	b.CodexCursorState = seed.CodexCursorState
	b.overflowPendingCalls = seed.overflowPendingCalls
	b.committedUsageTarget = targets.pending
	b.committedReasoningTarget = targets.reasoning
	b.committedUsageExact = targets.exact
	b.storedCommand = targets.command
	b.earlierUsageTarget = targets.earlier
	var fallbackErr error

	consumed, err := readLines(
		func(line string) {
			if fallbackErr != nil {
				return
			}
			lineType := gjson.Get(line, "type").Str
			// A session_meta after the persisted offset can change fork or
			// subagent replay classification. Rebuild the current session
			// authoritatively instead of appending against stale gate state.
			if lineType == codexTypeSessionMeta {
				fallbackErr = parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "new session_meta")
				return
			}
			if b.codexIncrementalNeedsFullParse(line) {
				fallbackErr = parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "subagent event")
				return
			}
			_, fallbackErr = b.processLine(ctx, line)
			if fallbackErr != nil {
				return
			}
			if b.skillNeedsPrompt {
				fallbackErr = parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "skill after stored prompt")
				return
			}
			if b.unattachedTokenUsage {
				fallbackErr = parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "late token count")
				return
			}
		},
	)
	if err != nil {
		return codexIncrementalParseResult{}, fmt.Errorf(
			"reading codex %s from offset %d: %w",
			path, offset, err,
		)
	}
	if fallbackErr != nil {
		return codexIncrementalParseResult{}, fallbackErr
	}

	if err := b.flushPendingAgentResultsContext(ctx); err != nil {
		return codexIncrementalParseResult{}, err
	}
	if b.checkpointUnsafe {
		return codexIncrementalParseResult{}, parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "unsafe checkpoint")
	}
	for _, update := range b.sink.ToolCallUpdates() {
		if !update.TargetKnown {
			return codexIncrementalParseResult{}, parser.NeedsFullParse(parser.ErrCodexIncrementalNeedsFullParse, "tool output for unknown call")
		}
	}
	// Counts fill the newest eligible reply first. The signal maintainer
	// needs the resulting token measurements in transcript order.
	slices.SortFunc(b.messageUsageUpdates, func(a, b parser.ParsedMessageTokenUsageUpdate) int {
		return cmp.Compare(a.Ordinal, b.Ordinal)
	})
	result := codexIncrementalParseResult{
		messages:        b.sink.Messages(),
		toolCallUpdates: b.sink.ToolCallUpdates(),
		messageUsageUpdates: append(
			[]parser.ParsedMessageTokenUsageUpdate(nil), b.messageUsageUpdates...,
		),
		endedAt:       b.endedAt,
		consumedBytes: consumed,
		initialCursor: seed.CodexCursorState,
		cursor:        b.CodexCursorState,
		inode:         inode,
		device:        device,
	}
	return result, nil
}

// parseSessionFrom preserves the legacy test-helper and parser signature while
// the provider facade consumes the detailed cursor result internally.
func (p *codexProvider) parseSessionFrom(ctx context.Context,
	path string,
	offset int64,
	startOrdinal int,
	includeExec bool,
) ([]parser.ParsedMessage, time.Time, int64, error) {
	result, err := p.parseSessionFromWithReader(ctx,
		path,
		offset,
		startOrdinal,
		includeExec,
		func(path string, offset int64, fn func(string)) (int64, error) {
			return parser.ReadJSONLFrom(ctx, path, offset, fn)
		},
	)
	if err != nil {
		return nil, time.Time{}, 0, err
	}
	return result.messages, result.endedAt, result.consumedBytes, nil
}

func hasCodexAgentsHeader(content string) bool {
	heading, body, _ := strings.Cut(content, "\n")
	heading = strings.TrimSuffix(heading, "\r")
	return (heading == "# AGENTS.md instructions" ||
		strings.HasPrefix(heading, "# AGENTS.md instructions for ")) &&
		strings.HasPrefix(strings.TrimSpace(body), "<INSTRUCTIONS>")
}

func isCodexSystemMessage(content string) bool {
	trimmed := strings.TrimSpace(content)
	return strings.HasPrefix(content, "<environment_context>") ||
		strings.HasPrefix(content, "<INSTRUCTIONS>") ||
		isCodexTurnAbortedMessage(content) ||
		strings.HasPrefix(trimmed, "<skill>") ||
		isCodexSubagentNotification(content) ||
		isCodexGoalContext(content)
}

// stripCodexRecommendedPlugins removes the plugin-discovery envelope
// that recent Codex versions prepend to the synthetic context item at the
// start of a session. It is called only while looking for the first genuine
// user turn, so a later user message that quotes the envelope is preserved.
func stripCodexRecommendedPlugins(content string) string {
	const (
		openTag  = "<recommended_plugins>"
		closeTag = "</recommended_plugins>"
	)
	start := strings.Index(content, openTag)
	if start < 0 {
		return content
	}
	relativeEnd := strings.Index(content[start+len(openTag):], closeTag)
	if relativeEnd < 0 {
		return content
	}
	end := start + len(openTag) + relativeEnd + len(closeTag)
	prefix := content[:start]
	suffix := strings.TrimLeft(content[end:], "\r\n")
	if strings.TrimSpace(prefix) == "" {
		return suffix
	}
	return prefix + suffix
}

// stripCodexSystemPrefix removes complete synthetic envelopes from the
// start of a user text block. A genuine prompt may follow an injected
// envelope in the same block, so only text through the first matching close
// tag is removed.
func stripCodexSystemPrefix(content string) string {
	for {
		trimmed := strings.TrimLeft(content, "\r\n")
		var closeTag string
		switch {
		case hasCodexAgentsHeader(trimmed):
			closeTag = "</INSTRUCTIONS>"
		case strings.HasPrefix(trimmed, "<environment_context>"):
			closeTag = "</environment_context>"
		case strings.HasPrefix(trimmed, "<INSTRUCTIONS>"):
			closeTag = "</INSTRUCTIONS>"
		default:
			return content
		}

		_, after, ok := strings.Cut(trimmed, closeTag)
		if !ok {
			return content
		}
		content = strings.TrimLeft(after, "\r\n")
	}
}

// isCodexGoalContext reports whether content is a Codex /goal
// continuation envelope. These are harness-injected as role=user
// records to keep the model working toward an active thread goal, but
// they are not user-authored turns and should be treated as system
// content. Current sessions wrap the body in
// <codex_internal_context source="goal">; older sessions used
// <goal_context>. Detection is scoped to the structured wrapper (and,
// for the modern form, the goal source specifically) so that other
// internal-context envelopes and real user messages quoting the goal
// text are left untouched.
func isCodexGoalContext(content string) bool {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "<goal_context>") {
		return true
	}
	if strings.HasPrefix(trimmed, "<codex_internal_context") {
		openTag, _, ok := strings.Cut(trimmed, ">")
		return ok && codexGoalContextSourceAttrRe.MatchString(openTag)
	}
	return false
}

func isCodexTurnAbortedMessage(content string) bool {
	return strings.HasPrefix(
		strings.TrimSpace(content),
		"<turn_aborted>",
	)
}

func isCodexSubagentNotification(content string) bool {
	return strings.HasPrefix(
		strings.TrimSpace(content),
		"<subagent_notification>",
	)
}

func codexIncrementalNeedsFullParse(line string) bool {
	b := newCodexSessionBuilder(
		parser.AgentCodex, false, nil,
		NewCodexCollectingSink(0),
	)
	return b.codexIncrementalNeedsFullParse(line)
}

func (b *codexSessionBuilder) codexIncrementalNeedsFullParse(
	line string,
) bool {
	switch gjson.Get(line, "type").Str {
	case codexTypeEventMsg:
		payload := gjson.Get(line, "payload")
		switch payload.Get("type").Str {
		case "collab_agent_spawn_end", "thread_rolled_back":
			return true
		case "sub_agent_activity":
			return payload.Get("kind").Str == "started"
		default:
			return false
		}
	case codexTypeResponseItem:
	default:
		return false
	}

	return b.codexResponseItemNeedsFullParse(gjson.Get(line, "payload"))
}

func (b *codexSessionBuilder) codexResponseItemNeedsFullParse(payload gjson.Result) bool {
	switch payload.Get("type").Str {
	case "local_shell_call":
		return parser.LaunchedRunID(codexLocalShellInput(payload.Get("action.command")), "") != ""
	case "function_call", "custom_tool_call":
		name := payload.Get("name").Str
		// Only a full parse records launched runs on the session.
		if parser.NormalizeToolCategory(name) == "Bash" && parser.LaunchedRunID(extractCodexInputJSON(payload), "") != "" {
			return true
		}
		if !isCodexWaitAgentCall(name) {
			return false
		}
		args, _ := parser.ParseCodexFunctionArgs(payload)
		return !isCodexExecCellWait(name, args)
	case "function_call_output", "custom_tool_call_output":
		output, raw := parseCodexFunctionOutput(payload, b.agent)
		if isCodexSubagentFunctionOutput(output) || parser.HasLaunchedOutputID(codexOutputText(output, raw)) {
			return true
		}
		if strings.TrimSpace(raw) == "" {
			return false
		}
		name := b.toolCallNameForOutput(payload.Get("call_id").Str)
		return name == "" || name == "spawn_agent" ||
			(isCodexWaitAgentCall(name) && output.Get("status").IsObject())
	default:
		role := payload.Get("role").Str
		if role != "user" {
			return false
		}
		agentID, _, text := parseCodexSubagentNotification(
			extractCodexContent(payload),
		)
		return agentID != "" && text != ""
	}
}

// ApplyPatchSection returns all sections naming file, including moves to it.
func ApplyPatchSection(patch, file string) string {
	lines := strings.Split(patch, "\n")
	var sections []string
	start := -1
	matches := false
	end := len(lines)
	for i, line := range lines {
		if line == "*** End Patch" {
			end = i
			break
		}
	}
	parser.ForEachPatchHeader(lines[:end], func(i int, section bool, name string) bool {
		if section {
			if start >= 0 && matches {
				sections = append(sections, strings.Join(lines[start:i], "\n"))
			}
			start = i
			matches = name == file
		} else if start >= 0 && name == file {
			matches = true
		}
		return true
	})
	if start >= 0 && matches {
		section := strings.Join(lines[start:end], "\n")
		if end == len(lines) {
			section = strings.TrimRight(section, "\n")
		}
		sections = append(sections, section)
	}
	return strings.Join(sections, "\n")
}
