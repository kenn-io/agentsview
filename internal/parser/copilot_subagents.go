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
	data                 gjson.Result
	timestamp            time.Time
	messages, receipts   int
	parentReceipts       int
	conversationReceipts int
}

func copilotCost(nanoAIU int64) money.Money {
	micros := nanoAIU / 100_000
	if nanoAIU%100_000 >= 50_000 {
		micros++
	}
	return money.Money{Microdollars: micros}
}

func addCopilotTotalModel(dst map[string]ParsedSessionTotalModel, key string, m ParsedSessionTotalModel) {
	acc := dst[key]
	acc.Model = key
	acc.InputTokens += m.InputTokens
	acc.OutputTokens += m.OutputTokens
	acc.ReasoningTokens += m.ReasoningTokens
	acc.CacheReadInputTokens += m.CacheReadInputTokens
	acc.CacheCreationInputTokens += m.CacheCreationInputTokens
	dst[key] = acc
}

func (b *copilotSessionBuilder) applyShutdowns(splitRoot, retainedUnidentifiedChild bool) *ParsedSessionTotal {
	var totalCost *money.Money
	preReceipt := make(map[string]ParsedSessionTotalModel)
	var postReceipt map[string]ParsedSessionTotalModel
	for _, shutdown := range b.shutdowns {
		data := shutdown.data
		if splitRoot {
			// Shutdown totals include all agents. Only "main" is attributable
			// to this session; the other buckets are agent types, not run IDs.
			if cost := data.Get("totalNanoAiu"); cost.Type == gjson.Number && cost.Num >= 0 &&
				!b.startedAt.IsZero() && !b.startedAt.Before(copilotUsageBasedPricingStartedAt) {
				value := copilotCost(cost.Int())
				totalCost = &value
			}
			segment := make(map[string]ParsedSessionTotalModel)
			data.Get("modelMetrics").ForEach(func(model, metrics gjson.Result) bool {
				if usage, ok := copilotTokenUsage(metrics.Get("usage")); ok {
					key := normalizeCopilotModel(model.Str)
					addCopilotTotalModel(segment, key, ParsedSessionTotalModel{
						Model:                    key,
						InputTokens:              int64(usage.InputTokens),
						OutputTokens:             int64(usage.OutputTokens),
						ReasoningTokens:          int64(usage.ReasoningTokens),
						CacheReadInputTokens:     int64(usage.CacheReadInputTokens),
						CacheCreationInputTokens: int64(usage.CacheCreationInputTokens),
					})
				}
				return true
			})
			if len(segment) > 0 {
				if shutdown.conversationReceipts == 0 {
					for key, m := range segment {
						addCopilotTotalModel(preReceipt, key, m)
					}
				} else {
					postReceipt = segment
				}
			}
			data = data.Get("agentMetrics.main")
			if !data.Exists() {
				continue
			}
		}
		receipts, totalReceipts := shutdown.receipts, len(b.usageRecords)
		if splitRoot {
			receipts, totalReceipts = shutdown.parentReceipts, b.parentUsageRecords
		}
		allowReportedCost := !splitRoot || !retainedUnidentifiedChild
		b.handleShutdown(data, shutdown.timestamp, shutdown.messages, receipts, totalReceipts, shutdown.conversationReceipts, allowReportedCost)
	}
	if !splitRoot {
		return nil
	}
	combined := make(map[string]ParsedSessionTotalModel, len(preReceipt)+len(postReceipt))
	for key, m := range preReceipt {
		addCopilotTotalModel(combined, key, m)
	}
	for key, m := range postReceipt {
		addCopilotTotalModel(combined, key, m)
	}
	if totalCost == nil && len(combined) == 0 {
		return nil
	}
	total := &ParsedSessionTotal{
		Source:        copilotReportedCostSource,
		SubagentScope: SubagentScopeIncluded,
		Cost:          totalCost,
		Models:        make([]ParsedSessionTotalModel, 0, len(combined)),
	}
	for _, m := range combined {
		total.Models = append(total.Models, m)
	}
	sort.Slice(total.Models, func(i, j int) bool { return total.Models[i].Model < total.Models[j].Model })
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
	unresolvedParentTools map[string]struct{}
	unidentifiedModels    map[string]string
	conversationReceipts  int
}

func newCopilotConversation() *copilotConversation {
	return &copilotConversation{
		main:                  newCopilotSessionBuilder(),
		agents:                make(map[string]*copilotSubagent),
		spawns:                make(map[string]string),
		unresolvedParentTools: make(map[string]struct{}),
		unidentifiedModels:    make(map[string]string),
	}
}

func newCopilotConversationWithSpawns(spawns map[string]string) *copilotConversation {
	conv := newCopilotConversation()
	for callID, agentID := range spawns {
		if callID != "" && agentID != "" {
			conv.spawns[callID] = agentID
		}
	}
	return conv
}

// recordSpawn links a spawning toolCallId to a real observed agentId.
// Child sessions are keyed exclusively by agentId so session identities stay
// stable across syncs even if lifecycle or store rows arrive in different order.
func (c *copilotConversation) recordSpawn(callID, agentID string) {
	if callID == "" || agentID == "" {
		return
	}
	if c.spawns[callID] == "" {
		c.spawns[callID] = agentID
	}
}

func (c *copilotConversation) resolvedSpawns() (map[string]string, bool) {
	for callID := range c.unresolvedParentTools {
		if c.spawns[callID] != "" {
			return maps.Clone(c.spawns), true
		}
	}
	return maps.Clone(c.spawns), false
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
	if typ == copilotEventUsageRecord {
		if _, ok := copilotTokenUsage(data.Get("usage")); ok {
			c.conversationReceipts++
		}
	}
	if strings.HasPrefix(typ, "subagent.") {
		callID := data.Get("toolCallId").Str
		if callID != "" {
			if id != "" {
				c.recordSpawn(callID, id)
			} else if existing := c.spawns[callID]; existing != "" {
				id = existing
			} else {
				c.unresolvedParentTools[callID] = struct{}{}
			}
		}
	}
	if id != "" && parentCallID != "" {
		c.recordSpawn(parentCallID, id)
	}
	if id == "" && parentCallID != "" {
		if existing := c.spawns[parentCallID]; existing != "" {
			id = existing
		} else {
			c.unresolvedParentTools[parentCallID] = struct{}{}
		}
	}
	if id == "" {
		if typ == "subagent.started" || typ == "subagent.configured" {
			if callID := data.Get("toolCallId").Str; callID != "" {
				if model := normalizeCopilotModel(data.Get("model").Str); model != "" {
					c.unidentifiedModels[callID] = model
				}
			}
		}
		beforeMsgs := len(c.main.messages)
		beforeRecords := len(c.main.usageRecords)
		beforeShutdowns := len(c.main.shutdowns)
		c.main.processLine(ctx, line)
		if len(c.main.usageRecords) > beforeRecords && parentCallID == "" {
			c.main.parentUsageRecords += len(c.main.usageRecords) - beforeRecords
		}
		if len(c.main.messages) > beforeMsgs && parentCallID != "" {
			if c.main.subagentMessageIdx == nil {
				c.main.subagentMessageIdx = make(map[int]bool)
			}
			idx := len(c.main.messages) - 1
			c.main.subagentMessageIdx[idx] = true
			if data.Get("model").Str == "" {
				if model := c.unidentifiedModels[parentCallID]; model != "" {
					c.main.messages[idx].Model = model
				}
			}
		}
		if len(c.main.shutdowns) > beforeShutdowns {
			last := &c.main.shutdowns[len(c.main.shutdowns)-1]
			last.parentReceipts = c.main.parentUsageRecords
			last.conversationReceipts = c.conversationReceipts
		}
		return
	}
	agent := c.agent(id)
	switch typ {
	case "subagent.started":
		if name := data.Get("agentName").Str; name != "" {
			agent.name = name
		}
		if title := data.Get("agentDisplayName").Str; title != "" {
			agent.title = title
		}
		if model := normalizeCopilotModel(data.Get("model").Str); model != "" {
			agent.builder.currentModel = model
		}
	case "subagent.configured":
		if model := normalizeCopilotModel(data.Get("model").Str); model != "" {
			agent.builder.currentModel = model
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
	storeByAgent := make(map[string][]ParsedUsageEvent)
	retainedUnidentifiedStore := false
	for _, event := range store {
		id := event.AgentID
		if id == "" && event.ParentToolCallID != "" {
			id = c.spawns[event.ParentToolCallID]
		}
		if id != "" && c.agents[id] == nil {
			// Child sessions are derived strictly from the durable transcript so
			// removing or rebuilding the optional store never changes session
			// membership or duplicates messages across parent and child.
			id = ""
		}
		if id == "" && event.HasOwnership && (event.AgentID != "" || event.ParentToolCallID != "") {
			retainedUnidentifiedStore = true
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
	retainedUnidentifiedChild := len(c.main.subagentMessageIdx) > 0 ||
		len(c.main.usageRecords) > c.main.parentUsageRecords ||
		retainedUnidentifiedStore
	root := c.main.result(path, machine, rootID, readCopilotWorkspaceName(path), info, storeByAgent[""], split, retainedUnidentifiedChild)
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
		result := agent.builder.result(path, machine, copilotSubagentSessionID(rawID, id), title, info, usage, false, false)
		result.Session.AgentLabel = agent.name
		result.Session.ParentSessionID = firstNonEmptyJSONLString(parents[id], rootID)
		result.Session.RelationshipType = RelSubagent
		results = append(results, result)
	}
	return results
}
