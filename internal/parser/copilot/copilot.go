package copilot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"go.yaml.in/yaml/v4"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/timeutil"
)

// Copilot JSONL event types.
const (
	copilotEventSessionStart    = "session.start"
	copilotEventUserMessage     = "user.message"
	copilotEventAssistantMsg    = "assistant.message"
	copilotEventToolStart       = "tool.execution_start"
	copilotEventToolComplete    = "tool.execution_complete"
	copilotEventAssistantReason = "assistant.reasoning"
	copilotEventModelChange     = "session.model_change"
	copilotEventSessionShutdown = "session.shutdown"
	copilotEventUsageRecord     = "session.usage_record"
	copilotEventSubagentStarted = "subagent.started"
	copilotEventSkillInvoked    = "skill.invoked"
	copilotEventSkillInvokedRef = "skill.invoked_ref"
	copilotEventJournalLink     = "session.journal_link"

	maxCopilotJournalChain       = 64
	maxCopilotInMemoryChainBytes = 4 << 20 // 4 MiB before spilling rotated segments to temp spool
	copilotUnownedStoreColumns   = "'', 0"
)

var copilotUsageBasedPricingStartedAt = time.Date(
	2026, time.June, 1, 0, 0, 0, 0, time.UTC,
)

type copilotRequest struct {
	parser.ParsedUsageEvent
	eventID        string
	messagesBefore int
	agentID        string
	nanoAIU        int64
	unattributed   bool
}

type copilotCharge struct {
	end       int
	total     money.Money
	hasModels bool
}

type copilotSessionBuilder struct {
	charges                  []copilotCharge
	pendingSkills            []parser.SkillInvocation
	children                 map[string]*copilotSessionBuilder
	skillCompleteEvents      map[string]string
	launchCallID             string
	name                     string
	nanoAIU                  int64
	messages                 []parser.ParsedMessage
	usageEvents              []parser.ParsedUsageEvent
	usageRecords             []copilotRequest
	uncoveredShutdownUsage   []parser.ParsedUsageEvent
	receiptAfterReportedCost bool
	firstMessage             string
	startedAt                time.Time
	endedAt                  time.Time
	sessionID                string
	project                  string
	cwd                      string
	ordinal                  int
	currentModel             string
	shutdownCoveredMessages  int
	usageCoveredAt           time.Time
	fallbackOutput           int
	hasFallbackOutput        bool
	rawShutdownCostMicros    int64
	hasRawShutdownCost       bool
	childRequestCosts        []parser.CopilotChildRequestCost
}

func newCopilotSessionBuilder() *copilotSessionBuilder {
	return &copilotSessionBuilder{
		project: "unknown",
	}
}

// processLine handles a single non-empty, valid JSON line.
func (b *copilotSessionBuilder) processLine(ctx context.Context, line string, incomplete bool) {
	kind := gjson.Get(line, "type").Str
	if kind == copilotEventJournalLink {
		// Journal links are rotation framing metadata, not conversation events;
		// their timestamp must not shift session startedAt/endedAt.
		return
	}

	ts := parser.ParseTimestamp(gjson.Get(line, "timestamp").Str)
	if !ts.IsZero() {
		if b.startedAt.IsZero() || ts.Before(b.startedAt) {
			b.startedAt = ts
		}
		if ts.After(b.endedAt) {
			b.endedAt = ts
		}
	}

	data := gjson.Get(line, "data")
	agentID := gjson.Get(line, "agentId").Str
	// Receipts and shutdowns describe one ledger for the entire file. Choose
	// its source once, before assigning requests to individual conversations.
	if kind == copilotEventSubagentStarted && agentID != "" {
		if b.children == nil {
			b.children = make(map[string]*copilotSessionBuilder)
		}
		if existing := b.children[agentID]; existing != nil {
			if existing.launchCallID == "" {
				existing.launchCallID = data.Get("toolCallId").Str
			}
			if existing.name == "" {
				existing.name = data.Get("agentDisplayName").Str
			}
			if existing.currentModel == "" {
				existing.currentModel = parser.NormalizeCopilotModel(data.Get("model").Str)
			}
			if !ts.IsZero() && (existing.startedAt.IsZero() || ts.Before(existing.startedAt)) {
				existing.startedAt = ts
			}
		} else {
			b.children[agentID] = &copilotSessionBuilder{
				launchCallID: data.Get("toolCallId").Str,
				name:         data.Get("agentDisplayName").Str,
				currentModel: parser.NormalizeCopilotModel(data.Get("model").Str),
				startedAt:    ts,
			}
		}
	} else if incomplete && agentID != "" &&
		kind != copilotEventUsageRecord &&
		kind != copilotEventSessionShutdown &&
		kind != copilotEventSessionStart {
		// When an earlier segment is missing or torn, a subagent's
		// subagent.started event may have been lost. Route events carrying its
		// agentId into an on-demand child builder so child turns and usage
		// never leak into the parent session.
		if b.children == nil {
			b.children = make(map[string]*copilotSessionBuilder)
		}
		if b.children[agentID] == nil {
			b.children[agentID] = &copilotSessionBuilder{
				startedAt: ts,
			}
		}
	}
	if child := b.children[agentID]; child != nil && kind != copilotEventUsageRecord {
		b = child
		if !ts.IsZero() {
			if b.startedAt.IsZero() || ts.Before(b.startedAt) {
				b.startedAt = ts
			}
			if ts.After(b.endedAt) {
				b.endedAt = ts
			}
		}
	}
	switch kind {
	case "session.compaction_complete":
		if data.Get("success").Bool() {
			boundary := parser.CompactBoundary(data.Get("summaryContent").Str, ts)
			boundary.Ordinal = b.ordinal
			boundary.SourceUUID = strings.Clone(gjson.Get(line, "id").Str)
			b.messages = append(b.messages, boundary)
			b.ordinal++
		}
	case copilotEventSessionStart:
		b.handleSessionStart(ctx, data)
	case copilotEventUserMessage:
		b.handleUserMessage(gjson.Get(line, "id").Str, data, ts)
	case copilotEventAssistantMsg:
		b.handleAssistantMessage(gjson.Get(line, "id").Str, data, ts)
	case copilotEventToolStart:
		b.handleToolStart(data, ts)
	case copilotEventToolComplete:
		b.handleToolComplete(gjson.Get(line, "id").Str, data, ts)
	case copilotEventSkillInvoked, copilotEventSkillInvokedRef:
		b.handleSkillInvoked(gjson.Get(line, "parentId").Str, data, ts)
	case copilotEventAssistantReason:
		b.handleAssistantReasoning()
	case copilotEventModelChange:
		if v := data.Get("newModel"); v.Exists() {
			b.currentModel = parser.NormalizeCopilotModel(v.Str)
		}
	case copilotEventUsageRecord:
		if event, ok := copilotTokenUsage(data.Get("usage")); ok {
			event.Source = "usage-record"
			event.Model = parser.NormalizeCopilotModel(data.Get("usage.model").Str)
			event.OccurredAt = parser.TimeString(ts, b.startedAt)
			msgsBefore := len(b.messages)
			if child := b.children[agentID]; child != nil {
				msgsBefore = len(child.messages)
			}
			b.usageRecords = append(b.usageRecords, copilotRequest{
				ParsedUsageEvent: event,
				eventID:          strings.Clone(gjson.Get(line, "id").Str),
				agentID:          agentID,
				messagesBefore:   msgsBefore,
				nanoAIU:          data.Get("usage.copilotUsage.totalNanoAiu").Int(),
			})
			b.receiptAfterReportedCost = true
		}
	case copilotEventSessionShutdown:
		b.handleShutdown(data, ts)
	}
}

func (b *copilotSessionBuilder) handleSessionStart(
	ctx context.Context, data gjson.Result,
) {
	if id := data.Get("sessionId").Str; id != "" {
		b.sessionID = id
	}

	cwd := data.Get("context.cwd").Str
	branch := data.Get("context.branch").Str
	if cwd != "" {
		b.cwd = cwd
		if p := parser.ExtractProjectFromCwdWithBranchContext(
			ctx, cwd, branch,
		); p != "" {
			b.project = p
		}
	}
}

func (b *copilotSessionBuilder) handleUserMessage(
	eventID string, data gjson.Result, ts time.Time,
) {
	content := strings.TrimSpace(data.Get("content").Str)
	if content == "" {
		return
	}
	if isCopilotSyntheticSkillMessage(data, content) {
		return
	}

	if b.firstMessage == "" {
		b.firstMessage = parser.Truncate(
			strings.ReplaceAll(content, "\n", " "), 300,
		)
	}

	b.messages = append(b.messages, parser.ParsedMessage{
		DirectSkills:  b.pendingSkills,
		Ordinal:       b.ordinal,
		Role:          parser.RoleUser,
		Content:       content,
		Timestamp:     ts,
		ContentLength: len(content),
		SourceUUID:    strings.Clone(eventID),
	})
	b.pendingSkills = nil
	b.ordinal++
}

func isCopilotSyntheticSkillMessage(
	data gjson.Result, content string,
) bool {
	source := strings.TrimSpace(data.Get("source").Str)
	if strings.HasPrefix(source, "skill-") {
		return true
	}
	return strings.HasPrefix(content, "<skill-context")
}

func (b *copilotSessionBuilder) handleAssistantMessage(
	eventID string, data gjson.Result, ts time.Time,
) {
	content := strings.TrimSpace(data.Get("content").Str)
	reasoningText := strings.TrimSpace(data.Get("reasoningText").Str)
	hasThinking := reasoningText != ""

	var toolCalls []parser.ParsedToolCall
	data.Get("toolRequests").ForEach(
		func(_, req gjson.Result) bool {
			name := req.Get("name").Str
			if name == "" {
				return true
			}
			args := req.Get("arguments")
			inputJSON := args.Str
			if args.Type != gjson.String && args.Raw != "" {
				inputJSON = args.Raw
			}
			skillName := ""
			if name == "skill" {
				skillName = strings.Clone(strings.TrimSpace(gjson.Get(inputJSON, "skill").Str))
			}
			category := parser.NormalizeToolCategory(name)
			if name == "create" {
				category = "Write"
			}
			call := parser.ParsedToolCall{
				ToolUseID: req.Get("toolCallId").Str,
				ToolName:  name,
				Category:  category,
				InputJSON: inputJSON,
				SkillName: skillName,
			}
			if name == "apply_patch" {
				if paths := parser.ExtractPatchedFiles(inputJSON); len(paths) == 1 {
					call.FilePath = paths[0]
				}
			}
			toolCalls = append(toolCalls, call)
			return true
		},
	)

	hasToolUse := len(toolCalls) > 0

	// Build display content for tool calls.
	displayContent := content
	if hasToolUse && content == "" {
		displayContent = formatCopilotToolCalls(toolCalls)
	}

	// Prepend thinking block when reasoning text is present.
	if hasThinking {
		thinkBlock := "[Thinking]\n" + reasoningText + "\n[/Thinking]"
		if displayContent != "" {
			displayContent = thinkBlock + "\n\n" + displayContent
		} else {
			displayContent = thinkBlock
		}
	}

	if displayContent == "" && !hasToolUse {
		return
	}

	outputTokens := int(data.Get("outputTokens").Int())
	hasOutputTokens := data.Get("outputTokens").Exists()
	model := parser.NormalizeCopilotModel(data.Get("model").Str)
	if model == "" {
		model = b.currentModel
	}

	b.messages = append(b.messages, parser.ParsedMessage{
		DirectSkills:    b.pendingSkills,
		Ordinal:         b.ordinal,
		Role:            parser.RoleAssistant,
		Content:         displayContent,
		Timestamp:       ts,
		HasThinking:     hasThinking,
		HasToolUse:      hasToolUse,
		ContentLength:   len(displayContent),
		ToolCalls:       toolCalls,
		Model:           model,
		OutputTokens:    outputTokens,
		HasOutputTokens: hasOutputTokens,
		SourceUUID:      strings.Clone(eventID),
	})
	b.pendingSkills = nil
	b.ordinal++
}

func (b *copilotSessionBuilder) handleToolStart(
	data gjson.Result, ts time.Time,
) {
	toolCallID := data.Get("toolCallId").Str
	if toolCallID == "" {
		return
	}
	if call := b.appendToolExecutionEvent(toolCallID, "started", "", ts); call == nil {
		// Preserve execution start metadata when the assistant tool call lived
		// in a missing rotated predecessor so truncated-history reconciliation
		// records both started and completed events on the archived tool call.
		b.messages = append(b.messages, parser.ParsedMessage{
			Ordinal:   b.ordinal,
			Role:      parser.RoleUser,
			Timestamp: ts,
			ToolResults: []parser.ParsedToolResult{{
				ToolUseID: toolCallID,
				Source:    "tool_execution",
				Status:    "started",
			}},
		})
		b.ordinal++
	}
}

func (b *copilotSessionBuilder) handleToolComplete(
	eventID string, data gjson.Result, ts time.Time,
) {
	toolCallID := data.Get("toolCallId").Str
	if toolCallID == "" {
		return
	}

	content := copilotResultText(data.Get("result"))
	status := "completed"
	if success := data.Get("success"); success.Exists() && !success.Bool() {
		status = "errored"
		if content == "" {
			content = data.Get("error.message").Str
		}
	}
	call := b.appendToolExecutionEvent(toolCallID, status, content, ts)
	if call != nil && call.ToolName == "skill" && status == "completed" && eventID != "" {
		if b.skillCompleteEvents == nil {
			b.skillCompleteEvents = make(map[string]string)
		}
		b.skillCompleteEvents[strings.Clone(eventID)] = strings.Clone(toolCallID)
	}
	contentLen := len(content)

	// Emit a tool-result-only user message for pairing. When the matching
	// assistant tool call lived in a missing predecessor segment, preserve
	// execution metadata so truncated-history reconciliation can update the
	// archived tool call from started to completed/errored.
	toolRes := parser.ParsedToolResult{
		ToolUseID:     toolCallID,
		ContentLength: contentLen,
		ContentText:   content,
	}
	if call == nil {
		toolRes.Source = "tool_execution"
		toolRes.Status = status
	}
	b.messages = append(b.messages, parser.ParsedMessage{
		Ordinal:       b.ordinal,
		Role:          parser.RoleUser,
		Timestamp:     ts,
		ContentLength: contentLen,
		ToolResults:   []parser.ParsedToolResult{toolRes},
	})
	b.ordinal++
}

func (b *copilotSessionBuilder) handleSkillInvoked(
	parentID string, data gjson.Result, ts time.Time,
) {
	name := strings.Clone(strings.TrimSpace(data.Get("name").Str))
	if name == "" {
		return
	}
	trigger := data.Get("trigger").Str
	if trigger != "user-invoked" && parentID != "" {
		if toolCallID, ok := b.skillCompleteEvents[parentID]; ok {
			delete(b.skillCompleteEvents, parentID)
			if call := b.findToolCall(toolCallID); call != nil && call.SkillName == "" {
				call.SkillName = name
			}
			return
		}
	}
	// Agent-invoked skill events follow a skill tool call; do not fabricate a
	// second invocation when no matching completion was recorded.
	if trigger == "agent-invoked" {
		return
	}

	// Slash commands precede the prompt (or the reply for a bare command).
	b.pendingSkills = append(b.pendingSkills, parser.SkillInvocation{SkillName: name, Timestamp: timeutil.Format(ts)})
}

func copilotResultText(result gjson.Result) string {
	if result.Type == gjson.String || result.Type == gjson.Null {
		return result.Str
	}
	if result.IsObject() {
		detail := result.Get("detailedContent")
		content := result.Get("content")
		// A skill call's detailedContent is a summary shorter than its content.
		if len(detail.Str) > len(content.Str) {
			return detail.Str
		}
		if content.Type == gjson.String || detail.Type == gjson.String {
			return content.Str
		}
	}
	return result.Raw
}

func (b *copilotSessionBuilder) findToolCall(toolCallID string) *parser.ParsedToolCall {
	if toolCallID == "" {
		return nil
	}
	for i := range slices.Backward(b.messages) {
		for j := range b.messages[i].ToolCalls {
			if b.messages[i].ToolCalls[j].ToolUseID == toolCallID {
				return &b.messages[i].ToolCalls[j]
			}
		}
	}
	return nil
}

func (b *copilotSessionBuilder) appendToolExecutionEvent(
	toolCallID, status, content string, ts time.Time,
) *parser.ParsedToolCall {
	call := b.findToolCall(toolCallID)
	if call == nil {
		return nil
	}
	call.ResultEvents = append(call.ResultEvents, parser.ParsedToolResultEvent{
		ToolUseID: toolCallID,
		Source:    "tool_execution",
		Status:    status,
		Content:   content,
		Timestamp: ts,
	})
	return call
}

func (b *copilotSessionBuilder) handleAssistantReasoning() {
	// Mark the most recent assistant message as having
	// thinking, if one exists.
	for i, v := range slices.Backward(b.messages) {
		if v.Role == parser.RoleAssistant {
			b.messages[i].HasThinking = true
			return
		}
	}
}

func copilotTokenUsage(usage gjson.Result) (parser.ParsedUsageEvent, bool) {
	totalInput := int(usage.Get("inputTokens").Int())
	event := parser.ParsedUsageEvent{
		OutputTokens:             int(usage.Get("outputTokens").Int()),
		CacheReadInputTokens:     int(usage.Get("cacheReadTokens").Int()),
		CacheCreationInputTokens: int(usage.Get("cacheWriteTokens").Int()),
		ReasoningTokens:          int(usage.Get("reasoningTokens").Int()),
	}
	event.InputTokens = max(totalInput-event.CacheReadInputTokens-event.CacheCreationInputTokens, 0)
	return event, event.InputTokens != 0 || event.OutputTokens != 0 ||
		event.CacheReadInputTokens != 0 || event.CacheCreationInputTokens != 0 ||
		event.ReasoningTokens != 0
}

func (b *copilotSessionBuilder) clearReportedCost() {
	for i := range b.usageEvents {
		if b.usageEvents[i].CostSource == parser.CopilotReportedCostSource {
			b.usageEvents[i].Cost = nil
			b.usageEvents[i].CostStatus = ""
			b.usageEvents[i].CostSource = ""
		}
	}
}

// handleShutdown extracts per-model token usage from the
// session.shutdown event's modelMetrics field.
func (b *copilotSessionBuilder) handleShutdown(
	data gjson.Result, ts time.Time,
) {
	useReportedCost := !b.startedAt.IsZero() &&
		!b.startedAt.Before(copilotUsageBasedPricingStartedAt)
	totalNanoAiu := data.Get("totalNanoAiu")
	hasReportedCost := useReportedCost && totalNanoAiu.Type == gjson.Number &&
		totalNanoAiu.Num >= 0

	occurredAt := parser.TimeString(ts, b.startedAt)
	events := []parser.ParsedUsageEvent{}
	data.Get("modelMetrics").ForEach(
		func(modelKey, metrics gjson.Result) bool {
			event, ok := copilotTokenUsage(metrics.Get("usage"))
			if ok {
				event.Source = "shutdown"
				event.Model = parser.NormalizeCopilotModel(modelKey.Str)
				event.OccurredAt = occurredAt
				events = append(events, event)
			}
			return true
		},
	)
	if len(events) > 0 {
		// Transcript order identifies covered messages even without timestamps.
		b.shutdownCoveredMessages = len(b.messages)
		for _, child := range b.children {
			child.shutdownCoveredMessages = len(child.messages)
		}
	}
	sort.Slice(events, func(i, j int) bool {
		return events[i].Model < events[j].Model
	})
	// Sum shutdown tokens before the first usable receipt, as in receipt-free sessions.
	// After that receipt, shutdowns are cumulative snapshots of usage receipts already record.
	// See the Copilot CLI 1.0.105 schema evidence in docs/internal/session-format-sources.md.
	if len(b.usageRecords) == 0 {
		b.uncoveredShutdownUsage = append(b.uncoveredShutdownUsage, events...)
	}

	if hasReportedCost {
		cost := copilotCost(totalNanoAiu.Int())
		b.rawShutdownCostMicros = cost.Microdollars
		b.hasRawShutdownCost = true
		hasModels := len(events) > 0
		if n := len(b.charges); !hasModels && n > 0 {
			previous := b.charges[n-1]
			if previous.hasModels && previous.total == cost {
				return
			}
		}
		b.receiptAfterReportedCost = false
		// Replace the cumulative total even when the new value is zero.
		b.clearReportedCost()
		if !hasModels {
			events = append(events, parser.ParsedUsageEvent{
				Source:     "shutdown",
				Model:      "copilot",
				OccurredAt: occurredAt,
			})
		}
		b.charges = append(b.charges, copilotCharge{
			end: len(b.usageEvents) + len(events), total: cost, hasModels: hasModels,
		})
		// Carry the session-wide total on exactly one stable row so storage
		// and sync remain row-oriented without multiplying it by model count.
		events[0].Cost = &cost
		events[0].CostStatus = "exact"
		events[0].CostSource = parser.CopilotReportedCostSource
	}
	b.usageEvents = append(b.usageEvents, events...)
}

func (b *copilotSessionBuilder) hasUncoveredReply() bool {
	return slices.ContainsFunc(b.messages[b.shutdownCoveredMessages:], func(m parser.ParsedMessage) bool {
		return m.Role == parser.RoleAssistant && m.OutputTokens > 0
	})
}

var copilotRates = sync.OnceValue(export.FallbackRateMap)

func copilotChargeWeights(rows []parser.ParsedUsageEvent) []money.Money {
	weights := make([]money.Money, 0, len(rows))
	for _, row := range rows {
		rates, ok := pricing.Resolve(copilotRates(), row.Model)
		if !ok {
			break
		}
		// Shutdown rows aggregate requests, so request-size tiers don't apply.
		cost, err := rates.CostForTokensScoped(false, row.InputTokens, row.OutputTokens, row.ReasoningTokens,
			row.CacheCreationInputTokens, 0, row.CacheReadInputTokens)
		if err != nil {
			break
		}
		weights = append(weights, cost)
	}
	if len(weights) != len(rows) {
		weights = weights[:len(rows)]
		for i, row := range rows {
			weights[i].Microdollars = int64(row.InputTokens + row.OutputTokens + row.CacheReadInputTokens + row.CacheCreationInputTokens)
		}
	}
	return weights
}

// A resumed session needs row costs so later replies can still be priced.
// Work backward because a later cumulative bill can correct an earlier one.
func (b *copilotSessionBuilder) settleCoveredRows() {
	for i, charge := range slices.Backward(b.charges) {
		var previous copilotCharge
		if i > 0 {
			previous = b.charges[i-1]
			previous.total.Microdollars = min(previous.total.Microdollars, charge.total.Microdollars)
			b.charges[i-1].total = previous.total
		}
		costs := export.AllocateCostByWeight(money.MustSub(charge.total, previous.total), copilotChargeWeights(b.usageEvents[previous.end:charge.end]))
		for j := range costs {
			row := &b.usageEvents[previous.end+j]
			row.Cost = &costs[j]
			row.CostStatus = "exact"
			row.CostSource = "copilot-settled"
		}
	}
}

// SettleShutdownCost allocates a cumulative reported Copilot shutdown total
// across model-backed shutdown rows using the parser's exact catalog/token
// weighting so truncated-history resumption matches a complete-chain parse.
func SettleShutdownCost(rows []parser.ParsedUsageEvent, total money.Money) []money.Money {
	return export.AllocateCostByWeight(total, copilotChargeWeights(rows))
}

func copilotCost(nanoAIU int64) money.Money {
	microdollars := nanoAIU / 100_000
	if nanoAIU%100_000 >= 50_000 {
		microdollars++
	}
	return money.Money{Microdollars: microdollars}
}

// retainStoreOutputRemainder treats pre-cutoff store and transcript output as
// overlapping observations, not proof that every response reached the store.
// Without a shared response ID, only the positive aggregate difference is
// known to be absent. Keep it separate from per-request store facts rather than
// attributing a missing call to an arbitrary transcript message.
func (b *copilotSessionBuilder) retainStoreOutputRemainder(cutoff *time.Time, shared bool) {
	storeOutput := make(map[string]int)
	type observedOutput struct {
		tokens int
		at     time.Time
	}
	observed := make(map[string]observedOutput)
	unknown := 0
	observe := func(owner *copilotSessionBuilder) {
		for _, event := range owner.usageEvents {
			storeOutput[event.Model] += event.OutputTokens
		}
		for _, message := range owner.messages {
			if message.Role != parser.RoleAssistant || !message.HasOutputTokens ||
				(cutoff != nil && !message.Timestamp.IsZero() && message.Timestamp.After(*cutoff)) {
				continue
			}
			if message.Model == "" {
				unknown += message.OutputTokens
				continue
			}
			value := observed[message.Model]
			value.tokens += message.OutputTokens
			if message.Timestamp.After(value.at) {
				value.at = message.Timestamp
			}
			observed[message.Model] = value
		}
	}
	observe(b)
	for _, child := range b.children {
		if shared {
			observe(child)
		} else {
			child.retainStoreOutputRemainder(nil, false)
		}
	}
	models := make([]string, 0, len(observed))
	for model := range observed {
		models = append(models, model)
	}
	sort.Strings(models)
	for _, model := range models {
		value := observed[model]
		if extra := value.tokens - storeOutput[model]; extra > 0 {
			b.usageEvents = append(b.usageEvents, parser.ParsedUsageEvent{
				Source: "transcript-output-remainder", Model: model, OutputTokens: extra,
				OccurredAt: parser.TimeString(value.at, b.startedAt),
			})
		}
		storeOutput[model] = max(storeOutput[model]-value.tokens, 0)
	}
	// Unknown-model responses can overlap any remaining store output. Retain
	// only the excess, unpriced, as for other model-less transcript fallback.
	for _, tokens := range storeOutput {
		unknown -= tokens
	}
	if unknown > 0 {
		b.fallbackOutput += unknown
		b.hasFallbackOutput = true
	}
}

func (b *copilotSessionBuilder) applyMessageUsageFallback() {
	for i := range b.messages {
		message := &b.messages[i]
		if i < b.shutdownCoveredMessages || message.Role != parser.RoleAssistant ||
			!message.HasOutputTokens ||
			(!b.usageCoveredAt.IsZero() &&
				(message.Timestamp.IsZero() || !message.Timestamp.After(b.usageCoveredAt))) {
			continue
		}
		b.fallbackOutput += message.OutputTokens
		b.hasFallbackOutput = true
		if message.Model == "" {
			continue
		}
		message.TokenUsage = jsontext.Value(
			fmt.Sprintf(`{"output_tokens":%d}`, message.OutputTokens),
		)
	}
}

func (b *copilotSessionBuilder) markUsageCoveredAt(occurredAt time.Time) {
	if occurredAt.After(b.usageCoveredAt) {
		b.usageCoveredAt = occurredAt
	}
}

// loadCopilotStoreUsage reads the CLI's observed per-request token data when
// available. Billing semantics for this undocumented store are not assumed.
func loadCopilotStoreUsage(ctx context.Context,
	storePath, rawSessionID string,
) ([]copilotRequest, error) {
	if storePath == "" || rawSessionID == "" {
		return nil, nil
	}
	if _, err := os.Stat(storePath); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat copilot session store %s: %w", storePath, err)
	}
	store, err := parser.OpenSQLite(storePath, parser.SqliteReadOptions{BusyTimeoutMS: parser.LiveStoreBusyTimeoutMS})
	if err != nil {
		return nil, fmt.Errorf("opening copilot session store %s: %w", storePath, err)
	}
	defer store.Close()

	ownerColumn, err := copilotStoreUsageOwnerColumn(ctx, store.QueryRowContext)
	if err != nil {
		return nil, fmt.Errorf("checking copilot session store schema %s: %w", storePath, err)
	}
	if ownerColumn == "" {
		return nil, nil
	}
	rows, err := store.QueryContext(ctx, `
		SELECT id, model, input_tokens, output_tokens, cache_read_tokens,
		       cache_write_tokens, reasoning_tokens, created_at, `+ownerColumn+`
		FROM assistant_usage_events
		WHERE session_id = ?
		ORDER BY id
	`, rawSessionID)
	if err != nil {
		return nil, fmt.Errorf("reading copilot session store %s: %w", storePath, err)
	}
	defer rows.Close()

	var events []copilotRequest
	for rows.Next() {
		var id, nanoAIU int64
		var model, createdAt, agentID string
		var input, output, cacheRead, cacheWrite, reasoning sql.NullInt64
		if err := rows.Scan(
			&id, &model, &input, &output, &cacheRead, &cacheWrite, &reasoning,
			&createdAt, &agentID, &nanoAIU,
		); err != nil {
			return nil, fmt.Errorf("scanning copilot session-store usage: %w", err)
		}
		events = append(events, copilotRequest{
			agentID: agentID, nanoAIU: nanoAIU,
			unattributed:             ownerColumn == copilotUnownedStoreColumns,
			Source:                   "session-store",
			Model:                    parser.NormalizeCopilotModel(model),
			InputTokens:              max(int(input.Int64-cacheRead.Int64-cacheWrite.Int64), 0),
			OutputTokens:             int(output.Int64),
			CacheCreationInputTokens: int(cacheWrite.Int64),
			CacheReadInputTokens:     int(cacheRead.Int64),
			ReasoningTokens:          int(reasoning.Int64),
			OccurredAt:               createdAt,
			DedupKey:                 fmt.Sprintf("session-store:%d", id),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating copilot session-store usage: %w", err)
	}
	return events, nil
}

// copilotStoreUsageOwnerColumn returns the ownership projection, or an empty
// string if the required usage columns are absent.
func copilotStoreUsageOwnerColumn(ctx context.Context, queryRow func(context.Context, string, ...any) *sql.Row) (string, error) {
	var required, owner, charge int
	err := queryRow(ctx, `
		SELECT count(*) FILTER (WHERE name NOT IN ('agent_id', 'total_nano_aiu')),
		       count(*) FILTER (WHERE name = 'agent_id'),
		       count(*) FILTER (WHERE name = 'total_nano_aiu')
		FROM pragma_table_info('assistant_usage_events')
		WHERE name IN ('id', 'session_id', 'model', 'input_tokens',
		    'output_tokens', 'cache_read_tokens', 'cache_write_tokens',
		    'reasoning_tokens', 'created_at', 'agent_id', 'total_nano_aiu')
	`).Scan(&required, &owner, &charge)
	if err != nil || required != 9 {
		return "", err
	}
	if owner == 0 {
		return copilotUnownedStoreColumns, nil
	}
	if charge == 0 {
		return "COALESCE(agent_id, ''), 0", nil
	}
	return "COALESCE(agent_id, ''), COALESCE(total_nano_aiu, 0)", nil
}

func formatCopilotToolCalls(
	calls []parser.ParsedToolCall,
) string {
	var parts []string
	for _, tc := range calls {
		parts = append(parts,
			parser.FormatToolHeader(tc.Category, tc.ToolName))
	}
	return strings.Join(parts, "\n")
}

// readCopilotWorkspaceName reads the session name from the
// workspace.yaml sibling file in a directory-format session. The one
// name field holds both names the user chose (--name or /rename) and
// names Copilot generated. Returns an empty string for flat .jsonl
// sessions or when no name is present.
func readCopilotWorkspaceName(eventsPath string) string {
	if filepath.Base(eventsPath) != "events.jsonl" {
		return ""
	}
	yamlPath := filepath.Join(
		filepath.Dir(eventsPath), "workspace.yaml",
	)
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		return ""
	}
	var workspace struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(data, &workspace); err != nil {
		return ""
	}
	name := strings.TrimSpace(workspace.Name)
	name = strings.ReplaceAll(name, "\r\n", "\n")
	name = strings.ReplaceAll(name, "\r", " ")
	return parser.Truncate(strings.ReplaceAll(name, "\n", " "), 300)
}

func validCopilotJournalFilename(name string) bool {
	return name != "" && name != "." && name != ".." &&
		filepath.Base(name) == name &&
		!strings.ContainsAny(name, `/\`)
}

func resolveCopilotJournalLink(eventsPath, prevName string) (string, bool) {
	if filepath.Base(eventsPath) != "events.jsonl" || !validCopilotJournalFilename(prevName) {
		return "", false
	}
	return filepath.Join(filepath.Dir(eventsPath), prevName), true
}

type copilotJournalSegmentHeader struct {
	prevFile      string
	invalidLink   bool
	linkSessionID string
	sessionID     string
}

type copilotJournalSegment struct {
	path             string
	info             os.FileInfo
	header           copilotJournalSegmentHeader
	lines            []string
	spoolPath        string
	lineBytes        int64
	skippedLines     int
	malformedLines   int
	validEvents      int
	meaningfulEvents int
}

func (s *copilotJournalSegment) cleanup() {
	s.lines = nil
	if s.spoolPath != "" {
		_ = os.Remove(s.spoolPath)
		s.spoolPath = ""
	}
}

func (s *copilotJournalSegment) spillToTempFile() error {
	if s.spoolPath != "" || len(s.lines) == 0 {
		return nil
	}
	f, err := os.CreateTemp("", "av-copilot-seg-*")
	if err != nil {
		return err
	}
	spoolPath := f.Name()
	for _, line := range s.lines {
		if _, err := io.WriteString(f, line); err != nil {
			_ = f.Close()
			_ = os.Remove(spoolPath)
			return err
		}
		if _, err := io.WriteString(f, "\n"); err != nil {
			_ = f.Close()
			_ = os.Remove(spoolPath)
			return err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(spoolPath)
		return err
	}
	s.spoolPath = spoolPath
	s.lines = nil
	s.lineBytes = 0
	return nil
}

func (s *copilotJournalSegment) forEachLineWithLoc(
	ctx context.Context, fn func(lineIdx int, offset int64, length int, line string),
) error {
	if s.spoolPath == "" {
		for idx, line := range s.lines {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fn(idx, 0, len(line), line)
		}
		return nil
	}
	f, err := os.Open(s.spoolPath)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64*1024)
	var offset int64
	for idx := 0; ; idx++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		raw, err := br.ReadBytes('\n')
		if len(raw) > 0 {
			lineOffset := offset
			offset += int64(len(raw))
			lineBytes := bytes.TrimSuffix(raw, []byte{'\n'})
			fn(idx, lineOffset, len(lineBytes), string(lineBytes))
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *copilotJournalSegment) forEachLine(ctx context.Context, fn func(string)) error {
	if s.spoolPath == "" {
		for _, line := range s.lines {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fn(line)
		}
		return nil
	}
	f, err := os.Open(s.spoolPath)
	if err != nil {
		return err
	}
	defer f.Close()
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		fn(line)
	}
	return lr.Err()
}

func copilotEventIsMeaningful(kind string, parsed gjson.Result) bool {
	data := parsed.Get("data")
	switch kind {
	case copilotEventJournalLink:
		return false
	case copilotEventUserMessage:
		return strings.TrimSpace(data.Get("content").Str) != ""
	case copilotEventAssistantMsg:
		return strings.TrimSpace(data.Get("content").Str) != "" ||
			strings.TrimSpace(data.Get("reasoningText").Str) != "" ||
			len(data.Get("toolRequests").Array()) > 0
	case copilotEventUsageRecord:
		_, ok := copilotTokenUsage(data.Get("usage"))
		return ok
	case copilotEventSessionShutdown:
		return data.Get("modelMetrics").IsObject() || data.Get("totalNanoAiu").Exists()
	case copilotEventToolStart, copilotEventToolComplete:
		return data.Get("toolCallId").Str != ""
	case copilotEventSubagentStarted:
		return parsed.Get("agentId").Str != ""
	case copilotEventSessionStart:
		return data.Get("sessionId").Str != "" || data.Get("context.cwd").Str != ""
	default:
		return data.Exists() && data.Type != gjson.Null
	}
}

func readCopilotJournalSegmentFromReader(
	ctx context.Context, path string, info os.FileInfo, r io.Reader,
) (copilotJournalSegment, error) {
	lr := parser.NewLineReaderContext(ctx, r, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	seg := copilotJournalSegment{path: path, info: info}
	var spool *os.File
	cleanupSpool := func() {
		if spool != nil {
			name := spool.Name()
			_ = spool.Close()
			_ = os.Remove(name)
			spool = nil
			seg.spoolPath = ""
		}
	}
	writeLine := func(line string) error {
		if spool == nil && seg.lineBytes+int64(len(line)) > maxCopilotInMemoryChainBytes {
			f, err := os.CreateTemp("", "av-copilot-seg-*")
			if err != nil {
				return err
			}
			spool = f
			seg.spoolPath = f.Name()
			for _, prev := range seg.lines {
				if _, err := io.WriteString(spool, prev); err != nil {
					return err
				}
				if _, err := io.WriteString(spool, "\n"); err != nil {
					return err
				}
			}
			seg.lines = nil
			seg.lineBytes = 0
		}
		if spool != nil {
			if _, err := io.WriteString(spool, line); err != nil {
				return err
			}
			if _, err := io.WriteString(spool, "\n"); err != nil {
				return err
			}
			return nil
		}
		seg.lines = append(seg.lines, line)
		seg.lineBytes += int64(len(line))
		return nil
	}
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !gjson.Valid(line) {
			seg.malformedLines++
			continue
		}
		parsed := gjson.Parse(line)
		typeRes := parsed.Get("type")
		if !parsed.IsObject() || typeRes.Type != gjson.String || typeRes.Str == "" {
			seg.malformedLines++
			continue
		}
		kind := typeRes.Str
		switch kind {
		case copilotEventJournalLink:
			if seg.header.prevFile == "" && !seg.header.invalidLink {
				if prev := parsed.Get("data.previousFile").Str; validCopilotJournalFilename(prev) {
					seg.header.prevFile = prev
					seg.header.linkSessionID = parsed.Get("data.sessionId").Str
				} else {
					seg.header.invalidLink = true
				}
			}
		case copilotEventSessionStart:
			if seg.header.sessionID == "" {
				seg.header.sessionID = parsed.Get("data.sessionId").Str
			}
		}
		if kind != copilotEventJournalLink {
			seg.validEvents++
		}
		if copilotEventIsMeaningful(kind, parsed) {
			seg.meaningfulEvents++
		}
		if err := writeLine(line); err != nil {
			cleanupSpool()
			return copilotJournalSegment{}, fmt.Errorf("spooling copilot %s: %w", path, err)
		}
	}
	if err := lr.Err(); err != nil {
		cleanupSpool()
		return copilotJournalSegment{}, fmt.Errorf("reading copilot %s: %w", path, err)
	}
	if spool != nil {
		if err := spool.Close(); err != nil {
			_ = os.Remove(seg.spoolPath)
			seg.spoolPath = ""
			return copilotJournalSegment{}, fmt.Errorf("closing copilot spool %s: %w", path, err)
		}
	}
	seg.skippedLines = lr.SkippedLines()
	return seg, nil
}

func readCopilotJournalSegment(ctx context.Context, path string) (copilotJournalSegment, error) {
	f, err := os.Open(path)
	if err != nil {
		return copilotJournalSegment{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return copilotJournalSegment{}, fmt.Errorf("stat %s: %w", path, err)
	}
	return readCopilotJournalSegmentFromReader(ctx, path, info, f)
}

func copilotJournalSessionIDMatches(expected, candidate string) bool {
	return expected == "" || candidate == "" || expected == candidate
}

func copilotCheckpointKey(line string) string {
	kind := gjson.Get(line, "type").Str
	if kind == "" || kind == copilotEventJournalLink {
		return ""
	}
	agentID := gjson.Get(line, "agentId").Str
	ts := gjson.Get(line, "timestamp").Str
	data := gjson.Get(line, "data")
	switch kind {
	case copilotEventSessionStart:
		return kind + "\x00" + agentID + "\x00" + ts + "\x00" + data.Get("sessionId").Str
	case copilotEventUserMessage:
		return kind + "\x00" + agentID + "\x00" + ts + "\x00" + strings.TrimSpace(data.Get("content").Str)
	case copilotEventAssistantMsg:
		return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d",
			kind, agentID, ts, strings.TrimSpace(data.Get("content").Str),
			strings.TrimSpace(data.Get("reasoningText").Str),
			data.Get("toolRequests").Raw,
			data.Get("outputTokens").Int())
	case copilotEventToolStart, copilotEventToolComplete:
		return kind + "\x00" + agentID + "\x00" + ts + "\x00" + data.Get("toolCallId").Str
	case copilotEventUsageRecord:
		return kind + "\x00" + agentID + "\x00" + ts + "\x00" + data.Get("usage").Raw
	case copilotEventSessionShutdown:
		return kind + "\x00" + agentID + "\x00" + ts + "\x00" + data.Raw
	default:
		return kind + "\x00" + agentID + "\x00" + ts + "\x00" + data.Raw
	}
}

// readCopilotJournalChain opens and reads each segment of a directory-layout
// events.jsonl journal chain once (eliminating rotation TOCTOU races and
// partial mid-read mutations), following session.journal_link backwards and
// returning segments ordered oldest to newest (always ending with path), plus
// whether the chain is incomplete. Links must name a regular file in the same
// directory belonging to the same session; missing, unreadable, empty, torn,
// or oversized-line predecessors, conflicting session IDs, symlinks, cycles,
// and chains beyond maxCopilotJournalChain mark the chain incomplete safely.
func readCopilotJournalChain(ctx context.Context, path string) ([]copilotJournalSegment, bool, error) {
	return readCopilotJournalChainWithReader(ctx, path, readCopilotJournalSegment)
}

func readCopilotJournalChainWithReader(
	ctx context.Context,
	path string,
	readSeg func(context.Context, string) (copilotJournalSegment, error),
) ([]copilotJournalSegment, bool, error) {
	headSeg, err := readSeg(ctx, path)
	if err != nil {
		return nil, false, err
	}
	incomplete := headSeg.header.invalidLink || headSeg.malformedLines > 0 || headSeg.skippedLines > 0
	if filepath.Base(path) != "events.jsonl" {
		return []copilotJournalSegment{headSeg}, incomplete, nil
	}
	expectedSessionID := parser.FirstNonEmptyJSONLString(headSeg.header.sessionID, headSeg.header.linkSessionID)
	chain := []copilotJournalSegment{headSeg}
	totalMemBytes := headSeg.lineBytes
	cleanupChain := func() {
		for i := range chain {
			chain[i].cleanup()
		}
	}
	visited := map[string]bool{filepath.Clean(path): true}
	curHdr := headSeg.header
	for {
		if err := ctx.Err(); err != nil {
			cleanupChain()
			return nil, false, err
		}
		if curHdr.prevFile == "" {
			break
		}
		if len(chain) >= maxCopilotJournalChain {
			incomplete = true
			break
		}
		prevPath, ok := resolveCopilotJournalLink(path, curHdr.prevFile)
		if !ok {
			incomplete = true
			break
		}
		cleanPrev := filepath.Clean(prevPath)
		if visited[cleanPrev] {
			incomplete = true
			break
		}
		lstatInfo, lstatErr := os.Lstat(prevPath)
		if lstatErr != nil || lstatInfo == nil || !lstatInfo.Mode().IsRegular() {
			incomplete = true
			break
		}
		prevSeg, err := readSeg(ctx, prevPath)
		if err != nil {
			if ctx.Err() != nil {
				cleanupChain()
				return nil, false, err
			}
			incomplete = true
			break
		}
		if prevSeg.info == nil || !prevSeg.info.Mode().IsRegular() || !os.SameFile(lstatInfo, prevSeg.info) {
			prevSeg.cleanup()
			incomplete = true
			break
		}
		if !copilotJournalSessionIDMatches(expectedSessionID, prevSeg.header.sessionID) ||
			!copilotJournalSessionIDMatches(expectedSessionID, prevSeg.header.linkSessionID) {
			prevSeg.cleanup()
			incomplete = true
			break
		}
		if expectedSessionID == "" {
			expectedSessionID = parser.FirstNonEmptyJSONLString(prevSeg.header.sessionID, prevSeg.header.linkSessionID)
		}
		if prevSeg.meaningfulEvents == 0 || prevSeg.malformedLines > 0 || prevSeg.skippedLines > 0 || prevSeg.header.invalidLink {
			incomplete = true
		}
		if totalMemBytes+prevSeg.lineBytes > maxCopilotInMemoryChainBytes {
			if err := prevSeg.spillToTempFile(); err != nil {
				prevSeg.cleanup()
				cleanupChain()
				return nil, false, err
			}
		}
		totalMemBytes += prevSeg.lineBytes
		visited[cleanPrev] = true
		chain = append(chain, prevSeg)
		curHdr = prevSeg.header
	}
	slices.Reverse(chain)
	return chain, incomplete, nil
}

func resolveCopilotJournalChain(ctx context.Context, path string) ([]string, bool, error) {
	segments, incomplete, err := readCopilotJournalChain(ctx, path)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		for i := range segments {
			segments[i].cleanup()
		}
	}()
	paths := make([]string, len(segments))
	for i, seg := range segments {
		paths[i] = seg.path
	}
	return paths, incomplete, nil
}

func copilotCompositeFileStatSegments(eventsPath string, segments []copilotJournalSegment) (size, mtime int64) {
	head := segments[len(segments)-1]
	if head.info != nil {
		size, mtime = head.info.Size(), head.info.ModTime().UnixNano()
	}
	if workspace := copilotWorkspacePath(eventsPath); workspace != "" {
		if ws, err := os.Stat(workspace); err == nil && !ws.IsDir() {
			size += ws.Size()
			mtime = max(mtime, ws.ModTime().UnixNano())
		}
	}
	for _, seg := range segments[:len(segments)-1] {
		if seg.info != nil {
			size += seg.info.Size()
			mtime = max(mtime, seg.info.ModTime().UnixNano())
		}
	}
	return size, mtime
}

func (p *copilotProvider) parseSessions(ctx context.Context,
	path, machine, storePath string,
) ([]parser.ParseResult, error) {
	// Fast streaming path: read ordinary unrotated logs line-by-line with zero
	// raw-line buffering. Only fall back to chain resolution if an events.jsonl
	// file actually contains a session.journal_link event.
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat %s: %w", path, statErr)
	}
	isEventsDir := filepath.Base(path) == "events.jsonl"
	b := newCopilotSessionBuilder()
	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	hasJournalLink := false
	malformedLines := 0
	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !gjson.Valid(line) {
			malformedLines++
			continue
		}
		parsed := gjson.Parse(line)
		typeRes := parsed.Get("type")
		if !parsed.IsObject() || typeRes.Type != gjson.String || typeRes.Str == "" {
			malformedLines++
			continue
		}
		if isEventsDir && typeRes.Str == copilotEventJournalLink {
			hasJournalLink = true
			break
		}
		b.processLine(ctx, line, false)
	}
	lrErr := lr.Err()
	skippedLines := lr.SkippedLines()
	parser.ReleaseLineReader(lr)
	_ = f.Close()
	if lrErr != nil {
		return nil, fmt.Errorf("reading copilot %s: %w", path, lrErr)
	}
	if hasJournalLink {
		chain, incomplete, err := readCopilotJournalChain(ctx, path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		return p.parseJournalSegments(ctx, path, machine, storePath, chain, incomplete)
	}
	incomplete := malformedLines > 0 || skippedLines > 0
	compSize, compMtime := info.Size(), info.ModTime().UnixNano()
	if workspace := copilotWorkspacePath(path); workspace != "" {
		if ws, err := os.Stat(workspace); err == nil && !ws.IsDir() {
			compSize += ws.Size()
			compMtime = max(compMtime, ws.ModTime().UnixNano())
		}
	}
	return p.finalizeCopilotBuilder(ctx, b, path, machine, storePath,
		parser.FileInfo{Path: path, Size: compSize, Mtime: compMtime},
		skippedLines, incomplete, false)
}

func (p *copilotProvider) parseJournalSegments(
	ctx context.Context,
	path, machine, storePath string,
	chain []copilotJournalSegment,
	incomplete bool,
) ([]parser.ParseResult, error) {
	defer func() {
		for i := range chain {
			chain[i].cleanup()
		}
	}()
	b := newCopilotSessionBuilder()
	skippedLines := 0
	hasRotatedJournal := len(chain) > 1 || (len(chain) > 0 && (chain[len(chain)-1].header.prevFile != "" || chain[len(chain)-1].header.invalidLink))
	allowOrphanSubagents := incomplete || hasRotatedJournal
	if len(chain) == 1 {
		skippedLines += chain[0].skippedLines
		if err := chain[0].forEachLine(ctx, func(line string) {
			b.processLine(ctx, line, allowOrphanSubagents)
		}); err != nil {
			return nil, err
		}
		chain[0].cleanup()
	} else if len(chain) > 1 {
		var err error
		skippedLines, err = replayCopilotJournalChain(ctx, chain, b, allowOrphanSubagents)
		if err != nil {
			return nil, err
		}
	}

	compSize, compMtime := copilotCompositeFileStatSegments(path, chain)
	file := parser.FileInfo{Path: path, Size: compSize, Mtime: compMtime}
	return p.finalizeCopilotBuilder(ctx, b, path, machine, storePath, file, skippedLines, incomplete, hasRotatedJournal)
}

func (p *copilotProvider) finalizeCopilotBuilder(
	ctx context.Context,
	b *copilotSessionBuilder,
	path, machine, storePath string,
	file parser.FileInfo,
	skippedLines int,
	incomplete, hasRotatedJournal bool,
) ([]parser.ParseResult, error) {
	allowOrphanSubagents := incomplete || hasRotatedJournal
	rawSessionID := b.sessionID
	if rawSessionID == "" {
		rawSessionID = sessionIDFromPath(path)
	}
	sessionID := "copilot:" + rawSessionID
	b.name = readCopilotWorkspaceName(path)

	isEventsDir := filepath.Base(path) == "events.jsonl"
	var requests []copilotRequest
	if !b.startedAt.Before(copilotUsageBasedPricingStartedAt) ||
		(b.startedAt.IsZero() && (incomplete || hasRotatedJournal)) {
		var err error
		requests, err = loadCopilotStoreUsage(ctx, storePath, rawSessionID)
		if err != nil {
			return nil, err
		}
	}

	// Filter: complete unrotated journals require at least one user or
	// assistant message (or eligible session-store usage). Incomplete or
	// rotated chains still flow through child/usage/shutdown/metadata
	// processing so archive preservation keeps existing history and applies
	// child-only continuations, late tool completions, workspace renames, or
	// late shutdown costs.
	hasContent := false
	for _, m := range b.messages {
		if m.Content != "" {
			hasContent = true
			break
		}
	}
	hasRotatedUpdate := hasRotatedJournal && (len(b.messages) > 0 || len(b.children) > 0 ||
		len(b.usageRecords) > 0 || len(b.usageEvents) > 0 || len(requests) > 0 || b.name != "")
	if !hasContent && !incomplete && !hasRotatedUpdate && len(requests) == 0 {
		return nil, nil
	}
	if len(requests) == 0 {
		requests = b.usageRecords
	} else {
		b.uncoveredShutdownUsage = nil
	}
	childHasRequest := make(map[string]bool, len(requests))
	for _, req := range requests {
		if req.agentID != "" {
			childHasRequest[req.agentID] = true
		}
	}
	var launchOnlyLinks []parser.CopilotLaunchLink
	if !allowOrphanSubagents {
		maps.DeleteFunc(b.children, func(_ string, child *copilotSessionBuilder) bool {
			return len(child.messages) == 0
		})
	} else {
		// Remove launch-only children that have neither messages nor assigned
		// requests BEFORE split-session accounting runs so they cannot trigger
		// split-session remainder accounting followed by standalone fallback.
		// Preserve their launch links on the root result so reconciliation can
		// repair parent/tool links on already-archived children without
		// creating empty child sessions on first import.
		for id, child := range b.children {
			if len(child.messages) == 0 && len(child.usageEvents) == 0 && !childHasRequest[id] {
				if child.launchCallID != "" {
					launchOnlyLinks = append(launchOnlyLinks, parser.CopilotLaunchLink{
						SubagentSessionID: sessionID + ":subagent:" + id,
						LaunchCallID:      child.launchCallID,
					})
				}
				delete(b.children, id)
			}
		}
		slices.SortFunc(launchOnlyLinks, func(a, b parser.CopilotLaunchLink) int {
			if c := strings.Compare(a.SubagentSessionID, b.SubagentSessionID); c != 0 {
				return c
			}
			return strings.Compare(a.LaunchCallID, b.LaunchCallID)
		})
	}
	if len(requests) > 0 {
		if b.receiptAfterReportedCost && (requests[0].Source == "usage-record" || len(b.children) > 0) {
			b.clearReportedCost()
		}
		b.applyRequests(requests, sessionID, allowOrphanSubagents, isEventsDir)
	} else if len(b.charges) > 0 {
		latest := b.charges[len(b.charges)-1]
		if latest.hasModels && (len(b.usageEvents) > latest.end || b.hasUncoveredReply()) {
			b.settleCoveredRows()
		}
	}
	if len(requests) == 0 || len(b.children) == 0 {
		b.applyMessageUsageFallback()
		for _, child := range b.children {
			child.applyMessageUsageFallback()
		}
	}
	// In split sessions the parent owns the inclusive shutdown totals.
	// Each session adds only its own uncovered message output.
	useUsageTotals := len(requests) > 0 || (len(b.children) > 0 && len(b.uncoveredShutdownUsage) > 0)
	results := []parser.ParseResult{b.result(sessionID, machine, file, useUsageTotals)}
	if len(requests) == 0 && len(b.children) == 0 {
		total, ok, _, _ := parser.UsageEventTokenAggregate(b.usageEvents)
		total += b.fallbackOutput
		if ok && total > results[0].Session.TotalOutputTokens {
			results[0].Session.TotalOutputTokens, results[0].Session.HasTotalOutputTokens = total, true
		}
	}
	results[0].Session.MalformedLines = skippedLines
	results[0].Session.IsTruncated = incomplete
	results[0].Session.HasRotatedJournal = hasRotatedJournal
	results[0].Session.SessionNamePresent = isEventsDir || b.name != ""
	results[0].Session.CopilotLaunchLinks = launchOnlyLinks
	results[0].Session.CopilotChildRequestCosts = b.childRequestCosts
	results[0].Session.CopilotShutdownRawCostMicros = b.rawShutdownCostMicros
	results[0].Session.HasCopilotShutdownRawCost = b.hasRawShutdownCost
	if !b.hasRawShutdownCost {
		for _, ev := range b.usageEvents {
			if ev.Source == "shutdown" && ev.CostSource == parser.CopilotReportedCostSource && ev.Cost != nil {
				results[0].Session.CopilotShutdownRawCostMicros = ev.Cost.Microdollars
				results[0].Session.HasCopilotShutdownRawCost = true
				break
			}
		}
	}
	if len(b.children) == 0 {
		return results, nil
	}
	byCall := make(map[string]int, len(b.children))
	launchCallMatched := make(map[int]bool, len(b.children))
	for id, child := range b.children {
		child.project = b.project
		child.cwd = b.cwd
		result := child.result(sessionID+":subagent:"+id, machine, file, useUsageTotals)
		result.Session.ParentSessionID = sessionID
		result.Session.RelationshipType = parser.RelSubagent
		result.Session.IsTruncated = incomplete
		result.Session.HasRotatedJournal = hasRotatedJournal
		result.Session.SubagentLaunchCallID = child.launchCallID
		result.Session.CopilotChildRequestCosts = child.childRequestCosts
		byCall[child.launchCallID] = len(results)
		results = append(results, result)
	}
	for _, parent := range results {
		for _, msg := range parent.Messages {
			for i, call := range msg.ToolCalls {
				if index, ok := byCall[call.ToolUseID]; ok {
					child := &results[index].Session
					child.ParentSessionID = parent.Session.ID
					msg.ToolCalls[i].SubagentSessionID = child.ID
					launchCallMatched[index] = true
				}
			}
		}
	}
	for idx := range launchCallMatched {
		results[idx].Session.SubagentLaunchCallID = ""
	}
	slices.SortFunc(results[1:], func(a, b parser.ParseResult) int {
		return strings.Compare(a.Session.ID, b.Session.ID)
	})
	return results, nil
}

type copilotUncoveredCheckpoint struct {
	segIdx   int
	lineIdx  int
	offset   int64
	length   int
	order    int
	phase    int
	ts       time.Time
	id       string
	parentID string
}

func copilotEventReplayPhase(kind string) int {
	switch kind {
	case copilotEventSessionStart:
		return 0
	case copilotEventModelChange:
		return 1
	case copilotEventSubagentStarted:
		return 2
	case copilotEventUserMessage:
		return 3
	case copilotEventUsageRecord:
		return 5
	case copilotEventSessionShutdown:
		return 6
	default:
		return 4
	}
}

func sortCopilotEqualTimestampCheckpoints(run []copilotUncoveredCheckpoint) {
	if len(run) <= 1 {
		return
	}
	// First order by event phase and original discovery order.
	slices.SortStableFunc(run, func(a, b copilotUncoveredCheckpoint) int {
		if a.phase != b.phase {
			return a.phase - b.phase
		}
		return a.order - b.order
	})
	// Then enforce parentId -> id topological ordering within the equal-
	// timestamp run while preserving the earliest ready item by phase/order.
	idToIdx := make(map[string]int, len(run))
	for i, cp := range run {
		if cp.id != "" {
			if _, exists := idToIdx[cp.id]; !exists {
				idToIdx[cp.id] = i
			}
		}
	}
	hasEdge := false
	inDegree := make([]int, len(run))
	children := make([][]int, len(run))
	for i, cp := range run {
		if cp.parentID != "" {
			if pIdx, ok := idToIdx[cp.parentID]; ok && pIdx != i {
				children[pIdx] = append(children[pIdx], i)
				inDegree[i]++
				hasEdge = true
			}
		}
	}
	if !hasEdge {
		return
	}
	placed := make([]bool, len(run))
	ordered := make([]copilotUncoveredCheckpoint, 0, len(run))
	for len(ordered) < len(run) {
		pick := -1
		for i := range run {
			if !placed[i] && inDegree[i] == 0 {
				pick = i
				break
			}
		}
		if pick < 0 {
			for i := range run {
				if !placed[i] {
					pick = i
					break
				}
			}
		}
		placed[pick] = true
		ordered = append(ordered, run[pick])
		for _, ch := range children[pick] {
			inDegree[ch]--
		}
	}
	copy(run, ordered)
}

func copilotCheckpointDigest(line string) ([sha256.Size]byte, bool) {
	key := copilotCheckpointKey(line)
	if key == "" {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256([]byte(key)), true
}

// replayCopilotJournalChain replays a multi-segment rotated journal chain while
// merging uncovered checkpoint copies into chronological order across all
// segments. Keeping authoritative event IDs (cloned to free raw input lines)
// separate from fixed-size digests for keyless events and storing only compact
// segment/offset locators for timed checkpoints prevents both out-of-order
// replay duplication on shortened/damaged predecessors and payload-sized
// memory retention on large spooled chains.
func replayCopilotJournalChain(
	ctx context.Context,
	chain []copilotJournalSegment,
	b *copilotSessionBuilder,
	allowOrphanSubagents bool,
) (int, error) {
	nonCheckpointIDs := make(map[string]bool)
	nonCheckpointDigests := make(map[[sha256.Size]byte]bool)
	for i := range chain {
		err := chain[i].forEachLine(ctx, func(line string) {
			if gjson.Get(line, "checkpoint").Bool() || gjson.Get(line, "type").Str == copilotEventJournalLink {
				return
			}
			if eventID := gjson.Get(line, "id").Str; eventID != "" {
				nonCheckpointIDs[strings.Clone(eventID)] = true
			} else if digest, ok := copilotCheckpointDigest(line); ok {
				nonCheckpointDigests[digest] = true
			}
		})
		if err != nil {
			return 0, err
		}
	}

	var timed []copilotUncoveredCheckpoint
	seenCheckpointIDs := make(map[string]bool)
	seenCheckpointDigests := make(map[[sha256.Size]byte]bool)
	for i := range chain {
		err := chain[i].forEachLineWithLoc(ctx, func(lineIdx int, offset int64, length int, line string) {
			if !gjson.Get(line, "checkpoint").Bool() {
				return
			}
			ts := parser.ParseTimestamp(gjson.Get(line, "timestamp").Str)
			if ts.IsZero() {
				return
			}
			eventID := gjson.Get(line, "id").Str
			if eventID != "" {
				if nonCheckpointIDs[eventID] || seenCheckpointIDs[eventID] {
					return
				}
				seenCheckpointIDs[strings.Clone(eventID)] = true
			} else if digest, ok := copilotCheckpointDigest(line); ok {
				if nonCheckpointDigests[digest] || seenCheckpointDigests[digest] {
					return
				}
				seenCheckpointDigests[digest] = true
			}
			parentID := gjson.Get(line, "parentId").Str
			timed = append(timed, copilotUncoveredCheckpoint{
				segIdx:   i,
				lineIdx:  lineIdx,
				offset:   offset,
				length:   length,
				order:    len(timed),
				phase:    copilotEventReplayPhase(gjson.Get(line, "type").Str),
				ts:       ts,
				id:       strings.Clone(eventID),
				parentID: strings.Clone(parentID),
			})
		})
		if err != nil {
			return 0, err
		}
	}
	slices.SortStableFunc(timed, func(a, b copilotUncoveredCheckpoint) int {
		return a.ts.Compare(b.ts)
	})
	for start := 0; start < len(timed); {
		end := start + 1
		for end < len(timed) && timed[end].ts.Equal(timed[start].ts) {
			end++
		}
		sortCopilotEqualTimestampCheckpoints(timed[start:end])
		start = end
	}

	spoolFiles := make([]*os.File, len(chain))
	defer func() {
		for _, f := range spoolFiles {
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	var readBuf []byte
	readCheckpointLine := func(cp copilotUncoveredCheckpoint) (string, error) {
		seg := &chain[cp.segIdx]
		if seg.spoolPath == "" {
			return seg.lines[cp.lineIdx], nil
		}
		f := spoolFiles[cp.segIdx]
		if f == nil {
			var err error
			f, err = os.Open(seg.spoolPath)
			if err != nil {
				return "", err
			}
			spoolFiles[cp.segIdx] = f
		}
		if cap(readBuf) < cp.length {
			readBuf = make([]byte, cp.length)
		}
		buf := readBuf[:cp.length]
		if _, err := f.ReadAt(buf, cp.offset); err != nil {
			return "", err
		}
		return string(buf), nil
	}

	consumed := make([]bool, len(timed))
	cpIdx := 0
	advanceCP := func() {
		for cpIdx < len(timed) && consumed[cpIdx] {
			cpIdx++
		}
	}
	flushOne := func(idx int) error {
		consumed[idx] = true
		line, err := readCheckpointLine(timed[idx])
		if err != nil {
			return err
		}
		b.processLine(ctx, line, allowOrphanSubagents)
		advanceCP()
		return nil
	}

	skippedLines := 0
	seenUntimedIDs := make(map[string]bool)
	seenUntimedDigests := make(map[[sha256.Size]byte]bool)
	var replayErr error
	for i := range chain {
		skippedLines += chain[i].skippedLines
		err := chain[i].forEachLine(ctx, func(line string) {
			if replayErr != nil {
				return
			}
			if gjson.Get(line, "checkpoint").Bool() {
				if !parser.ParseTimestamp(gjson.Get(line, "timestamp").Str).IsZero() {
					return
				}
				if eventID := gjson.Get(line, "id").Str; eventID != "" {
					if nonCheckpointIDs[eventID] || seenUntimedIDs[eventID] {
						return
					}
					seenUntimedIDs[strings.Clone(eventID)] = true
				} else if digest, ok := copilotCheckpointDigest(line); ok {
					if nonCheckpointDigests[digest] || seenUntimedDigests[digest] {
						return
					}
					seenUntimedDigests[digest] = true
				}
				b.processLine(ctx, line, allowOrphanSubagents)
				return
			}
			kind := gjson.Get(line, "type").Str
			if kind != copilotEventJournalLink && cpIdx < len(timed) {
				if lineTS := parser.ParseTimestamp(gjson.Get(line, "timestamp").Str); !lineTS.IsZero() {
					// Flush every checkpoint strictly earlier than lineTS first.
					for cpIdx < len(timed) && timed[cpIdx].ts.Before(lineTS) {
						if err := flushOne(cpIdx); err != nil {
							replayErr = err
							return
						}
					}
					// At equal timestamps, flush only checkpoints that must
					// precede line: explicit parentId ancestors (transitively
					// within the equal-timestamp run), earlier event phases,
					// or same-phase checkpoints from earlier segments. Never
					// flush a checkpoint from a later segment or whose parentId
					// names line before line itself.
					if cpIdx < len(timed) && timed[cpIdx].ts.Equal(lineTS) {
						runEnd := cpIdx + 1
						for runEnd < len(timed) && timed[runEnd].ts.Equal(lineTS) {
							runEnd++
						}
						lineID := gjson.Get(line, "id").Str
						lineParentID := gjson.Get(line, "parentId").Str
						linePhase := copilotEventReplayPhase(kind)
						ancestorIDs := make(map[string]bool)
						if lineParentID != "" {
							ancestorIDs[lineParentID] = true
							for changed := true; changed; {
								changed = false
								for k := cpIdx; k < runEnd; k++ {
									if consumed[k] {
										continue
									}
									if timed[k].id != "" && ancestorIDs[timed[k].id] &&
										timed[k].parentID != "" && !ancestorIDs[timed[k].parentID] {
										ancestorIDs[timed[k].parentID] = true
										changed = true
									}
								}
							}
						}
						descendantIDs := make(map[string]bool)
						if lineID != "" {
							descendantIDs[lineID] = true
							for changed := true; changed; {
								changed = false
								for k := cpIdx; k < runEnd; k++ {
									if consumed[k] {
										continue
									}
									if timed[k].parentID != "" && descendantIDs[timed[k].parentID] &&
										timed[k].id != "" && !descendantIDs[timed[k].id] {
										descendantIDs[timed[k].id] = true
										changed = true
									}
								}
							}
						}
						for k := cpIdx; k < runEnd; k++ {
							if consumed[k] {
								continue
							}
							cp := timed[k]
							if lineID != "" && (cp.parentID == lineID || (cp.id != "" && descendantIDs[cp.id])) {
								continue
							}
							isAncestor := cp.id != "" && ancestorIDs[cp.id]
							phaseBefore := cp.phase < linePhase
							segBefore := cp.phase == linePhase && cp.segIdx <= i
							if isAncestor || phaseBefore || segBefore {
								if err := flushOne(k); err != nil {
									replayErr = err
									return
								}
							}
						}
					}
				}
			}
			b.processLine(ctx, line, allowOrphanSubagents)
		})
		if err != nil {
			return 0, err
		}
		if replayErr != nil {
			return 0, replayErr
		}
	}
	for cpIdx < len(timed) {
		if err := flushOne(cpIdx); err != nil {
			return 0, err
		}
	}
	return skippedLines, nil
}

func (b *copilotSessionBuilder) applyRequests(requests []copilotRequest, rootSessionID string, allowOrphanSubagents, isEventsDir bool) {
	shutdowns := b.usageEvents
	b.usageEvents = nil
	// Request rows replace raw shutdown slices, so prior shutdown slice
	// positions in b.charges no longer index b.usageEvents and must not tag
	// request DedupKeys in result().
	b.charges = nil
	shared := len(b.uncoveredShutdownUsage) > 0
	for _, request := range requests {
		reqAt := parser.ParseTimestamp(request.OccurredAt)
		owner := b.children[request.agentID]
		if owner == nil {
			if allowOrphanSubagents && request.agentID != "" {
				// Keep child-attributed receipts and session-store rows on an
				// on-demand child builder when an earlier segment was rotated
				// or missing, so child usage is neither discarded on first
				// import nor reassigned to the parent.
				if b.children == nil {
					b.children = make(map[string]*copilotSessionBuilder)
				}
				owner = &copilotSessionBuilder{
					startedAt: reqAt,
					endedAt:   reqAt,
				}
				b.children[request.agentID] = owner
			} else {
				shared = shared || request.unattributed || request.agentID != ""
				owner = b
			}
		}
		ev := request.ParsedUsageEvent
		if isEventsDir && request.Source == "usage-record" && ev.DedupKey == "" {
			if request.eventID != "" {
				ev.DedupKey = "usage-record:id:" + request.eventID
				if owner != b && request.nanoAIU > 0 {
					ev.DedupKey += fmt.Sprintf("|nano=%d", request.nanoAIU)
				}
			} else if owner != b && request.nanoAIU > 0 {
				// Record child request nanoAIU on directory-session usage-record
				// keys so a late parent shutdown arriving after the child segment
				// is pruned can still deduct the child's exact reported charge.
				ev.DedupKey = fmt.Sprintf("usage-record:%s:subagent:%s:%s:%d|nano=%d",
					rootSessionID, request.agentID, ev.Model, len(owner.usageEvents), request.nanoAIU)
			}
		} else if isEventsDir && owner != b && request.Source == "session-store" && request.nanoAIU > 0 && ev.DedupKey != "" && !strings.Contains(ev.DedupKey, "|nano=") {
			// Attach child store nanoAIU metadata while preserving the stable
			// session-store:<id> base identity before '|', so child charges
			// remain deducible if session-store.db disappears before shutdown.
			ev.DedupKey += fmt.Sprintf("|nano=%d", request.nanoAIU)
		}
		owner.usageEvents = append(owner.usageEvents, ev)
		owner.nanoAIU += request.nanoAIU
		if owner != b && request.agentID != "" {
			reqCost := parser.CopilotChildRequestCost{
				SessionID:                rootSessionID + ":subagent:" + request.agentID,
				Source:                   request.Source,
				Model:                    ev.Model,
				DedupKey:                 ev.DedupKey,
				OccurredAt:               request.OccurredAt,
				NanoAIU:                  request.nanoAIU,
				InputTokens:              ev.InputTokens,
				OutputTokens:             ev.OutputTokens,
				CacheCreationInputTokens: ev.CacheCreationInputTokens,
				CacheReadInputTokens:     ev.CacheReadInputTokens,
				ReasoningTokens:          ev.ReasoningTokens,
			}
			owner.childRequestCosts = append(owner.childRequestCosts, reqCost)
			b.childRequestCosts = append(b.childRequestCosts, reqCost)
		}
		b.markUsageCoveredAt(reqAt)
		if owner != b {
			owner.markUsageCoveredAt(reqAt)
			if !reqAt.IsZero() {
				if owner.startedAt.IsZero() || reqAt.Before(owner.startedAt) {
					owner.startedAt = reqAt
				}
				if reqAt.After(owner.endedAt) {
					owner.endedAt = reqAt
				}
			}
		}
	}
	if requests[0].Source == "usage-record" {
		if len(b.children) == 0 {
			b.coverReplyAfterReceipt(requests)
		} else {
			b.coverReplyAfterReceiptForAgent(requests, "")
			for agentID, child := range b.children {
				child.coverReplyAfterReceiptForAgent(requests, agentID)
			}
		}
	}
	for _, event := range b.uncoveredShutdownUsage {
		b.markUsageCoveredAt(parser.ParseTimestamp(event.OccurredAt))
		b.usageEvents = append(b.usageEvents, event)
	}
	// Recover missing child output before splitting cost. A covered child
	// with no recorded charge must not add a second catalog estimate.
	if len(b.children) > 0 {
		b.retainStoreOutputRemainder(nil, shared)
	}
	for _, event := range shutdowns {
		if event.Cost == nil || event.CostSource != parser.CopilotReportedCostSource {
			continue
		}
		shutdownAt := parser.ParseTimestamp(event.OccurredAt)
		if len(b.children) > 0 && b.usageCoveredAt.After(shutdownAt) {
			break
		}
		// The shutdown amount includes children. Move only their recorded
		// charges, never a share inferred from model or agent type.
		b.rawShutdownCostMicros = event.Cost.Microdollars
		b.hasRawShutdownCost = true
		parentCost := *event.Cost
		for _, child := range b.children {
			parentCost.Microdollars -= copilotCost(child.nanoAIU).Microdollars
		}
		if parentCost.Microdollars < 0 {
			break
		}
		report := parser.ParsedUsageEvent{
			Source: event.Source, Model: event.Model, OccurredAt: event.OccurredAt,
			Cost: &parentCost, CostStatus: event.CostStatus, CostSource: event.CostSource,
		}
		for _, child := range b.children {
			if len(child.usageEvents) == 0 || parser.ParseTimestamp(child.usageEvents[0].OccurredAt).After(shutdownAt) {
				continue
			}
			cost := copilotCost(child.nanoAIU)
			part := report
			part.Model = child.usageEvents[0].Model
			part.Cost = &cost
			child.usageEvents = append(child.usageEvents, part)
		}
		b.usageEvents = append(b.usageEvents, report)
		break
	}
	b.shutdownCoveredMessages = 0
	if len(b.children) == 0 {
		b.retainStoreOutputRemainder(&b.usageCoveredAt, false)
	}
}

func (b *copilotSessionBuilder) coverReplyAfterReceipt(requests []copilotRequest) {
	if b.usageCoveredAt.IsZero() {
		return
	}
	for _, request := range slices.Backward(requests) {
		if !parser.ParseTimestamp(request.OccurredAt).Equal(b.usageCoveredAt) {
			continue
		}
		replies := b.messages[min(request.messagesBefore, len(b.messages)):]
		if i := slices.IndexFunc(replies, func(m parser.ParsedMessage) bool { return m.Role == parser.RoleUser || m.HasOutputTokens }); i >= 0 && replies[i].Role == parser.RoleAssistant {
			b.markUsageCoveredAt(replies[i].Timestamp)
		}
		return
	}
}

func (b *copilotSessionBuilder) coverReplyAfterReceiptForAgent(requests []copilotRequest, agentID string) {
	if b.usageCoveredAt.IsZero() {
		return
	}
	for _, request := range slices.Backward(requests) {
		if request.agentID != agentID || !parser.ParseTimestamp(request.OccurredAt).Equal(b.usageCoveredAt) {
			continue
		}
		replies := b.messages[min(request.messagesBefore, len(b.messages)):]
		if i := slices.IndexFunc(replies, func(m parser.ParsedMessage) bool { return m.Role == parser.RoleUser || m.HasOutputTokens }); i >= 0 && replies[i].Role == parser.RoleAssistant {
			b.markUsageCoveredAt(replies[i].Timestamp)
		}
		return
	}
}

func (b *copilotSessionBuilder) result(sessionID, machine string, file parser.FileInfo, useUsageTotals bool) parser.ParseResult {
	// A log can end between the invocation and the next message. Keep
	// its event time and reattach it on the next parse as the log grows.
	if len(b.pendingSkills) > 0 {
		for i := range slices.Backward(b.messages) {
			m := &b.messages[i]
			// Ingestion removes Copilot's empty tool-result messages after pairing.
			if len(m.ToolResults) == 0 {
				m.DirectSkills = append(m.DirectSkills, b.pendingSkills...)
				break
			}
		}
	}
	userCount := 0
	for _, m := range b.messages {
		if m.Role == parser.RoleUser && m.Content != "" {
			userCount++
		}
	}

	usageCoveredAt := b.usageCoveredAt
	if b.shutdownCoveredMessages > 0 {
		for _, m := range b.messages[:min(b.shutdownCoveredMessages, len(b.messages))] {
			if m.Timestamp.After(usageCoveredAt) {
				usageCoveredAt = m.Timestamp
			}
		}
	}

	sess := &parser.ParsedSession{
		ID:               sessionID,
		Project:          b.project,
		Cwd:              b.cwd,
		Machine:          machine,
		Agent:            parser.AgentCopilot,
		UsageCoveredAt:   usageCoveredAt,
		FirstMessage:     parser.FirstNonEmptyJSONLString(b.firstMessage, b.name),
		SessionName:      b.name,
		StartedAt:        b.startedAt,
		EndedAt:          b.endedAt,
		MessageCount:     len(b.messages),
		UserMessageCount: userCount,
		File:             file,
		UsageEvents:      b.usageEvents,
	}

	parser.AccumulateMessageTokenUsage(sess, b.messages)
	if useUsageTotals {
		// Request output and uncovered message output replace the transcript total,
		// including when the requests contain no positive output tokens.
		contextEvents := slices.DeleteFunc(slices.Clone(b.usageEvents), func(event parser.ParsedUsageEvent) bool {
			return event.Source == "shutdown"
		})
		parser.ApplyUsageEventTokenTotals(sess, contextEvents)
		sess.TotalOutputTokens, sess.HasTotalOutputTokens, _, _ = parser.UsageEventTokenAggregate(b.usageEvents)
		if b.hasFallbackOutput {
			sess.HasTotalOutputTokens = true
			sess.TotalOutputTokens += b.fallbackOutput
		}
	}

	// Stamp the session ID on usage events (not known until here).
	// DedupKey encodes the event's position in the slice so that
	// multi-segment sessions (where the same model appears in
	// several shutdown events) each get a distinct key.
	// For directory-layout sessions (events.jsonl, the only layout that can
	// rotate), preserve cumulative shutdown charge boundaries on boundary rows
	// so truncated resumption settles each shutdown window identically to a
	// complete-chain parse.
	chargeBoundaryTag := make(map[int]string)
	if filepath.Base(file.Path) == "events.jsonl" && len(b.charges) > 0 {
		for _, c := range b.charges {
			if c.end > 0 && c.end <= len(b.usageEvents) {
				tag := fmt.Sprintf("|charge=%d", c.total.Microdollars)
				if !c.hasModels {
					tag += "|nomodels"
				}
				chargeBoundaryTag[c.end-1] = tag
			}
		}
	}
	isRootDirSession := filepath.Base(file.Path) == "events.jsonl" && !strings.Contains(sessionID, ":subagent:")
	for i := range b.usageEvents {
		b.usageEvents[i].SessionID = sessionID
		tag := ""
		if b.usageEvents[i].Source == "shutdown" {
			tag = chargeBoundaryTag[i]
		}
		if isRootDirSession && b.usageEvents[i].Source == "shutdown" &&
			b.usageEvents[i].CostSource == parser.CopilotReportedCostSource && b.usageEvents[i].Cost != nil {
			rawMicros := b.usageEvents[i].Cost.Microdollars
			if b.hasRawShutdownCost {
				rawMicros = b.rawShutdownCostMicros
			}
			tag = fmt.Sprintf("|raw=%d%s", rawMicros, tag)
		}
		if b.usageEvents[i].DedupKey == "" {
			b.usageEvents[i].DedupKey = fmt.Sprintf(
				"shutdown:%s:%s:%d%s",
				sessionID,
				b.usageEvents[i].Model,
				i,
				tag,
			)
		} else if tag != "" && !strings.Contains(b.usageEvents[i].DedupKey, "|charge=") && !strings.Contains(b.usageEvents[i].DedupKey, "|raw=") {
			b.usageEvents[i].DedupKey += tag
		}
	}

	return parser.ParseResult{Session: *sess, Messages: b.messages, UsageEvents: b.usageEvents}
}

// sessionIDFromPath extracts a session ID from a Copilot
// file path. Handles both bare (<uuid>.jsonl) and directory
// (<uuid>/events.jsonl) layouts.
func sessionIDFromPath(path string) string {
	base := filepath.Base(path)
	if base == "events.jsonl" {
		return filepath.Base(filepath.Dir(path))
	}
	return strings.TrimSuffix(base, ".jsonl")
}

const copilotStateDir = "session-state"
