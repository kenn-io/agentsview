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

func (b *copilotSessionBuilder) applyShutdowns(splitRoot bool) *ParsedSessionTotal {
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
		b.handleShutdown(data, shutdown.timestamp, shutdown.messages, shutdown.receipts)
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

type copilotSpawnObservation struct {
	id           string
	timestamp    time.Time
	fromStart    bool
	isCompletion bool
}

type copilotConversation struct {
	main                  *copilotSessionBuilder
	agents                map[string]*copilotSubagent
	order                 []string
	spawns                map[string]string
	aliases               map[string]string
	transcriptFirst       map[string]copilotSpawnObservation
	transcriptAgentIDs    map[string][]string
	unresolvedParentTools map[string]struct{}
	ownershipLocked       bool
	conversationReceipts  int
}

func newCopilotConversation() *copilotConversation {
	return &copilotConversation{
		main:                  newCopilotSessionBuilder(),
		agents:                make(map[string]*copilotSubagent),
		spawns:                make(map[string]string),
		aliases:               make(map[string]string),
		transcriptFirst:       make(map[string]copilotSpawnObservation),
		transcriptAgentIDs:    make(map[string][]string),
		unresolvedParentTools: make(map[string]struct{}),
	}
}

func newCopilotConversationWithOwnership(
	spawns, aliases map[string]string,
) *copilotConversation {
	conv := newCopilotConversation()
	conv.ownershipLocked = true
	for callID, agentID := range spawns {
		if callID != "" && agentID != "" {
			conv.spawns[callID] = agentID
		}
	}
	for rawID, canonID := range aliases {
		if rawID != "" && canonID != "" {
			conv.aliases[rawID] = canonID
		}
	}
	return conv
}

func (c *copilotConversation) canonicalID(id string) string {
	if mapped := c.aliases[id]; mapped != "" {
		return mapped
	}
	return id
}

func copilotEventTimestamp(line string) time.Time {
	if occurred := parseTimestamp(gjson.Get(line, "occurredAt").Str); !occurred.IsZero() {
		return occurred
	}
	return parseTimestamp(gjson.Get(line, "timestamp").Str)
}

func isCanonicalSpawnTarget(spawns map[string]string, id string) bool {
	for _, target := range spawns {
		if target == id {
			return true
		}
	}
	return false
}

// bindSpawn associates a spawning toolCallId with its child identity.
// The first observed identity for a spawn stays canonical so later
// confirmation of an agentId never forks an already-archived child session.
func (c *copilotConversation) bindSpawn(callID, id string, ts time.Time, fromStart, isCompletion bool) {
	if callID == "" || id == "" {
		return
	}
	if !strings.HasPrefix(id, "tool-") {
		c.transcriptAgentIDs[callID] = append(c.transcriptAgentIDs[callID], id)
	}
	if _, seen := c.transcriptFirst[callID]; !seen || (fromStart && !c.transcriptFirst[callID].fromStart) {
		c.transcriptFirst[callID] = copilotSpawnObservation{
			id:           id,
			timestamp:    ts,
			fromStart:    fromStart,
			isCompletion: isCompletion,
		}
	}
	if c.ownershipLocked {
		return
	}
	if existing := c.spawns[callID]; existing != "" {
		if id != existing && !strings.HasPrefix(id, "tool-") &&
			c.aliases[id] == "" && !isCanonicalSpawnTarget(c.spawns, id) {
			c.aliases[id] = existing
		}
		return
	}
	c.spawns[callID] = c.canonicalID(id)
}

func chooseCanonicalSpawn(
	txObs copilotSpawnObservation, hasTx bool,
	storeObs copilotSpawnObservation, hasStore bool,
) string {
	switch {
	case hasTx && !hasStore:
		return txObs.id
	case hasStore && !hasTx:
		return storeObs.id
	case !hasTx && !hasStore:
		return ""
	case txObs.fromStart:
		return txObs.id
	case !storeObs.timestamp.IsZero() && !txObs.timestamp.IsZero():
		if storeObs.timestamp.Before(txObs.timestamp) {
			return storeObs.id
		}
		if txObs.timestamp.Before(storeObs.timestamp) {
			return txObs.id
		}
	}
	if txObs.isCompletion {
		return storeObs.id
	}
	return txObs.id
}

func (c *copilotConversation) computeOwnership(
	store []copilotStoreUsageEvent,
) (map[string]string, map[string]string) {
	if c.ownershipLocked {
		return maps.Clone(c.spawns), maps.Clone(c.aliases)
	}
	storeFirst := make(map[string]copilotSpawnObservation)
	storeAgentIDs := make(map[string][]string)
	var callOrder []string
	seenCall := make(map[string]bool)
	recordCall := func(callID string) {
		if callID != "" && !seenCall[callID] {
			seenCall[callID] = true
			callOrder = append(callOrder, callID)
		}
	}
	for callID := range c.transcriptFirst {
		recordCall(callID)
	}
	for _, event := range store {
		if event.ParentToolCallID == "" {
			continue
		}
		callID := event.ParentToolCallID
		recordCall(callID)
		id := event.AgentID
		if id == "" {
			id = "tool-" + callID
		} else {
			storeAgentIDs[callID] = append(storeAgentIDs[callID], id)
		}
		if _, seen := storeFirst[callID]; !seen {
			storeFirst[callID] = copilotSpawnObservation{
				id:        id,
				timestamp: parseTimestamp(event.OccurredAt),
			}
		}
	}
	sort.Strings(callOrder)

	spawns := make(map[string]string, len(callOrder))
	aliases := make(map[string]string)
	for _, callID := range callOrder {
		txObs, hasTx := c.transcriptFirst[callID]
		stObs, hasSt := storeFirst[callID]
		if canon := chooseCanonicalSpawn(txObs, hasTx, stObs, hasSt); canon != "" {
			spawns[callID] = canon
		}
	}
	addAlias := func(callID, rawID string) {
		canon := spawns[callID]
		if canon == "" || rawID == "" || rawID == canon || strings.HasPrefix(rawID, "tool-") {
			return
		}
		if aliases[rawID] == "" && !isCanonicalSpawnTarget(spawns, rawID) {
			aliases[rawID] = canon
		}
	}
	for _, callID := range callOrder {
		for _, rawID := range c.transcriptAgentIDs[callID] {
			addAlias(callID, rawID)
		}
		for _, rawID := range storeAgentIDs[callID] {
			addAlias(callID, rawID)
		}
	}
	// Resolve any spawn whose canonical target was itself aliased by another spawn.
	for _, callID := range callOrder {
		if mapped := aliases[spawns[callID]]; mapped != "" {
			spawns[callID] = mapped
		}
	}
	return spawns, aliases
}

func (c *copilotConversation) resolvedOwnership(
	store []copilotStoreUsageEvent,
) (map[string]string, map[string]string, bool) {
	spawns, aliases := c.computeOwnership(store)
	for callID := range c.unresolvedParentTools {
		if spawns[callID] != "" {
			return spawns, aliases, true
		}
	}
	for callID, prev := range c.spawns {
		if spawns[callID] != "" && spawns[callID] != prev {
			return spawns, aliases, true
		}
	}
	for rawID, target := range aliases {
		if target != "" && target != rawID && c.agents[rawID] != nil {
			return spawns, aliases, true
		}
	}
	c.spawns = spawns
	c.aliases = aliases
	return spawns, aliases, false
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
	ts := copilotEventTimestamp(line)
	parentCallID := data.Get("parentToolCallId").Str
	if typ == copilotEventUsageRecord {
		if _, ok := copilotTokenUsage(data.Get("usage")); ok {
			c.conversationReceipts++
		}
	}
	if strings.HasPrefix(typ, "subagent.") {
		callID := data.Get("toolCallId").Str
		if callID != "" {
			fromStart := typ == "subagent.started"
			isCompletion := typ == "subagent.completed" || typ == "subagent.failed"
			if id != "" {
				c.bindSpawn(callID, id, ts, fromStart, isCompletion)
			} else if existing := c.spawns[callID]; existing != "" {
				id = existing
				if fromStart {
					c.bindSpawn(callID, existing, ts, true, false)
				}
			} else if fromStart {
				id = "tool-" + callID
				c.bindSpawn(callID, id, ts, true, false)
			} else {
				c.unresolvedParentTools[callID] = struct{}{}
			}
		}
	}
	if id != "" && parentCallID != "" {
		c.bindSpawn(parentCallID, id, ts, false, false)
	}
	if id != "" {
		id = c.canonicalID(id)
	} else if parentCallID != "" {
		if existing := c.spawns[parentCallID]; existing != "" {
			id = existing
		} else {
			c.unresolvedParentTools[parentCallID] = struct{}{}
		}
	}
	if id == "" {
		beforeShutdowns := len(c.main.shutdowns)
		c.main.processLine(ctx, line)
		if len(c.main.shutdowns) > beforeShutdowns {
			c.main.shutdowns[len(c.main.shutdowns)-1].conversationReceipts = c.conversationReceipts
		}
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
	c.spawns, c.aliases = c.computeOwnership(store)
	storeByAgent := make(map[string][]ParsedUsageEvent)
	for _, event := range store {
		id := c.canonicalID(event.AgentID)
		if id == "" && event.ParentToolCallID != "" {
			id = c.spawns[event.ParentToolCallID]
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
