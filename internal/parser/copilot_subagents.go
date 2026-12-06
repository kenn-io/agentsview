package parser

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/money"
)

type copilotShutdown struct {
	data               gjson.Result
	timestamp          time.Time
	messages, receipts int
}

func copilotCost(nanoAIU int64) money.Money {
	micros := nanoAIU / 100_000
	if nanoAIU%100_000 >= 50_000 {
		micros++
	}
	return money.Money{Microdollars: micros}
}

func (b *copilotSessionBuilder) applyShutdowns(splitRoot bool) *ParsedSessionTotal {
	var total *ParsedSessionTotal
	for _, shutdown := range b.shutdowns {
		data := shutdown.data
		if splitRoot {
			// Shutdown totals include all agents. Only "main" is attributable
			// to this session; the other buckets are agent types, not run IDs.
			total = &ParsedSessionTotal{Source: copilotReportedCostSource, SubagentScope: SubagentScopeIncluded}
			if cost := data.Get("totalNanoAiu"); cost.Type == gjson.Number && cost.Num >= 0 &&
				!b.startedAt.IsZero() && !b.startedAt.Before(copilotUsageBasedPricingStartedAt) {
				value := copilotCost(cost.Int())
				total.Cost = &value
			}
			data.Get("modelMetrics").ForEach(func(model, metrics gjson.Result) bool {
				if usage, ok := copilotTokenUsage(metrics.Get("usage")); ok {
					total.Models = append(total.Models, ParsedSessionTotalModel{
						Model: normalizeCopilotModel(model.Str), InputTokens: int64(usage.InputTokens),
						OutputTokens: int64(usage.OutputTokens), ReasoningTokens: int64(usage.ReasoningTokens),
						CacheReadInputTokens: int64(usage.CacheReadInputTokens), CacheCreationInputTokens: int64(usage.CacheCreationInputTokens),
					})
				}
				return true
			})
			sort.Slice(total.Models, func(i, j int) bool { return total.Models[i].Model < total.Models[j].Model })
			if total.Cost == nil && len(total.Models) == 0 {
				total = nil
			}
			data = data.Get("agentMetrics.main")
			if !data.Exists() {
				continue
			}
		}
		b.handleShutdown(data, shutdown.timestamp, shutdown.messages, shutdown.receipts)
	}
	return total
}

type copilotStoreUsageEvent struct {
	ParsedUsageEvent
	AgentID          string
	ParentToolCallID string
	HasOwnership     bool
}

func copilotStoreOwnershipColumns(ctx context.Context,
	queryRow func(context.Context, string, ...any) *sql.Row,
) (string, bool, error) {
	var agent, parent bool
	err := queryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM pragma_table_info('assistant_usage_events') WHERE name = 'agent_id'),
		EXISTS(SELECT 1 FROM pragma_table_info('assistant_usage_events') WHERE name = 'parent_tool_call_id')`).Scan(&agent, &parent)
	if err != nil {
		return "", false, err
	}
	agentColumn, parentColumn := "''", "''"
	if agent {
		agentColumn = "COALESCE(agent_id,'')"
	}
	if parent {
		parentColumn = "COALESCE(parent_tool_call_id,'')"
	}
	return agentColumn + ", " + parentColumn, agent || parent, nil
}

type copilotSubagent struct {
	builder *copilotSessionBuilder
	name    string
	title   string
}

type copilotConversation struct {
	main                  *copilotSessionBuilder
	agents                map[string]*copilotSubagent
	order                 []string
	spawns                map[string]string
	confirmedSpawns       map[string]bool
	provisionalSpawns     map[string]string
	unresolvedParentTools map[string]struct{}
}

func newCopilotConversation() *copilotConversation {
	return &copilotConversation{
		main:                  newCopilotSessionBuilder(),
		agents:                make(map[string]*copilotSubagent),
		spawns:                make(map[string]string),
		confirmedSpawns:       make(map[string]bool),
		provisionalSpawns:     make(map[string]string),
		unresolvedParentTools: make(map[string]struct{}),
	}
}

func newCopilotConversationWithSpawns(spawns map[string]string) *copilotConversation {
	conv := newCopilotConversation()
	for callID, agentID := range spawns {
		if callID == "" || agentID == "" {
			continue
		}
		conv.spawns[callID] = agentID
		conv.confirmedSpawns[callID] = true
	}
	return conv
}

func (c *copilotConversation) recordSpawn(callID, id string, confirmed bool) {
	if callID == "" || id == "" {
		return
	}
	if confirmed {
		if !c.confirmedSpawns[callID] {
			c.spawns[callID] = id
			c.confirmedSpawns[callID] = true
		}
		return
	}
	if c.spawns[callID] == "" {
		c.spawns[callID] = id
		c.provisionalSpawns[callID] = id
	}
}

func (c *copilotConversation) resolvedSpawns(
	store []copilotStoreUsageEvent,
) (map[string]string, bool) {
	resolved := maps.Clone(c.spawns)
	confirmed := maps.Clone(c.confirmedSpawns)
	for _, event := range store {
		if event.AgentID != "" && event.ParentToolCallID != "" && !confirmed[event.ParentToolCallID] {
			resolved[event.ParentToolCallID] = event.AgentID
			confirmed[event.ParentToolCallID] = true
		}
	}
	for _, event := range store {
		if event.AgentID == "" && event.ParentToolCallID != "" && resolved[event.ParentToolCallID] == "" {
			resolved[event.ParentToolCallID] = "tool-" + event.ParentToolCallID
		}
	}
	for callID := range c.unresolvedParentTools {
		if resolved[callID] != "" {
			return resolved, true
		}
	}
	for callID, provisionalID := range c.provisionalSpawns {
		if resolved[callID] != "" && resolved[callID] != provisionalID {
			return resolved, true
		}
	}
	return resolved, false
}

func (c *copilotConversation) agent(id string) *copilotSubagent {
	if agent := c.agents[id]; agent != nil {
		return agent
	}
	agent := &copilotSubagent{builder: newCopilotSessionBuilder()}
	c.agents[id] = agent
	c.order = append(c.order, id)
	return agent
}

func (c *copilotConversation) processLine(ctx context.Context, line string) {
	id := gjson.Get(line, "agentId").Str
	typ := gjson.Get(line, "type").Str
	data := gjson.Get(line, "data")
	parentCallID := data.Get("parentToolCallId").Str
	if strings.HasPrefix(typ, "subagent.") {
		callID := data.Get("toolCallId").Str
		if callID != "" {
			if id != "" {
				c.recordSpawn(callID, id, true)
			} else if existing := c.spawns[callID]; existing != "" {
				id = existing
			} else if typ == "subagent.started" {
				id = "tool-" + callID
				c.recordSpawn(callID, id, false)
			} else {
				c.unresolvedParentTools[callID] = struct{}{}
			}
		}
	}
	if id != "" && parentCallID != "" {
		c.recordSpawn(parentCallID, id, true)
	}
	if id == "" && parentCallID != "" {
		if existing := c.spawns[parentCallID]; existing != "" {
			id = existing
		} else {
			c.unresolvedParentTools[parentCallID] = struct{}{}
		}
	}
	if id == "" {
		c.main.processLine(ctx, line)
		return
	}
	agent := c.agent(id)
	switch typ {
	case "subagent.started":
		agent.name = data.Get("agentName").Str
		agent.title = data.Get("agentDisplayName").Str
		agent.builder.currentModel = normalizeCopilotModel(data.Get("model").Str)
	case "subagent.configured":
		if model := data.Get("model").Str; model != "" {
			agent.builder.currentModel = normalizeCopilotModel(model)
		}
	}
	agent.builder.processLine(ctx, line)
	if c.main.startedAt.IsZero() {
		c.main.startedAt = agent.builder.startedAt
	}
	if agent.builder.endedAt.After(c.main.endedAt) {
		c.main.endedAt = agent.builder.endedAt
	}
}

func copilotSubagentSessionID(root, agent string) string {
	return "copilot:" + root + ":agent:" + agent
}

// CopilotConversationID strips the synthetic ":agent:<id>" suffix from a raw
// Copilot subagent session ID so callers needing Copilot's conversation ID
// (such as source lookup and CLI resume) resolve the owning conversation.
func CopilotConversationID(rawID string) string {
	if base, _, ok := strings.Cut(rawID, ":agent:"); ok && base != "" {
		return base
	}
	return rawID
}

func (c *copilotConversation) results(
	path, machine, rawID string, info os.FileInfo, malformed int,
	store []copilotStoreUsageEvent,
) []ParseResult {
	// Parent-tool-only receipts can precede rows identifying the same child.
	for _, event := range store {
		if event.AgentID != "" && event.ParentToolCallID != "" {
			c.recordSpawn(event.ParentToolCallID, event.AgentID, true)
		}
	}
	storeByAgent := make(map[string][]ParsedUsageEvent)
	for _, event := range store {
		id := event.AgentID
		if id == "" && event.ParentToolCallID != "" {
			id = c.spawns[event.ParentToolCallID]
			if id == "" {
				id = "tool-" + event.ParentToolCallID
				c.recordSpawn(event.ParentToolCallID, id, false)
			}
		}
		if id != "" {
			c.agent(id)
		}
		storeByAgent[id] = append(storeByAgent[id], event.ParsedUsageEvent)
	}
	split := len(c.order) > 0
	if split && len(store) > 0 && !store[0].HasOwnership {
		// Old stores flatten all requests. Use owned transcript receipts
		// rather than charge every child's request to the parent again.
		delete(storeByAgent, "")
	}
	if !split {
		hasContent := false
		for _, message := range c.main.messages {
			hasContent = hasContent || message.Content != ""
		}
		if !hasContent {
			return nil
		}
	}
	rootID := "copilot:" + rawID
	parents := make(map[string]string)
	linkCalls := func(builder *copilotSessionBuilder, ownerID string) {
		for i := range builder.messages {
			for j := range builder.messages[i].ToolCalls {
				call := &builder.messages[i].ToolCalls[j]
				if id := c.spawns[call.ToolUseID]; id != "" {
					childID := copilotSubagentSessionID(rawID, id)
					if childID != ownerID {
						call.SubagentSessionID = childID
						parents[id] = ownerID
					}
				}
			}
		}
	}
	linkCalls(c.main, rootID)
	for _, id := range c.order {
		linkCalls(c.agent(id).builder, copilotSubagentSessionID(rawID, id))
	}
	root := c.main.result(path, machine, rootID, readCopilotWorkspaceName(path), info, storeByAgent[""], split)
	root.Session.MalformedLines = malformed
	results := []ParseResult{root}
	for _, id := range c.order {
		agent := c.agent(id)
		agent.builder.project = c.main.project
		usage := storeByAgent[id]
		if agent.builder.startedAt.IsZero() && len(usage) > 0 {
			agent.builder.startedAt = parseTimestamp(usage[0].OccurredAt)
			agent.builder.endedAt = parseTimestamp(usage[len(usage)-1].OccurredAt)
		}
		title := firstNonEmptyJSONLString(agent.title, agent.name, id)
		result := agent.builder.result(path, machine, copilotSubagentSessionID(rawID, id), title, info, usage, false)
		result.Session.AgentLabel = agent.name
		result.Session.ParentSessionID = firstNonEmptyJSONLString(parents[id], rootID)
		result.Session.RelationshipType = RelSubagent
		results = append(results, result)
	}
	return results
}
