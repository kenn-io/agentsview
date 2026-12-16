package parser

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/agentsview/internal/usagefacts"
)

type fxMetadata struct {
	Version int    `json:"schema_version"`
	Title   string `json:"title"`
	Cwd     string `json:"workspace_root"`
	Created int64  `json:"created_at_ms"`
	Updated int64  `json:"updated_at_ms"`
}
type fxOwner struct {
	Version int    `json:"schema_version"`
	Parent  string `json:"parent_id"`
}
type fxProvider string

func (p *fxProvider) UnmarshalJSON(data []byte) error {
	var name string
	if len(data) > 0 && data[0] == '"' {
		if err := json.Unmarshal(data, &name); err != nil {
			return err
		}
	} else {
		var provider *struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(data, &provider); err != nil {
			return err
		}
		if provider == nil || provider.Name == "" {
			return errors.New("invalid fx provider")
		}
		name = provider.Name
	}
	*p = fxProvider(name)
	return nil
}

type fxFrame struct {
	Version   int      `json:"schema_version"`
	Timestamp int64    `json:"timestamp_ms"`
	Event     *fxEvent `json:"event"`
}
type fxText struct {
	Text string `json:"text"`
}

// FXCompleteFileResultSourcePrefix, followed by the tool name, identifies a
// local file result with an explicit outcome and complete provider payload.
const FXCompleteFileResultSourcePrefix = "fx_complete_file_result:"

type fxToolResult struct {
	ID             string         `json:"call_id"`
	Name           string         `json:"tool_name"`
	Status         string         `json:"status"`
	Preview        jsontext.Value `json:"preview"`
	ArtifactRef    string         `json:"artifact_ref"`
	StoredBytes    int64          `json:"stored_bytes"`
	OutputBytes    int64          `json:"output_bytes"`
	Completeness   string         `json:"completeness"`
	ProviderNative *bool          `json:"provider_native"`
}

func (r fxToolResult) completeFileResult(text string) bool {
	// Shell operations can succeed while a process is still running, and
	// their output may be clipped within the result envelope.
	return (r.Name == "read_file" || r.Name == "edit_file") &&
		r.ProviderNative != nil && !*r.ProviderNative && r.Completeness == "complete" &&
		r.StoredBytes == r.OutputBytes && r.OutputBytes == int64(len(text)) &&
		strings.TrimSpace(text) != "" && stringutil.SanitizeUTF8(text) == text
}

type fxEvent struct {
	User      *fxText `json:"user"`
	Steering  *fxText `json:"steering"`
	Assistant *struct {
		Text   string `json:"text"`
		Replay *struct {
			Source *struct {
				Model    string     `json:"model"`
				Provider fxProvider `json:"provider"`
			} `json:"source"`
		} `json:"provider_replay"`
	} `json:"assistant"`
	ToolCall *struct {
		ID                string `json:"call_id"`
		Name              string `json:"tool_name"`
		Arguments         string `json:"arguments_json"`
		ArgumentIntegrity string `json:"argument_integrity"`
		FinalIdentity     string `json:"final_identity"`
	} `json:"tool_call"`
	ToolResult *fxToolResult `json:"tool_result"`
	Checkpoint *struct {
		Summary string `json:"summary"`
	} `json:"context_checkpoint"`
	Interrupted *struct {
		Text string `json:"partial_text"`
	} `json:"interrupted"`
	TurnCompleted *struct{} `json:"turn_completed"`
}

func (e *fxEvent) UnmarshalJSON(data []byte) error {
	var keys map[string]jsontext.Value
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	if len(keys) == 0 {
		return errors.New("fx event must contain one event type")
	}
	var fields fxEvent
	known := false
	for key, value := range keys {
		var target any
		switch key {
		case "user":
			target = &fields.User
		case "steering":
			target = &fields.Steering
		case "assistant":
			target = &fields.Assistant
		case "tool_call":
			target = &fields.ToolCall
		case "tool_result":
			target = &fields.ToolResult
		case "context_checkpoint":
			target = &fields.Checkpoint
		case "interrupted":
			target = &fields.Interrupted
		case "turn_completed":
			target = &fields.TurnCompleted
		}
		if target != nil {
			if known {
				return errors.New("fx event must contain one event type")
			}
			known = true
			if string(value) == "null" {
				return fmt.Errorf("fx %s event must be an object", key)
			}
			if err := json.Unmarshal(value, target); err != nil {
				return err
			}
		}
	}
	*e = fields
	return nil
}

type fxCount int

func (c *fxCount) UnmarshalJSON(data []byte) error {
	var count int
	if err := json.Unmarshal(data, &count); err != nil {
		return err
	}
	if count < 0 {
		return errors.New("negative fx token count")
	}
	*c = fxCount(count)
	return nil
}

type fxUsageModel struct {
	Model      string  `json:"model"`
	Input      fxCount `json:"input_tokens"`
	Output     fxCount `json:"output_tokens"`
	CacheRead  fxCount `json:"cache_read_tokens"`
	CacheWrite fxCount `json:"cache_write_tokens"`
	Reasoning  fxCount `json:"reasoning_tokens"`
	// TotalCost is the Vercel AI Gateway charge for the model's requests,
	// summed by fx; 0 for Codex and Grok subscription runs.
	TotalCost *float64 `json:"total_cost"`
}
type fxUsage struct {
	Version   int     `json:"schema_version"`
	SessionID *string `json:"session_id"`
	Snapshot  *struct {
		Version int             `json:"schema_version"`
		Billing string          `json:"billing"`
		Models  []*fxUsageModel `json:"models"`
	} `json:"snapshot"`
}

func readFxMetadata[T any](path string) (*T, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read fx metadata: %w", err)
	}
	var value *T
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, fmt.Errorf("invalid fx metadata in %s: %w", path, err)
	}
	if value == nil {
		return nil, fmt.Errorf("invalid fx metadata in %s: null object", path)
	}
	return value, nil
}

func fxSchemaOK(version, minimum, maximum int, session, file string) bool {
	if version >= minimum && version <= maximum {
		return true
	}
	direction, supported := "newer", maximum
	if version < minimum {
		direction, supported = "older", minimum
	}
	log.Printf("skipping fx session %s: unsupported %s schema_version %d is %s than supported %d", session, file, version, direction, supported)
	return false
}

func parseFxSession(ctx context.Context, filePath, machine string) (*ParsedSession, []ParsedMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	dir := filepath.Dir(filePath)
	rawID := filepath.Base(dir)
	metadata, err := readFxMetadata[fxMetadata](filepath.Join(dir, "session.json"))
	if err != nil {
		return nil, nil, err
	}
	if metadata == nil {
		log.Printf("skipping fx session %s: missing session.json", rawID)
		return nil, nil, nil
	}
	if !fxSchemaOK(metadata.Version, 4, 4, rawID, "session.json") {
		return nil, nil, nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	session := &ParsedSession{
		ID: "fx:" + rawID, Agent: AgentFx, Machine: machine, Cwd: metadata.Cwd,
		Project: ExtractProjectFromCwdWithBranchContext(ctx, metadata.Cwd, ""), SessionName: metadata.Title,
		File: FileInfo{Path: filePath, Size: info.Size(), Mtime: info.ModTime().UnixNano()},
	}
	if metadata.Created != 0 {
		session.StartedAt = time.UnixMilli(metadata.Created).UTC()
	}
	if metadata.Updated != 0 {
		session.EndedAt = time.UnixMilli(metadata.Updated).UTC()
	}
	owner, err := readFxMetadata[fxOwner](filepath.Join(dir, "subagent", "owner.json"))
	if err != nil {
		return nil, nil, err
	}
	if owner != nil {
		if !fxSchemaOK(owner.Version, 0, 1, rawID, "owner.json") {
			return nil, nil, nil
		}
		if fxSessionIDValid(owner.Parent) {
			session.ParentSessionID, session.RelationshipType = "fx:"+owner.Parent, RelSubagent
		} else {
			log.Printf("fx session %s: ignoring invalid owner.json parent_id %q", rawID, owner.Parent)
		}
	}
	var messages []ParsedMessage
	var latestEventTime time.Time
	cert := newFxCertifier()
	fullOutput := func(result *fxToolResult, previewLen int) (string, bool) {
		if !fxArtifactRefValid(result.ArtifactRef) {
			return "", false
		}
		return fxFullToolOutput(filepath.Join(dir, "tool-results"), result.ArtifactRef, result.StoredBytes, previewLen)
	}
	reader := newLineReaderContext(ctx, f, maxLineSize)
	defer releaseLineReader(reader)
	for {
		line, ok := reader.next()
		if !ok {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		var frame *fxFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			// Complete frames with duplicate names or invalid UTF-8 must fail rather than look torn.
			if !jsontext.Value(line).IsValid(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) {
				var tail [1]byte
				if _, err := f.ReadAt(tail[:], reader.bytesRead-1); err != nil {
					return nil, nil, err
				}
				if tail[0] != '\n' {
					break
				}
			}
			return nil, nil, fmt.Errorf("invalid fx events.jsonl frame: %w", err)
		}
		if frame == nil || frame.Event == nil {
			return nil, nil, errors.New("invalid fx events.jsonl frame: event must be an object")
		}
		if !fxSchemaOK(frame.Version, 1, 3, rawID, "events.jsonl frame") {
			return nil, nil, nil
		}
		timestamp := time.UnixMilli(frame.Timestamp).UTC()
		if session.StartedAt.IsZero() {
			session.StartedAt = timestamp
		}
		if timestamp.After(latestEventTime) {
			latestEventTime = timestamp
		}
		if timestamp.After(session.EndedAt) {
			session.EndedAt = timestamp
		}
		event := frame.Event
		fxAppendEvent(&messages, event, timestamp, fullOutput)
		cert.observe(event)
	}
	if err := reader.Err(); err != nil {
		return nil, nil, fmt.Errorf("read fx events: %w", err)
	}
	if reader.SkippedLines() > 0 {
		return nil, nil, errors.New("fx event exceeds maximum line size")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := fxFinishSession(ctx, session, messages, cert); err != nil {
		return nil, nil, err
	}
	session.UsageEvents = fxUsageEvents(dir, rawID, session.ID, latestEventTime, session.StartedAt)
	// Cumulative session usage cannot establish a per-request context peak.
	session.TotalOutputTokens, session.HasTotalOutputTokens, _, _ = UsageEventTokenAggregate(session.UsageEvents)
	return session, messages, nil
}

// fxUsageEvents reads the legacy usage-v2.json. Bad content drops all usage and keeps the transcript.
func fxUsageEvents(dir, rawID, sessionID string, latest, started time.Time) []ParsedUsageEvent {
	usagePath := filepath.Join(dir, "usage-v2.json")
	usage, err := readFxMetadata[fxUsage](usagePath)
	if err != nil {
		// Unreadable or malformed usage must not block the transcript.
		log.Printf("skipping fx usage for session %s: %v", rawID, err)
		return nil
	}
	if usage == nil {
		return nil
	}
	// Resuming an old session adds events without touching usage-v2.json, so cap the date at its mtime.
	occurredAt := timeString(latest, started)
	if info, err := os.Stat(usagePath); err == nil && !latest.IsZero() && info.ModTime().Before(latest) {
		occurredAt = timeString(info.ModTime().UTC(), started)
	}
	skip := func(reason string) []ParsedUsageEvent {
		log.Printf("skipping fx usage for session %s: %s", rawID, reason)
		return nil
	}
	if usage.Snapshot == nil || usage.Snapshot.Models == nil {
		return skip("expected snapshot object and models array")
	}
	if usage.SessionID != nil && *usage.SessionID != rawID {
		return skip("session_id does not match session folder")
	}
	if usage.Version < 0 || usage.Version > 1 || usage.Snapshot.Version < 0 || usage.Snapshot.Version > 3 {
		return skip(fmt.Sprintf("unsupported schema_version %d (snapshot %d)", usage.Version, usage.Snapshot.Version))
	}
	var events []ParsedUsageEvent
	seen := make(map[string]bool)
	for _, model := range usage.Snapshot.Models {
		if model == nil || model.Model == "" {
			return skip("invalid model entry")
		}
		if seen[model.Model] {
			return skip("duplicate model entry")
		}
		seen[model.Model] = true
		event := fxUsageEvent(model, sessionID, occurredAt)
		// fx reports a cost only once every billable request has its gateway
		// record ("complete"); earlier totals can be missing charges.
		if usage.Snapshot.Billing == "complete" && model.TotalCost != nil && *model.TotalCost >= 0 {
			if cost, err := money.FromFloatDollars(*model.TotalCost); err == nil {
				event.Cost = &cost
				event.CostStatus = usagefacts.CostStatusRecorded
				event.CostSource = "fx-gateway"
			}
		}
		events = append(events, event)
	}
	return events
}

// fxUsageEvent maps fx cumulative totals to the shared usage fields.
func fxUsageEvent(model *fxUsageModel, sessionID, occurredAt string) ParsedUsageEvent {
	return ParsedUsageEvent{
		SessionID: sessionID, Source: "session", Model: model.Model,
		DedupKey: "session:" + sessionID + "|" + model.Model, OccurredAt: occurredAt,
		InputTokens: max(0, int(model.Input)-int(model.CacheRead)-int(model.CacheWrite)), OutputTokens: int(model.Output),
		CacheReadInputTokens: int(model.CacheRead), CacheCreationInputTokens: int(model.CacheWrite), ReasoningTokens: int(model.Reasoning),
	}
}

// fxReadRegularFile reads the regular file name inside the real directory dir
// without following links, up to one byte past the persisted-result cap.
func fxReadRegularFile(dir, name string) ([]byte, bool) {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode().Type() != os.ModeDir {
		return nil, false
	}
	path := filepath.Join(dir, name)
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	f, err := openNoFollow(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, false
	}
	b, err := readPersistedToolResultBytes(f)
	return b, err == nil
}

// fxFullToolOutput reads a result file larger than the preview from dir;
// the caller validates name. Any failure keeps the preview.
func fxFullToolOutput(dir, name string, storedBytes int64, previewLen int) (string, bool) {
	if storedBytes <= int64(previewLen) {
		return "", false
	}
	b, ok := fxReadRegularFile(dir, name)
	if !ok || !utf8.Valid(stringutil.SafeTruncate(b, maxPersistedToolResultSize)) || len(b) <= previewLen || (int64(len(b)) != storedBytes && len(b) < maxPersistedToolResultSize) {
		return "", false
	}
	return markTruncatedPersistedToolResult(string(b)), true
}

// fxCertChange is one id's certification state before an event changed it.
type fxCertChange struct {
	id      string
	call    string
	hadCall bool
	results int
}

// fxCertifier decides which file-tool results are the only answer to a call
// fx made locally, so only those keep their certified source. It logs each
// change so a stale turn's can be undone.
type fxCertifier struct {
	fileCalls      map[string]string
	resultsPerCall map[string]int
	log            []fxCertChange
	track          bool
}

func newFxCertifier() *fxCertifier {
	return &fxCertifier{fileCalls: make(map[string]string), resultsPerCall: make(map[string]int)}
}

// newFxRollbackCertifier returns a certifier that logs changes for rollback.
func newFxRollbackCertifier() *fxCertifier {
	c := newFxCertifier()
	c.track = true
	return c
}

func (c *fxCertifier) record(id string) {
	c.log = c.logged(id)
}

// logged returns the log with id's current state added, when rollback is on.
func (c *fxCertifier) logged(id string) []fxCertChange {
	call, had := c.fileCalls[id]
	if !c.track {
		return c.log
	}
	return append(c.log, fxCertChange{id: id, call: call, hadCall: had, results: c.resultsPerCall[id]})
}

func (c *fxCertifier) observe(event *fxEvent) {
	if call := event.ToolCall; call != nil {
		c.record(call.ID)
		name := ""
		if _, seen := c.fileCalls[call.ID]; !seen && c.resultsPerCall[call.ID] == 0 &&
			call.ID != "" && stringutil.SanitizeUTF8(call.ID) == call.ID &&
			call.ArgumentIntegrity == "valid" && call.FinalIdentity == "valid" &&
			strings.HasPrefix(strings.TrimSpace(call.Arguments), "{") && jsontext.Value(call.Arguments).IsValid() &&
			stringutil.SanitizeUTF8(call.Arguments) == call.Arguments {
			name = call.Name
		}
		c.fileCalls[call.ID] = name
	}
	if result := event.ToolResult; result != nil {
		c.record(result.ID)
		c.resultsPerCall[result.ID]++
		if c.fileCalls[result.ID] != result.Name {
			c.fileCalls[result.ID] = ""
		}
	}
}

func (c *fxCertifier) clone() *fxCertifier {
	return &fxCertifier{fileCalls: maps.Clone(c.fileCalls), resultsPerCall: maps.Clone(c.resultsPerCall), log: slices.Clone(c.log), track: c.track}
}

// mark returns a point rollback can return to.
func (c *fxCertifier) mark() int { return len(c.log) }

func (c *fxCertifier) rollback(mark int) {
	for len(c.log) > mark {
		change := c.log[len(c.log)-1]
		c.log = c.log[:len(c.log)-1]
		if change.hadCall {
			c.fileCalls[change.id] = change.call
		} else {
			delete(c.fileCalls, change.id)
		}
		c.resultsPerCall[change.id] = change.results
	}
}

// fxFinishSession numbers the messages, downgrades certified results that
// aren't a call's only answer, and fills the fields derived from them.
func fxFinishSession(ctx context.Context, session *ParsedSession, messages []ParsedMessage, cert *fxCertifier) error {
	for i := range messages {
		messages[i].Ordinal, messages[i].ContentLength = i, len(messages[i].Content)
		for j := range messages[i].ToolResults {
			result := &messages[i].ToolResults[j]
			if strings.HasPrefix(result.Source, FXCompleteFileResultSourcePrefix) &&
				(cert.resultsPerCall[result.ToolUseID] != 1 || cert.fileCalls[result.ToolUseID] == "") {
				result.Source = "tool_result"
			}
		}
	}
	firstMessage, userCount, err := firstMessageAndUserCountContext(ctx, messages)
	if err != nil {
		return err
	}
	session.FirstMessage, session.UserMessageCount = firstMessage, userCount
	session.MessageCount = len(messages)
	if session.SessionName == "" {
		session.SessionName = session.FirstMessage
	}
	return nil
}

func fxArtifactRefValid(ref string) bool {
	return strings.HasSuffix(ref, ".txt") && filepath.Base(ref) == ref && !strings.ContainsAny(ref, `/\`)
}

// fxAppendEvent adds one event to messages. fullOutput returns a result's
// complete body when it is stored outside the log.
func fxAppendEvent(messages *[]ParsedMessage, event *fxEvent, timestamp time.Time, fullOutput func(*fxToolResult, int) (string, bool)) {
	message := ParsedMessage{Timestamp: timestamp}
	switch {
	case event.User != nil:
		message.Role, message.Content = RoleUser, event.User.Text
	case event.Steering != nil:
		message.Role, message.Content = RoleUser, event.Steering.Text
	case event.Assistant != nil:
		message.Role, message.Content = RoleAssistant, event.Assistant.Text
		if replay := event.Assistant.Replay; replay != nil && replay.Source != nil {
			message.Model, message.ProviderID = replay.Source.Model, string(replay.Source.Provider)
		}
	case event.ToolCall != nil:
		call := event.ToolCall
		tool := ParsedToolCall{
			ToolUseID: call.ID, ToolName: call.Name,
			InputJSON: call.Arguments,
			Category:  NormalizeToolCategory(call.Name),
		}
		if tool.ToolName == "skill" {
			tool.SkillName = gjson.Get(tool.InputJSON, "name").Str
			location := gjson.Get(tool.InputJSON, "location").Str
			if tool.SkillName == "" && location != "" {
				tool.SkillName = path.Base(location)
				if decoded, err := url.PathUnescape(tool.SkillName); err == nil {
					tool.SkillName = decoded
				}
			}
		}
		if len(*messages) == 0 || (*messages)[len(*messages)-1].Role != RoleAssistant {
			*messages = append(*messages, ParsedMessage{Role: RoleAssistant, Timestamp: timestamp})
		}
		assistant := &(*messages)[len(*messages)-1]
		assistant.ToolCalls = append(assistant.ToolCalls, tool)
		assistant.HasToolUse = true
		return
	case event.ToolResult != nil:
		result := event.ToolResult
		message.Role = RoleUser
		status := ""
		switch result.Status {
		case "success":
			status = "completed"
		case "failure":
			status = "errored"
		}
		preview := gjson.ParseBytes(result.Preview)
		toolResult := ParsedToolResult{ToolUseID: result.ID, Source: "tool_result", Status: status, ContentLength: toolResultContentLength(preview)}
		if preview.Type != gjson.Null {
			toolResult.ContentRaw = preview.Raw
		}
		if full, ok := fullOutput(result, len(preview.Str)); ok {
			if raw, err := json.Marshal(full); err == nil {
				toolResult.ContentLength, toolResult.ContentRaw = len(full), string(raw)
			}
		}
		// Certify inline text only. The artifact reader may return display
		// text with an AgentsView truncation notice.
		if status != "" && preview.Type == gjson.String && result.completeFileResult(preview.Str) {
			toolResult.Source = FXCompleteFileResultSourcePrefix + result.Name
		}
		message.ToolResults = []ParsedToolResult{toolResult}
	case event.Checkpoint != nil:
		message.Role, message.Content = RoleSystem, event.Checkpoint.Summary
		message.IsSystem, message.IsCompactBoundary = true, true
		message.SourceSubtype = "compact_boundary"
	case event.Interrupted != nil:
		if event.Interrupted.Text == "" {
			return
		}
		message.Role, message.Content = RoleAssistant, event.Interrupted.Text
	default:
		return
	}
	*messages = append(*messages, message)
}
