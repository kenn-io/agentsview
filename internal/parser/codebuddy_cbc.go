package parser

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/stringutil"
)

// CodeBuddy CLI and IDE 5.x write CBC JSONL transcripts under
// <home>/projects/<project>/<session>.jsonl (with subagents under
// <session>/subagents/agent-*.jsonl and large tool outputs under
// <session>/tool-results/). Each line is a history item linked by parentId
// (and logicalParentId across compaction), plus producer custom items for
// titles, usage snapshots, and rewind notices.

const codebuddyCatalogDBName = "codebuddy.db"

var (
	codebuddyCBCCustomTypes = map[string]bool{
		"custom-title": true, "ai-title": true, "file-history-snapshot": true,
		"summary": true, "topic": true, "goal-result": true,
		"goal-progress": true, "goal-state": true, "turn-metrics": true,
		"resend-fork-notice": true, "acp-terminal-state": true,
		"request-recovery": true, "model-usage": true, "credit-usage": true,
		"context-usage": true, "checkpoint-restore": true,
	}
	codebuddyRuntimeAgents = map[string]bool{
		"cli": true, "craft": true, "codebuddy-ide-4.x": true, "compact": true,
	}
	codebuddySystemReminderRe = regexp.MustCompile(`(?s)<system-reminder(?:\s[^>]*)?>.*?</system-reminder>`)
	codebuddyContextRefRe     = regexp.MustCompile(`(?s)^<context\s+ref="[^"]*"[^>]*>.*</context>$`)
	codebuddyBashInputRe      = regexp.MustCompile(`(?s)<bash-input>(.*?)</bash-input>`)
	codebuddyLocalCommandRe   = regexp.MustCompile(`(?s)^<local-command-(?:stdout|stderr)>.*</local-command-(?:stdout|stderr)>$`)
	codebuddyAskAnswerLineRe  = regexp.MustCompile(`^\s*·\s*(.*?)\s*→\s*(.*)$`)
	codebuddyCompactSummaryRe = regexp.MustCompile(`(?i)<cb_summary\b|<conversation_history_summary\b|data-role=["']compact-summary["']`)
	codebuddyTeammateTagRe    = regexp.MustCompile(`<teammate-message\b[^>]*>|</teammate-message\s*>`)
	codebuddyTeammateSummary  = regexp.MustCompile(`^<teammate-message\b[^>]*\bsummary="([^"]*)"`)
	codebuddyImagePathRe      = regexp.MustCompile(`(?s)\s*<image_local_path>.*?</image_local_path>\s*`)
	codebuddyImageMentionRe   = regexp.MustCompile(`(^|\s)@image#\d+:(?:"(?:\\.|[^"\\])*"|\S+)`)
)

type codebuddyPersistedOutputs func(ctx context.Context, path string) (string, bool, error)

type codebuddyCBCParseInput struct {
	root      string
	path      string
	project   string
	machine   string
	persisted codebuddyPersistedOutputs
}

type codebuddyCBCItem struct {
	index           int
	id              string
	parentID        string
	logicalParentID string
	itemType        string
	role            string
	timestamp       time.Time
	raw             gjson.Result
}

func (it codebuddyCBCItem) providerData() gjson.Result { return it.raw.Get("providerData") }
func (it codebuddyCBCItem) custom() bool               { return codebuddyCBCCustomTypes[it.itemType] }

type codebuddyTitleFact struct {
	kind      string
	text      string
	timestamp int64
	index     int
}

type codebuddyCBCTranscript struct {
	items      []codebuddyCBCItem
	malformed  int
	truncated  bool
	sessionID  string
	cwd        string
	firstTime  time.Time
	lastTime   time.Time
	titleFacts []codebuddyTitleFact
	entrypoint string
	teamMember string
	speaker    string
	stopReason string
	size       int64
	mtime      int64
}

type codebuddyCBCIdentity struct {
	rawID       string
	parentRawID string
	runtimeID   string
	subagent    bool
}

func codebuddyCBCIdentityForPath(path string) codebuddyCBCIdentity {
	clean := filepath.Clean(path)
	stem := strings.TrimSuffix(filepath.Base(clean), ".jsonl")
	dir := filepath.Dir(clean)
	if filepath.Base(dir) == "subagents" {
		parent := filepath.Base(filepath.Dir(dir))
		return codebuddyCBCIdentity{
			rawID:       parent + ":subagent:" + stem,
			parentRawID: parent,
			runtimeID:   stem,
			subagent:    true,
		}
	}
	return codebuddyCBCIdentity{rawID: stem, runtimeID: stem}
}

func parseCodeBuddyCBCFile(
	ctx context.Context, in codebuddyCBCParseInput,
) (ParseResult, bool, error) {
	t, err := readCodeBuddyCBCTranscript(ctx, in.path)
	if err != nil {
		return ParseResult{}, false, err
	}
	ident := codebuddyCBCIdentityForPath(in.path)
	if t.sessionID != "" && !ident.subagent {
		ident.runtimeID = t.sessionID
	}

	active, trailingEmptyRewind := codebuddyCBCReplay(t.items)
	var taskIdx int
	var hasTask bool
	if ident.subagent {
		taskIdx, hasTask = codebuddyTeamTaskAssignment(t.items)
	}
	built, err := buildCodeBuddyCBCMessages(ctx, t.items, active, in.persisted, taskIdx, hasTask)
	if err != nil {
		return ParseResult{}, false, err
	}
	emptyRewind := trailingEmptyRewind && codebuddyCBCHasConversationItem(t.items)
	if len(built.messages) == 0 && !t.truncated && !emptyRewind {
		return ParseResult{}, false, nil
	}

	project := in.project
	if t.cwd != "" {
		if extracted := ExtractProjectFromCwdWithBranchContext(ctx, t.cwd, ""); extracted != "" {
			project = extracted
		}
	}
	if project == "" {
		project = GetProjectName(in.project)
	}

	customTitle, generatedTitle := codebuddyCBCTitles(t.titleFacts)
	title := firstNonEmptyJSONLString(customTitle, generatedTitle)

	sess := ParsedSession{
		ID:               "codebuddy:" + ident.rawID,
		Project:          project,
		Machine:          in.machine,
		Agent:            AgentCodeBuddy,
		Entrypoint:       t.entrypoint,
		SourceSessionID:  ident.runtimeID,
		Cwd:              t.cwd,
		MalformedLines:   t.malformed,
		IsTruncated:      t.truncated,
		FirstMessage:     built.firstMessage,
		MessageCount:     len(built.messages),
		UserMessageCount: built.userCount,
		StartedAt:        earlierTime(t.firstTime, built.startedAt),
		EndedAt:          laterTime(t.lastTime, built.endedAt),
		File: FileInfo{
			Path:  in.path,
			Size:  t.size,
			Mtime: t.mtime,
		},
	}
	if t.teamMember != "" {
		sess.AgentLabel = t.teamMember
	} else if ident.subagent {
		sess.AgentLabel = t.speaker
	}
	if ident.subagent {
		sess.ParentSessionID = "codebuddy:" + ident.parentRawID
		sess.RelationshipType = RelSubagent
	} else if meta := readCodeBuddyCatalogMeta(ctx, in.root, ident.runtimeID); meta != nil {
		title = firstNonEmptyJSONLString(meta.customTitle, customTitle, meta.title, generatedTitle)
		if meta.forkParentID != "" && meta.forkParentID != ident.rawID {
			sess.ParentSessionID = "codebuddy:" + meta.forkParentID
			sess.RelationshipType = RelFork
		}
	}
	if title == "" && built.firstMessage != "" {
		title = truncate(built.firstMessage, 80)
	}
	sess.SessionName = title
	sess.TerminationStatus = Classify(built.messages, codebuddyStopReason(t.stopReason, built.messages), t.truncated)
	accumulateMessageTokenUsage(&sess, built.messages)

	if !ident.subagent && len(built.subagentCalls) > 0 {
		for m := range built.messages {
			for c := range built.messages[m].ToolCalls {
				call := &built.messages[m].ToolCalls[c]
				if agentID, ok := built.subagentCalls[call.ToolUseID]; ok {
					call.SubagentSessionID = "codebuddy:" + ident.rawID + ":subagent:" + agentID
				}
			}
		}
	}

	return ParseResult{Session: sess, Messages: built.messages}, true, nil
}

func readCodeBuddyCBCTranscript(ctx context.Context, path string) (*codebuddyCBCTranscript, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	t := &codebuddyCBCTranscript{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
	}
	lr := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(lr)
	lastLineValid := true
	lastLineHasData := false
	index := 0
	for {
		line, ok := lr.next()
		if !ok {
			break
		}
		lastLineHasData = strings.TrimSpace(line) != ""
		if !gjson.Valid(line) {
			lastLineValid = false
			t.malformed++
			continue
		}
		lastLineValid = true
		root := gjson.Parse(line)
		if !root.IsObject() {
			t.malformed++
			continue
		}
		t.observe(root)
		itemType := root.Get("type").Str
		if itemType == "session-meta" {
			t.observeMeta(root)
			continue
		}
		switch itemType {
		case "custom-title", "ai-title", "topic":
			t.addTitleFact(root, index)
		case "acp-terminal-state":
			if reason := root.Get("stopReason").Str; reason != "" {
				t.stopReason = reason
			}
		}
		t.items = append(t.items, codebuddyCBCItem{
			index:           index,
			id:              root.Get("id").Str,
			parentID:        root.Get("parentId").Str,
			logicalParentID: root.Get("logicalParentId").Str,
			itemType:        itemType,
			role:            root.Get("role").Str,
			timestamp:       codebuddyCBCTimestamp(root.Get("timestamp")),
			raw:             root,
		})
		index++
	}
	if err := lr.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	t.malformed += lr.SkippedLines()
	t.truncated = lastLineHasData && !lastLineValid && !fileEndsWithNewline(f, info.Size())
	if t.truncated && t.malformed > 0 {
		t.malformed--
	}
	return t, nil
}

func (t *codebuddyCBCTranscript) observe(root gjson.Result) {
	if ts := codebuddyCBCTimestamp(root.Get("timestamp")); !ts.IsZero() {
		if t.firstTime.IsZero() || ts.Before(t.firstTime) {
			t.firstTime = ts
		}
		if ts.After(t.lastTime) {
			t.lastTime = ts
		}
	}
	if sid := root.Get("sessionId").Str; t.sessionID == "" && sid != "" {
		t.sessionID = sid
	}
	if cwd := root.Get("cwd").Str; t.cwd == "" && cwd != "" {
		t.cwd = cwd
	}
	agent := strings.TrimSpace(root.Get("providerData.agent").Str)
	if t.speaker == "" && agent != "" && !codebuddyRuntimeAgents[agent] {
		t.speaker = agent
	}
	if t.entrypoint == "" {
		switch agent {
		case "cli":
			t.entrypoint = "cli"
		case "craft":
			t.entrypoint = "ide"
		case "codebuddy-ide-4.x":
			t.entrypoint = "ide-4.x"
		}
	}
}

func (t *codebuddyCBCTranscript) observeMeta(root gjson.Result) {
	meta := root.Get("meta")
	if member := meta.Get("teamContext.memberName").Str; member != "" {
		t.teamMember = member
	}
	meta.Get(`codebuddy\.ai/sessionTitle`).ForEach(func(_, fact gjson.Result) bool {
		t.addTitleFact(fact, -1)
		return true
	})
}

func (t *codebuddyCBCTranscript) addTitleFact(fact gjson.Result, index int) {
	kind := fact.Get("type").Str
	field := map[string]string{
		"custom-title": "customTitle", "ai-title": "aiTitle", "topic": "topic",
	}[kind]
	if field == "" {
		return
	}
	text := strings.TrimSpace(fact.Get(field).Str)
	if text == "" {
		return
	}
	t.titleFacts = append(t.titleFacts, codebuddyTitleFact{
		kind: kind, text: text, timestamp: fact.Get("timestamp").Int(), index: index,
	})
}

func codebuddyCBCTimestamp(v gjson.Result) time.Time {
	switch v.Type {
	case gjson.Number:
		if ms := v.Int(); ms > 0 {
			return time.UnixMilli(ms)
		}
	case gjson.String:
		if ts, err := time.Parse(time.RFC3339Nano, v.Str); err == nil {
			return ts
		}
	default:
	}
	return time.Time{}
}

func codebuddyCBCTitles(facts []codebuddyTitleFact) (custom, generated string) {
	ordered := slices.Clone(facts)
	slices.SortStableFunc(ordered, func(a, b codebuddyTitleFact) int {
		switch {
		case a.timestamp < b.timestamp:
			return -1
		case a.timestamp > b.timestamp:
			return 1
		}
		return a.index - b.index
	})
	pick := func(kind string) string {
		for _, fact := range slices.Backward(ordered) {
			if fact.kind != kind {
				continue
			}
			if kind == "custom-title" {
				cleaned := codebuddyStripImagePaths(fact.text)
				cleaned = codebuddyImageMentionRe.ReplaceAllString(cleaned, "$1")
				if text := strings.Join(strings.Fields(cleaned), " "); text != "" {
					return text
				}
				continue
			}
			text := strings.TrimSpace(fact.text)
			if text != "" && text != "(No content)" && text != "/compact" && codebuddyStripImagePaths(text) != "" {
				return text
			}
		}
		return ""
	}
	custom = pick("custom-title")
	generated = firstNonEmptyJSONLString(pick("ai-title"), pick("topic"))
	return custom, generated
}

func codebuddyStripImagePaths(text string) string {
	text = codebuddyImagePathRe.ReplaceAllString(text, " ")
	if i := strings.Index(text, "<image_local_path>"); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}

// codebuddyCBCReplay returns the indexes of the active conversation path,
// following CodeBuddy CLI's parentId/logicalParentId replay rules, plus
// standalone model-usage items attached to that path. It also reports when a
// trailing resend-fork-notice rewinds the active path to empty.
func codebuddyCBCReplay(items []codebuddyCBCItem) ([]int, bool) {
	var hasCompacted, hasParent, hasFilter bool
	for _, it := range items {
		if it.logicalParentID != "" && it.parentID == "" {
			hasCompacted = true
		}
		if it.parentID != "" {
			hasParent = true
		}
		if it.providerData().Get("contentFilterNotice").Bool() {
			hasFilter = true
		}
	}

	var path []int
	lastResend := codebuddyLastResendIndex(items)
	trailingResend := false
	if lastResend >= 0 {
		// Split around the final rewind notice so links in discarded history
		// before it cannot alter how an unlinked replacement suffix replays.
		var prefix []int
		if noticeParent := items[lastResend].parentID; noticeParent != "" {
			prefix = codebuddyActiveHistory(items[:lastResend], noticeParent, hasCompacted)
		}
		var suffix []int
		suffixHasLinks := false
		suffixLeaf := ""
		for i := lastResend + 1; i < len(items); i++ {
			it := items[i]
			if it.parentID != "" || it.logicalParentID != "" {
				suffixHasLinks = true
			}
			if !it.custom() {
				suffix = append(suffix, i)
				if it.id != "" {
					suffixLeaf = it.id
				}
			}
		}
		switch {
		case len(suffix) == 0:
			trailingResend = true
			path = prefix
		case suffixHasLinks && suffixLeaf != "":
			path = codebuddyActiveHistory(items, suffixLeaf, hasCompacted)
		default:
			path = slices.Concat(prefix, suffix)
		}
	} else if !hasParent || !hasFilter {
		path = make([]int, 0, len(items))
		for i, it := range items {
			if !it.custom() {
				path = append(path, i)
			}
		}
	} else {
		path = codebuddyActiveHistory(items, codebuddyColdStartTarget(items), hasCompacted)
	}

	trailingEmptyRewind := trailingResend && len(path) == 0
	onPath := make(map[string]bool, len(path))
	onPathUsage := make(map[string]bool, len(path))
	for _, idx := range path {
		if items[idx].id != "" {
			onPath[items[idx].id] = true
		}
		if key := codebuddyUsageIdentity(items[idx].providerData()); key != "" {
			onPathUsage[key] = true
		}
	}
	out := slices.Clone(path)
	for i, it := range items {
		if it.itemType != "model-usage" {
			continue
		}
		if it.parentID != "" {
			if onPath[it.parentID] {
				out = append(out, i)
			}
			continue
		}
		// Unparented model-usage records attach if they supplement a retained
		// response's billing identity, or if they belong to the active segment
		// (whole file when there is no rewind, or the post-rewind suffix).
		if key := codebuddyUsageIdentity(it.providerData()); key != "" && onPathUsage[key] {
			out = append(out, i)
		} else if lastResend < 0 || (!trailingResend && i > lastResend) {
			out = append(out, i)
		}
	}
	if len(out) == len(path) {
		return path, trailingEmptyRewind
	}
	sort.Ints(out)
	return out, trailingEmptyRewind
}

func codebuddyLastResendIndex(items []codebuddyCBCItem) int {
	for i, it := range slices.Backward(items) {
		if it.itemType == "resend-fork-notice" {
			return i
		}
	}
	return -1
}

func codebuddyCBCHasConversationItem(items []codebuddyCBCItem) bool {
	for _, it := range items {
		switch it.itemType {
		case "message", "reasoning", "function_call", "function_call_result":
			return true
		}
	}
	return false
}

func codebuddyColdStartTarget(items []codebuddyCBCItem) string {
	notice := -1
	for i, it := range slices.Backward(items) {
		if it.itemType == "resend-fork-notice" {
			notice = i
			break
		}
	}
	if notice >= 0 {
		for i := len(items) - 1; i > notice; i-- {
			if items[i].id != "" && !items[i].custom() {
				return items[i].id
			}
		}
		return items[notice].parentID
	}
	for _, it := range slices.Backward(items) {
		if it.id != "" && !it.custom() {
			return it.id
		}
	}
	return ""
}

func codebuddyActiveHistory(items []codebuddyCBCItem, target string, hasCompacted bool) []int {
	if target == "" {
		return nil
	}
	var picked []int
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].id != target {
			continue
		}
		picked = append(picked, i)
		for i-1 >= 0 && items[i-1].id == target {
			i--
			picked = append(picked, i)
		}
		it := items[i]
		next := it.parentID
		if next == "" && (hasCompacted || i == len(items)-1 || it.providerData().Get("agent").Str == "compact") {
			next = it.logicalParentID
		}
		target = next
		if target == "" {
			break
		}
	}
	slices.Reverse(picked)
	out := picked[:0]
	for _, idx := range picked {
		if !items[idx].custom() {
			out = append(out, idx)
		}
	}
	return out
}

// --- Message builder ---

type codebuddyCBCBuilt struct {
	messages      []ParsedMessage
	firstMessage  string
	userCount     int
	startedAt     time.Time
	endedAt       time.Time
	subagentCalls map[string]string
}

type codebuddyCBCBuilder struct {
	persisted       codebuddyPersistedOutputs
	taskAssignment  int
	hasTask         bool
	built           codebuddyCBCBuilt
	current         *ParsedMessage
	groupKey        string
	texts           []string
	thoughts        []string
	currentUsage    codebuddyCBCUsage
	hasCurrentUsage bool
	currentUsageKey string
	mergedUsage     map[string]codebuddyCBCUsage
	claimedUsage    map[string]bool
}

func buildCodeBuddyCBCMessages(
	ctx context.Context,
	items []codebuddyCBCItem,
	indexes []int,
	persisted codebuddyPersistedOutputs,
	taskAssignment int,
	hasTask bool,
) (codebuddyCBCBuilt, error) {
	b := &codebuddyCBCBuilder{
		persisted:      persisted,
		taskAssignment: taskAssignment,
		hasTask:        hasTask,
		built:          codebuddyCBCBuilt{subagentCalls: map[string]string{}},
		mergedUsage:    collectCodeBuddyCBCUsage(items, indexes),
		claimedUsage:   map[string]bool{},
	}
	for n, idx := range indexes {
		if err := contextErrEvery(ctx, n); err != nil {
			return codebuddyCBCBuilt{}, err
		}
		if err := b.add(ctx, items[idx]); err != nil {
			return codebuddyCBCBuilt{}, err
		}
	}
	b.flush()
	for i := range b.built.messages {
		b.built.messages[i].Ordinal = i
	}
	return b.built, nil
}

// collectCodeBuddyCBCUsage merges all partial usage observations per billing
// identity across the replayed path before messages are emitted, so partial
// counts arriving in any order combine cleanly and clamp once on apply.
func collectCodeBuddyCBCUsage(items []codebuddyCBCItem, indexes []int) map[string]codebuddyCBCUsage {
	merged := map[string]codebuddyCBCUsage{}
	for _, idx := range indexes {
		pd := items[idx].providerData()
		key := codebuddyUsageIdentity(pd)
		if key == "" {
			continue
		}
		u, ok := codebuddyCBCUsageFrom(pd)
		if !ok {
			continue
		}
		if prev, exists := merged[key]; exists {
			u = mergeCodeBuddyCBCUsage(prev, u)
		}
		merged[key] = u
	}
	return merged
}

func (b *codebuddyCBCBuilder) observeTime(ts time.Time) {
	if ts.IsZero() {
		return
	}
	if b.built.startedAt.IsZero() || ts.Before(b.built.startedAt) {
		b.built.startedAt = ts
	}
	if ts.After(b.built.endedAt) {
		b.built.endedAt = ts
	}
}

func (b *codebuddyCBCBuilder) add(ctx context.Context, it codebuddyCBCItem) error {
	b.observeTime(it.timestamp)
	pd := it.providerData()
	switch it.itemType {
	case "message":
		switch it.role {
		case "user":
			b.flush()
			b.addUser(it)
		case "assistant":
			b.addAssistantText(it)
		case "system":
			b.flush()
			b.appendSystem(it, codebuddyCBCText(it.raw.Get("content")), "system", "")
		}
	case "reasoning":
		b.startGroup(it)
		if text := codebuddyCBCReasoning(it); text != "" {
			b.thoughts = append(b.thoughts, text)
		}
		b.addUsage(it)
	case "function_call":
		b.startGroup(it)
		b.addCall(ctx, it)
		b.addUsage(it)
	case "function_call_result":
		b.flush()
		return b.addResult(ctx, it)
	case "model-usage":
		if b.current != nil && b.groupKey == codebuddyGroupKey(it) {
			b.addUsage(it)
			return nil
		}
		b.flush()
		if u, ok := codebuddyCBCUsageFrom(pd); ok {
			b.addStandaloneUsage(it, pd, u)
		}
	}
	return nil
}

func codebuddyGroupKey(it codebuddyCBCItem) string {
	pd := it.providerData()
	if id := pd.Get("messageId").Str; id != "" {
		key := firstNonEmptyJSONLString(pd.Get("conversationRequestId").Str, pd.Get("rootRequestId").Str) + ":" + id
		if pd.Get("agent").Str != "codebuddy-ide-4.x" {
			if step := pd.Get("stepSeq"); step.Type == gjson.Number {
				key += ":" + strconv.FormatInt(step.Int(), 10)
			}
		}
		return key
	}
	base, _, _ := strings.Cut(it.id, ":")
	return "item:" + base
}

func (b *codebuddyCBCBuilder) startGroup(it codebuddyCBCItem) {
	key := codebuddyGroupKey(it)
	if b.current != nil && b.groupKey == key {
		return
	}
	b.flush()
	b.current = &ParsedMessage{
		Role:      RoleAssistant,
		Timestamp: it.timestamp,
		Model:     codebuddyCBCModel(it.providerData()),
	}
	b.groupKey = key
}

func (b *codebuddyCBCBuilder) addAssistantText(it codebuddyCBCItem) {
	pd := it.providerData()
	text := codebuddyCBCText(it.raw.Get("content"))
	if pd.Get("hookStatus").Exists() || pd.Get("error").Exists() || pd.Get("contentFilterNotice").Bool() {
		b.flush()
		subtype := "interrupted"
		switch {
		case pd.Get("hookStatus").Exists():
			subtype = "stop_hook"
		case pd.Get("contentFilterNotice").Bool():
			subtype = "content_filter"
		case pd.Get("error.message").Str != "" && pd.Get("error.message").Str != "Interrupted by user":
			subtype = "api_error"
			text = firstNonEmptyJSONLString(text, pd.Get("error.message").Str)
		}
		b.appendSystem(it, text, "system", subtype)
		return
	}
	b.startGroup(it)
	if text != "" {
		b.texts = append(b.texts, text)
	}
	if it.raw.Get("status").Str == "incomplete" {
		b.current.StopReason = "incomplete"
	}
	b.addUsage(it)
}

func (b *codebuddyCBCBuilder) addCall(ctx context.Context, it codebuddyCBCItem) {
	name := it.raw.Get("name").Str
	callID := it.raw.Get("callId").Str
	if name == "" {
		return
	}
	args := it.raw.Get("arguments")
	input := args.Raw
	if args.Type == gjson.String {
		input = args.Str
	}
	if strings.TrimSpace(input) == "" {
		input = "{}"
	}
	call := ParsedToolCall{
		ToolUseID: callID,
		ToolName:  name,
		Category:  NormalizeToolCategory(name),
		InputJSON: input,
		Rendering: ToolUseRendering(name, input),
	}
	switch name {
	case "Skill", "skill":
		call.SkillName = gjson.Get(input, "skill").Str
	default:
		call.SkillName = inferToolSkillName(ctx, name, input)
	}
	if call.Rendering == "" {
		call.Rendering = "[Tool: " + name + "]"
	}
	b.current.ToolCalls = append(b.current.ToolCalls, call)
	b.current.HasToolUse = true
}

func (b *codebuddyCBCBuilder) addResult(ctx context.Context, it codebuddyCBCItem) error {
	callID := it.raw.Get("callId").Str
	if callID == "" {
		return nil
	}
	pd := it.providerData()
	output := codebuddyCBCToolOutput(it)
	unresolved := false
	if path := codebuddyPersistedPath(output, pd); path != "" && b.persisted != nil {
		full, ok, err := b.persisted(ctx, path)
		if err != nil {
			return err
		}
		if ok {
			output = full
		} else {
			unresolved = true
		}
	}
	if sub := pd.Get("toolResult.subAgent.sessionId").Str; sub != "" {
		b.built.subagentCalls[callID] = sub
	}
	status := ""
	if it.raw.Get("status").Str == "incomplete" || pd.Get("toolResult.error").Exists() {
		status = "errored"
	}
	quoted, _ := json.Marshal(output, jsontext.AllowInvalidUTF8(true))
	result := ParsedToolResult{
		ToolUseID:                 callID,
		Source:                    "tool_result",
		Status:                    status,
		ContentLength:             len(output),
		ContentRaw:                string(quoted),
		PersistedOutputUnresolved: unresolved,
	}
	if it.raw.Get("name").Str == "AskUserQuestion" {
		if answers := codebuddyAskUserAnswers(output); len(answers) > 0 {
			content := strings.Join(answers, "\n")
			b.built.messages = append(b.built.messages, ParsedMessage{
				Role: RoleUser, Content: content, DialogueText: new(content),
				Timestamp: it.timestamp, ContentLength: len(content),
				ToolResults: []ParsedToolResult{result},
				SourceUUID:  it.id, SourceParentUUID: it.parentID,
				SourceType: "user", SourceSubtype: "ask_user_answer",
			})
			b.built.userCount++
			return nil
		}
	}
	b.built.messages = append(b.built.messages, ParsedMessage{
		Role: RoleUser, Timestamp: it.timestamp, ContentLength: len(output),
		ToolResults: []ParsedToolResult{result},
		SourceUUID:  it.id, SourceType: "user", SourceSubtype: SourceSubtypeToolResult,
	})
	return nil
}

func (b *codebuddyCBCBuilder) addUsage(it codebuddyCBCItem) {
	if b.current == nil {
		return
	}
	pd := it.providerData()
	key := codebuddyUsageIdentity(pd)
	if key != "" {
		if b.claimedUsage[key] || b.hasCurrentUsage {
			return
		}
		u, ok := b.mergedUsage[key]
		if !ok {
			return
		}
		b.claimedUsage[key] = true
		b.currentUsage = u
		b.hasCurrentUsage = true
		b.currentUsageKey = key
		u.apply(b.current)
		b.current.SourceUUID = key
		return
	}
	u, ok := codebuddyCBCUsageFrom(pd)
	if !ok {
		return
	}
	if b.hasCurrentUsage {
		if b.currentUsageKey != "" {
			return
		}
		u = mergeCodeBuddyCBCUsage(b.currentUsage, u)
	}
	b.currentUsage = u
	b.hasCurrentUsage = true
	u.apply(b.current)
}

func (b *codebuddyCBCBuilder) addStandaloneUsage(it codebuddyCBCItem, pd gjson.Result, u codebuddyCBCUsage) {
	key := codebuddyUsageIdentity(pd)
	if key != "" {
		if b.claimedUsage[key] {
			return
		}
		merged, ok := b.mergedUsage[key]
		if !ok {
			return
		}
		u = merged
	}
	msg := ParsedMessage{
		Role:       RoleAssistant,
		Timestamp:  it.timestamp,
		Model:      codebuddyCBCModel(pd),
		SourceUUID: key,
	}
	u.apply(&msg)
	if row, ok := codebuddyUsageOnlyMessage(msg); ok {
		if key != "" {
			b.claimedUsage[key] = true
		}
		b.built.messages = append(b.built.messages, row)
	}
}

func mergeCodeBuddyCBCUsage(prev, next codebuddyCBCUsage) codebuddyCBCUsage {
	merged := prev
	merged.model = firstNonEmptyJSONLString(prev.model, next.model)
	if next.hasInput {
		if !merged.hasInput || next.prompt > merged.prompt {
			merged.prompt = next.prompt
		}
		merged.hasInput = true
	}
	if next.hasOutput {
		if !merged.hasOutput || next.output > merged.output {
			merged.output = next.output
		}
		merged.hasOutput = true
	}
	if next.hasRead {
		if !merged.hasRead || next.cacheRead > merged.cacheRead {
			merged.cacheRead = next.cacheRead
		}
		merged.hasRead = true
	}
	if next.hasWrite {
		if !merged.hasWrite || next.cacheWrite > merged.cacheWrite {
			merged.cacheWrite = next.cacheWrite
		}
		merged.hasWrite = true
	}
	if next.hasReason {
		if !merged.hasReason || next.reasoning > merged.reasoning {
			merged.reasoning = next.reasoning
		}
		merged.hasReason = true
	}
	if next.hasContext {
		if !merged.hasContext || next.context > merged.context {
			merged.context = next.context
		}
		merged.hasContext = true
	}
	merged.input = max(merged.prompt-merged.cacheRead-merged.cacheWrite, 0)
	return merged
}

func (b *codebuddyCBCBuilder) flush() {
	if b.current == nil {
		return
	}
	msg := *b.current
	b.current = nil
	b.currentUsage = codebuddyCBCUsage{}
	b.hasCurrentUsage = false
	b.currentUsageKey = ""
	thinking := strings.TrimSpace(strings.Join(b.thoughts, "\n\n"))
	dialogue := strings.TrimSpace(strings.Join(b.texts, "\n\n"))
	b.texts, b.thoughts = nil, nil

	var parts []string
	if thinking != "" {
		parts = append(parts, "[Thinking]\n"+thinking+"\n[/Thinking]")
		msg.ThinkingText = thinking
		msg.HasThinking = true
	}
	if dialogue != "" {
		parts = append(parts, dialogue)
	}
	for _, call := range msg.ToolCalls {
		parts = append(parts, call.Rendering)
	}
	msg.Content = strings.Join(parts, "\n\n")
	msg.DialogueText = new(dialogue)
	msg.ContentLength = len(msg.Content)
	if msg.Content == "" {
		row, ok := codebuddyUsageOnlyMessage(msg)
		if !ok {
			return
		}
		msg = row
	}
	if msg.StopReason == "" && len(msg.ToolCalls) == 0 && dialogue != "" {
		msg.StopReason = "end_turn"
	}
	b.built.messages = append(b.built.messages, msg)
}

func codebuddyUsageOnlyMessage(msg ParsedMessage) (ParsedMessage, bool) {
	if row, ok := usageOnlyMessage(msg); ok {
		return row, true
	}
	if len(msg.TokenUsage) == 0 {
		return ParsedMessage{}, false
	}
	raw := gjson.ParseBytes(msg.TokenUsage)
	if raw.Get("cache_read_input_tokens").Int() <= 0 &&
		raw.Get("cache_creation_input_tokens").Int() <= 0 {
		return ParsedMessage{}, false
	}
	msg.Role = RoleAssistant
	msg.IsSystem = true
	msg.Content = ""
	msg.DialogueText = nil
	msg.ContentLength = 0
	msg.ThinkingText = ""
	msg.HasThinking = false
	msg.HasToolUse = false
	msg.ToolCalls = nil
	msg.ToolResults = nil
	return msg, true
}

func (b *codebuddyCBCBuilder) addUser(it codebuddyCBCItem) {
	user := classifyCodeBuddyCBCUser(it)
	assignment := b.hasTask && it.index == b.taskAssignment
	if assignment {
		user.subtype = ""
	}
	prompt := user.prompt
	if len(user.imageLabels) > 0 {
		var imgParts []string
		for _, label := range user.imageLabels {
			if label != "" {
				imgParts = append(imgParts, "[Image: "+label+"]")
			} else {
				imgParts = append(imgParts, "[Image]")
			}
		}
		prompt = strings.TrimSpace(prompt + "\n\n" + strings.Join(imgParts, "\n"))
	}
	if user.system != "" && user.subtype == "" {
		b.appendSystem(it, user.system, "system", "system_reminder")
	}
	if prompt == "" {
		return
	}
	if user.subtype != "" || codebuddyInternalUser(it) {
		subtype := firstNonEmptyJSONLString(user.subtype, "system_reminder")
		msg := ParsedMessage{
			Role: RoleUser, Content: prompt, Timestamp: it.timestamp,
			IsSystem: true, ContentLength: len(prompt),
			SourceType: "system", SourceSubtype: subtype,
			SourceUUID: it.id, SourceParentUUID: it.parentID,
		}
		if subtype == "compact_boundary" {
			msg.Role = RoleAssistant
			msg.IsCompactBoundary = true
		}
		b.built.messages = append(b.built.messages, msg)
		return
	}
	if b.built.firstMessage == "" {
		first := user.prompt
		if assignment {
			first = codebuddyTeammateText(first)
		}
		if first == "" {
			first = "[Image]"
		}
		b.built.firstMessage = truncate(strings.ReplaceAll(first, "\n", " "), 300)
	}
	b.built.userCount++
	b.built.messages = append(b.built.messages, ParsedMessage{
		Role: RoleUser, Content: prompt, DialogueText: new(prompt),
		Timestamp: it.timestamp, ContentLength: len(prompt),
		SourceType: "user", SourceUUID: it.id, SourceParentUUID: it.parentID,
	})
}

func (b *codebuddyCBCBuilder) appendSystem(it codebuddyCBCItem, text, sourceType, subtype string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	uuid := it.id
	if uuid != "" && subtype == "system_reminder" {
		uuid += ":context"
	}
	b.built.messages = append(b.built.messages, ParsedMessage{
		Role: RoleUser, Content: text, Timestamp: it.timestamp,
		IsSystem: true, ContentLength: len(text),
		SourceType: sourceType, SourceSubtype: subtype,
		SourceUUID: uuid, SourceParentUUID: it.parentID,
	})
}

// --- Content & usage helpers ---

type codebuddyCBCUserText struct {
	prompt      string
	system      string
	subtype     string
	imageLabels []string
}

func classifyCodeBuddyCBCUser(it codebuddyCBCItem) codebuddyCBCUserText {
	pd := it.providerData()
	var out codebuddyCBCUserText
	var promptParts, systemParts []string
	addText := func(text string, replacement gjson.Result) {
		if replacement.Type == gjson.String &&
			strings.TrimSpace(replacement.Str) != "" &&
			strings.Contains(text, "<command-") {
			promptParts = append(promptParts, strings.TrimSpace(replacement.Str))
			return
		}
		prompt, system := splitCodeBuddyCBCUserText(text)
		if prompt != "" {
			promptParts = append(promptParts, prompt)
		}
		if system != "" {
			systemParts = append(systemParts, system)
		}
	}
	content := it.raw.Get("content")
	if content.Type == gjson.String {
		addText(content.Str, gjson.Result{})
	}
	content.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "input_text", "text":
			addText(block.Get("text").Str, block.Get("providerData.content"))
		case "image_blob_ref":
			out.imageLabels = append(out.imageLabels, block.Get("original_filename").Str)
		case "input_image", "image":
			out.imageLabels = append(out.imageLabels, "")
		}
		return true
	})
	out.prompt = strings.TrimSpace(strings.Join(promptParts, "\n"))
	out.system = strings.TrimSpace(strings.Join(systemParts, "\n\n"))
	switch {
	case pd.Get("teammateMessage").Exists() || strings.HasPrefix(out.prompt, "<teammate-message"):
		out.subtype = "peer_message"
	case pd.Get("backgroundTaskNotification").Bool() || strings.HasPrefix(out.prompt, "<task-notification>"):
		out.subtype = "task_notification"
	case pd.Get("isCompacted").Bool() || pd.Get("isSummary").Bool() || codebuddyCompactSummaryRe.MatchString(out.prompt):
		out.subtype = "compact_boundary"
	case pd.Get("turnAborted").Bool():
		out.subtype = "interrupted"
	case strings.HasPrefix(out.prompt, "<local-command-caveat>"),
		strings.Contains(out.system, `data-role="command-caveat"`) && out.prompt == "":
		out.subtype = "resume"
	case codebuddyLocalCommandRe.MatchString(out.prompt):
		out.subtype = "local_command_output"
	}
	return out
}

func codebuddyInternalUser(it codebuddyCBCItem) bool {
	pd := it.providerData()
	return pd.Get("skipRun").Bool() || pd.Get("isCompactInternal").Bool() ||
		pd.Get("agent").Str == "compact" || pd.Get("isMeta").Bool()
}

func codebuddyTeamTaskAssignment(items []codebuddyCBCItem) (int, bool) {
	for _, it := range items {
		if it.itemType != "message" || it.role != "user" || codebuddyInternalUser(it) {
			continue
		}
		user := classifyCodeBuddyCBCUser(it)
		if user.prompt == "" && len(user.imageLabels) == 0 {
			continue
		}
		if user.subtype == "peer_message" && strings.HasPrefix(user.prompt, "<teammate-message") {
			return it.index, true
		}
		return 0, false
	}
	return 0, false
}

func codebuddyTeammateText(prompt string) string {
	if body := strings.TrimSpace(codebuddyTeammateTagRe.ReplaceAllString(prompt, "")); body != "" {
		return body
	}
	if m := codebuddyTeammateSummary.FindStringSubmatch(prompt); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func splitCodeBuddyCBCUserText(text string) (prompt, system string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", ""
	}
	if codebuddyContextRefRe.MatchString(trimmed) {
		return "", trimmed
	}
	var injected []string
	stripped := codebuddySystemReminderRe.ReplaceAllStringFunc(trimmed, func(block string) string {
		injected = append(injected, block)
		return ""
	})
	if open := strings.Index(stripped, "<system-reminder"); open >= 0 {
		injected = append(injected, stripped[open:])
		stripped = stripped[:open]
	}
	if end := strings.Index(stripped, "</system-reminder>"); end >= 0 {
		injected = append(injected, stripped[:end+len("</system-reminder>")])
		stripped = stripped[end+len("</system-reminder>"):]
	}
	stripped = codebuddyStripImagePaths(stripped)
	if strings.HasPrefix(strings.TrimSpace(stripped), "<user_query>") {
		if m := codebuddyUserQueryRegex.FindStringSubmatch(stripped); m != nil {
			stripped = strings.TrimSpace(m[1])
		}
	}
	if cmd, ok := extractCommandText(stripped); ok {
		stripped = cmd
	} else if m := codebuddyBashInputRe.FindStringSubmatch(stripped); m != nil {
		stripped = "! " + strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(stripped), strings.TrimSpace(strings.Join(injected, "\n"))
}

func codebuddyCBCText(content gjson.Result) string {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.Str)
	}
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "output_text", "input_text", "text", "refusal":
			if text := block.Get("text").Str; strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return true
	})
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func codebuddyCBCReasoning(it codebuddyCBCItem) string {
	var parts []string
	for _, field := range []string{"rawContent", "content", "summary"} {
		it.raw.Get(field).ForEach(func(_, block gjson.Result) bool {
			if text := strings.TrimSpace(block.Get("text").Str); text != "" {
				parts = append(parts, text)
			}
			return true
		})
		if len(parts) > 0 {
			break
		}
	}
	if len(parts) == 0 {
		if text := strings.TrimSpace(it.providerData().Get("reasoning").Str); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func codebuddyCBCToolOutput(it codebuddyCBCItem) string {
	output := it.raw.Get("output")
	switch {
	case output.Type == gjson.String:
		return output.Str
	case output.IsObject():
		if text := output.Get("text"); text.Type == gjson.String {
			return text.Str
		}
		return output.Raw
	case output.IsArray():
		var parts []string
		output.ForEach(func(_, block gjson.Result) bool {
			if text := block.Get("text").Str; text != "" {
				parts = append(parts, text)
			}
			return true
		})
		return strings.Join(parts, "\n")
	}
	if content := it.providerData().Get("toolResult.content"); content.Type == gjson.String {
		return content.Str
	}
	return ""
}

func codebuddyPersistedPath(output string, pd gjson.Result) string {
	if !strings.HasPrefix(strings.TrimSpace(output), "<persisted-output>") {
		return ""
	}
	if path := persistedOutputPathFromContent(output); path != "" {
		return path
	}
	envelope := pd.Get("toolResult.content").Str
	if !strings.HasPrefix(strings.TrimSpace(envelope), "<persisted-output>") {
		return ""
	}
	return persistedOutputPathFromContent(envelope)
}

func codebuddyAskUserAnswers(output string) []string {
	var answers []string
	for line := range strings.SplitSeq(output, "\n") {
		m := codebuddyAskAnswerLineRe.FindStringSubmatch(line)
		if m == nil || strings.TrimSpace(m[2]) == "" {
			continue
		}
		answer := strings.TrimSpace(m[2])
		label := stringutil.SafeTruncate(strings.TrimSpace(m[1]), 120)
		if label == "" {
			answers = append(answers, "[Answer] "+answer)
		} else {
			answers = append(answers, "[Answer: "+label+"] "+answer)
		}
	}
	return answers
}

type codebuddyCBCUsage struct {
	model      string
	prompt     int
	input      int
	output     int
	cacheRead  int
	cacheWrite int
	reasoning  int
	hasInput   bool
	hasOutput  bool
	hasRead    bool
	hasWrite   bool
	hasReason  bool
	context    int
	hasContext bool
}

func codebuddyCBCUsageFrom(pd gjson.Result) (codebuddyCBCUsage, bool) {
	raw := pd.Get("rawUsage")
	norm := pd.Get("usage")
	if !raw.IsObject() && !norm.IsObject() {
		return codebuddyCBCUsage{}, false
	}
	u := codebuddyCBCUsage{model: codebuddyCBCModel(pd)}
	inputField := codebuddyFirstNumber(raw, "prompt_tokens", "input_tokens", "inputTokens")
	if !inputField.Exists() {
		inputField = codebuddyFirstNumber(norm, "inputTokens", "input_tokens", "prompt_tokens")
	}
	outputField := codebuddyFirstNumber(raw, "completion_tokens", "output_tokens", "outputTokens")
	if !outputField.Exists() {
		outputField = codebuddyFirstNumber(norm, "outputTokens", "output_tokens", "completion_tokens")
	}
	read, hasRead := codebuddyCounter([]gjson.Result{
		raw.Get("cache_read_input_tokens"), raw.Get("cacheReadInputTokens"),
		codebuddyDetailSum(raw.Get("inputTokensDetails"), "cached_tokens"),
		raw.Get("prompt_tokens_details.cached_tokens"),
		raw.Get("prompt_cache_hit_tokens"),
	}, []gjson.Result{
		norm.Get("cache_read_input_tokens"), norm.Get("cacheReadInputTokens"),
		codebuddyDetailSum(norm.Get("inputTokensDetails"), "cached_tokens"),
	})
	write, hasWrite := codebuddyCounter([]gjson.Result{
		raw.Get("cache_creation_input_tokens"), raw.Get("cacheCreationInputTokens"),
		raw.Get("prompt_cache_write_tokens"),
	}, []gjson.Result{
		norm.Get("cache_creation_input_tokens"), norm.Get("cacheCreationInputTokens"),
	})
	reason, hasReason := codebuddyCounter([]gjson.Result{
		raw.Get("completion_thinking_tokens"),
		raw.Get("completion_tokens_details.reasoning_tokens"),
	}, []gjson.Result{
		codebuddyDetailSum(norm.Get("outputTokensDetails"), "reasoning_tokens"),
	})
	u.hasInput = inputField.Exists()
	u.hasOutput = outputField.Exists()
	u.hasRead, u.hasWrite, u.hasReason = hasRead, hasWrite, hasReason
	u.prompt = max(int(inputField.Int()), 0)
	u.cacheRead = read
	u.cacheWrite = write
	u.input = max(u.prompt-read-write, 0)
	u.output = max(int(outputField.Int()), 0)
	u.reasoning = reason
	if last := pd.Get("lastStepInputTokens"); last.Type == gjson.Number && last.Int() >= 0 {
		u.context, u.hasContext = int(last.Int()), true
	}
	return u, u.hasInput || u.hasOutput || u.hasRead || u.hasWrite || u.hasReason
}

func codebuddyFirstNumber(obj gjson.Result, keys ...string) gjson.Result {
	for _, key := range keys {
		if v := obj.Get(key); v.Type == gjson.Number && v.Int() >= 0 {
			return v
		}
	}
	return gjson.Result{}
}

func codebuddyCounter(raw, norm []gjson.Result) (int, bool) {
	if v, ok := codebuddyFirstValid(raw); ok {
		return v, true
	}
	return codebuddyFirstValid(norm)
}

func codebuddyFirstValid(values []gjson.Result) (int, bool) {
	found := false
	for _, v := range values {
		if v.Type != gjson.Number || v.Int() < 0 {
			continue
		}
		if v.Int() > 0 {
			return int(v.Int()), true
		}
		found = true
	}
	return 0, found
}

func codebuddyDetailSum(details gjson.Result, key string) gjson.Result {
	if details.IsObject() {
		return details.Get(key)
	}
	if !details.IsArray() {
		return gjson.Result{}
	}
	var total int64
	seen := false
	details.ForEach(func(_, d gjson.Result) bool {
		if v := d.Get(key); v.Type == gjson.Number {
			total += v.Int()
			seen = true
		}
		return true
	})
	if !seen {
		return gjson.Result{}
	}
	return gjson.Parse(strconv.FormatInt(total, 10))
}

func (u codebuddyCBCUsage) apply(msg *ParsedMessage) {
	normalized := map[string]int{}
	if u.hasInput {
		normalized["input_tokens"] = u.input
	}
	if u.hasOutput {
		normalized["output_tokens"] = u.output
	}
	if u.hasRead {
		normalized["cache_read_input_tokens"] = u.cacheRead
	}
	if u.hasWrite {
		normalized["cache_creation_input_tokens"] = u.cacheWrite
	}
	if u.hasReason {
		normalized["reasoning_tokens"] = min(u.reasoning, u.output)
	}
	data, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	msg.TokenUsage = data
	if u.model != "" {
		msg.Model = u.model
	}
	msg.OutputTokens = u.output
	msg.HasOutputTokens = u.hasOutput
	msg.ContextTokens = u.prompt
	msg.HasContextTokens = u.hasInput
	if u.hasContext {
		msg.ContextTokens = u.context
		msg.HasContextTokens = true
	}
	msg.tokenPresenceKnown = true
}

func codebuddyUsageIdentity(pd gjson.Result) string {
	request := firstNonEmptyJSONLString(pd.Get("conversationRequestId").Str, pd.Get("rootRequestId").Str)
	message := pd.Get("messageId").Str
	if request == "" || message == "" {
		return ""
	}
	if pd.Get("agent").Str == "codebuddy-ide-4.x" {
		return "cb4:" + request + ":" + message
	}
	key := "cb:" + request + ":" + message
	if step := pd.Get("stepSeq"); step.Type == gjson.Number {
		key += ":" + strconv.FormatInt(step.Int(), 10)
	}
	return key
}

func codebuddyCBCModel(pd gjson.Result) string {
	return firstNonEmptyJSONLString(
		pd.Get("model").Str, pd.Get("requestModelName").Str, pd.Get("requestModelId").Str,
	)
}

func codebuddyStopReason(recorded string, msgs []ParsedMessage) string {
	if recorded != "" {
		return recorded
	}
	for _, msg := range slices.Backward(msgs) {
		if msg.Role == RoleAssistant && !msg.IsSystem {
			return msg.StopReason
		}
	}
	return ""
}

// --- Optional read-only IDE catalog lookup (codebuddy.db) ---

type codebuddyCatalogMeta struct {
	title        string
	customTitle  string
	forkParentID string
}

// readCodeBuddyCatalogMeta looks up one local conversation's title and fork
// parent from <home>/codebuddy.db beside a projects root. Missing catalogs,
// remote-server catalogs without a conversations table, or read errors return
// nil so transcript parsing still succeeds without the IDE catalog.
func readCodeBuddyCatalogMeta(ctx context.Context, projectsRoot, runtimeID string) *codebuddyCatalogMeta {
	if projectsRoot == "" || runtimeID == "" || filepath.Base(filepath.Clean(projectsRoot)) != "projects" {
		return nil
	}
	catalogPath := filepath.Join(filepath.Dir(filepath.Clean(projectsRoot)), codebuddyCatalogDBName)
	info, err := os.Lstat(catalogPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	db, err := openSQLiteReadOnly(catalogPath, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return nil
	}
	defer db.Close()

	cols := codebuddyTableColumns(ctx, db, "conversations")
	if !cols["id"] {
		return nil
	}
	optional := func(name string) string {
		if cols[name] {
			return "COALESCE(" + name + ", '')"
		}
		return "''"
	}
	where := "1"
	if cols["workspace_authority"] {
		where += " AND COALESCE(workspace_authority, '') = ''"
	}
	if cols["deleted_at"] {
		where += " AND deleted_at IS NULL"
	}
	match := "id = ?"
	args := []any{runtimeID}
	if cols["runtime_session_id"] {
		match = "(runtime_session_id = ? OR (COALESCE(runtime_session_id, '') = '' AND id = ?))"
		args = []any{runtimeID, runtimeID}
	}
	query := `SELECT ` + optional("title") + `, ` + optional("custom_title") + `, ` +
		optional("fork_source_id") + ` FROM conversations WHERE ` + where + ` AND ` + match + ` LIMIT 1`
	var title, customTitle, forkSource string
	if err := db.QueryRowContext(ctx, query, args...).Scan(&title, &customTitle, &forkSource); err != nil {
		return nil
	}
	meta := &codebuddyCatalogMeta{
		title:       strings.TrimSpace(title),
		customTitle: strings.TrimSpace(customTitle),
	}
	if forkSource = strings.TrimSpace(forkSource); forkSource != "" {
		meta.forkParentID = forkSource
		if cols["runtime_session_id"] {
			var parentRuntime string
			parentQuery := `SELECT COALESCE(runtime_session_id, '') FROM conversations WHERE ` + where + ` AND id = ? LIMIT 1`
			if err := db.QueryRowContext(ctx, parentQuery, forkSource).Scan(&parentRuntime); err == nil && parentRuntime != "" {
				meta.forkParentID = parentRuntime
			}
		}
	}
	return meta
}

func codebuddyTableColumns(ctx context.Context, db *sql.DB, table string) map[string]bool {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			cols[name] = true
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return cols
}

// codebuddyReferencedSidecarExcluded checks paths used by CBC tool results.
func codebuddyReferencedSidecarExcluded(ctx context.Context, path string, matches func(string) bool) (bool, error) {
	possible, err := claudeSidecarMayMatch(ctx, path, matches)
	if err != nil || !possible {
		return false, err
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	reader := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(reader)
	for {
		line, ok := reader.next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}
		raw := gjson.Parse(line)
		if raw.Get("type").Str != "function_call_result" || raw.Get("callId").Str == "" {
			continue
		}
		item := codebuddyCBCItem{raw: raw}
		resultPath := codebuddyPersistedPath(codebuddyCBCToolOutput(item), item.providerData())
		if resolve := excludedContentPathResolver(ctx); resolve != nil && resultPath != "" {
			if local, ok := resolve(resultPath); ok {
				resultPath = local
			}
		}
		if claudeSidecarPathMatches(path, resultPath, matches) {
			return true, nil
		}
	}
	return false, reader.Err()
}
