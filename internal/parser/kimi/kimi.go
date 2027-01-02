package kimi

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

// defaultKimiModel is the model name used to price Kimi turns when the
// session files carry no model identifier (Kimi wire logs omit it).
//
// How the estimate works:
//
//   - The wire logs do not record which model served each turn, and Kimi
//     offers several models concurrently at different rates (e.g.
//     kimi-k2.7-code, kimi-k2.6, kimi-k2.5), so the exact price is
//     unknowable from the logs. We approximate it with a recent Kimi
//     model that has a cleanly matchable rate in the pricing catalog.
//   - Prices come from the LiteLLM catalog (a community-maintained price
//     list), not from Kimi/Moonshot directly, so the rate itself is also
//     an approximation. The cost engine canonicalizes model names before
//     matching (drops the provider prefix before the last "/", lowercases,
//     strips non-alphanumerics) and rejects a catalog entry whose provider
//     conflicts with the model's. "moonshot/kimi-k2.6" therefore resolves
//     to the catalog's "moonshot/kimi-k2.6" rate (currently 0.95 in /
//     4.0 out per Mtok).
//   - k2.6 rather than k2.7 is deliberate: as of this writing the catalog
//     prices k2.7 only under a cloudflare-namespaced key
//     ("cloudflare/@cf/moonshotai/kimi-k2.7-code"), which the provider
//     conflict rule rejects for a "moonshot/" model. k2.6 has a clean
//     "moonshot/kimi-k2.6" entry and the same 0.95/4.0 rate, so it is the
//     more robust proxy at an identical price. Switch to k2.7 once the
//     catalog gains a cleanly matchable (moonshot/ or unqualified) entry.
//
// This is deliberately an ESTIMATE, not exact billing:
//
//   - The real per-turn model is unknown; turns served by a cheaper or
//     pricier Kimi model are mis-estimated by the rate gap between them.
//   - Catalog prices drift; we pin to one representative version rather
//     than guessing per-session rates.
//
// Bump this constant when the catalog gains a newer, cleanly matchable
// Kimi model so the estimate keeps tracking a current rate.
const defaultKimiModel = "moonshot/kimi-k2.6"

// kimiSessionIDFromPath extracts the raw Kimi session ID from its
// wire.jsonl path. Legacy paths yield "<project>:<session>"; .kimi-code
// paths yield "<workdir>:<agent>:<session>".
func kimiSessionIDFromPath(path string) string {
	dir := filepath.Dir(path)
	base := filepath.Base(dir)
	parent := filepath.Dir(dir)
	if layout := filepath.Base(parent); layout == "agents" || layout == "subagents" {
		// New layout: .../<workdir>_<hash>/session_<uuid>/agents/<agent>/wire.jsonl
		agentID := base
		sessionDir := filepath.Dir(parent)
		sessionUUID := filepath.Base(sessionDir)
		workdirDir := filepath.Dir(sessionDir)
		projHash := filepath.Base(workdirDir)
		if layout == "subagents" {
			return projHash + ":subagents:" + sessionUUID + ":" + agentID
		}
		return projHash + ":" + agentID + ":" + sessionUUID
	}

	// Legacy layout: .../<project-hash>/<session-uuid>/wire.jsonl
	sessionUUID := base
	projHash := filepath.Base(parent)
	return projHash + ":" + sessionUUID
}

// DecodeKimiProjectDir extracts a human-readable project name from a
// .kimi-code session directory. The directory is encoded as
// "wd_<workdir>_<12-hex-hash>" (e.g. "wd_kimi-code_057f5c09ee3f"),
// where the workdir name may itself contain underscores or hyphens.
// Legacy .kimi sessions use opaque project hashes, which do not
// carry the "wd_" prefix and are returned unchanged.
func DecodeKimiProjectDir(dirName string) string {
	if dirName == "" || !strings.HasPrefix(dirName, "wd_") {
		return dirName
	}
	name := strings.TrimPrefix(dirName, "wd_")
	if i := strings.LastIndex(name, "_"); i > 0 && isKimiHash(name[i+1:]) {
		name = name[:i]
	}
	return name
}

// isKimiHash reports whether s is a 12-character hexadecimal hash of
// the kind .kimi-code appends to its workdir directory names.
func isKimiHash(s string) bool {
	if len(s) != 12 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isHex := (c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'f') ||
			(c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// kimiIDComponentsValid reports whether the given path-derived
// components can form a session ID that provider raw-ID lookup can
// round-trip back to the source file. Each component must itself be a
// valid session ID (alphanumeric, '-', '_'); a ':' or any other
// character outside that set would break the ':'-delimited ID split
// and validation. Sessions with such names are skipped at discovery
// time rather than imported in a state that cannot be resynced.
func kimiIDComponentsValid(components ...string) bool {
	for _, c := range components {
		if !parser.IsValidSessionID(c) {
			return false
		}
	}
	return true
}

// parseSession parses a Kimi wire.jsonl file. Legacy Kimi CLI
// sessions store nested message.type records (TurnBegin, ContentPart,
// ToolCall, ToolResult, StatusUpdate, TurnEnd). Kimi Code sessions store
// top-level records (turn.prompt, context.append_loop_event, usage.record).
func parseKimiSession(
	ctx context.Context, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	return parseKimiSessionWithFallbackModel(
		ctx, path, project, machine, defaultKimiModel,
	)
}

func parseKimiSessionWithFallbackModel(
	ctx context.Context, path, project, machine, fallbackModel string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)

	// Extract session ID from path. Both legacy and .kimi-code
	// layouts are supported.
	sessionID := kimiSessionIDFromPath(path)

	var (
		messages     []parser.ParsedMessage
		firstMessage string
		ordinal      int

		startTime time.Time
		endTime   time.Time

		// Accumulate content parts and tool calls for the
		// current assistant turn.
		pendingText             []string
		pendingThinkingText     []string
		pendingToolCall         []parser.ParsedToolCall
		pendingModel            string
		pendingTokenUsage       jsontext.Value
		pendingContextTokens    int
		pendingOutputTokens     int
		pendingHasContextTokens bool
		pendingHasOutputTokens  bool
		pendingStopReason       string
		// Kimi Work can write tool.result before the step's trailing usage.
		pendingUsageMessageIndex = -1
		hasThinking              bool
		hasToolUse               bool
		cwd                      string

		// Track token usage from StatusUpdate.
		inputTokens          int
		cacheReadTokens      int
		cacheCreationTokens  int
		totalOutputTokens    int
		peakContextTokens    int
		hasTotalOutputTokens bool
		hasPeakContextTokens bool

		// Current record timestamp and pending assistant
		// turn timestamp (latest seen).
		currentTS time.Time
		pendingTS time.Time

		currentModel = fallbackModel

		// Requests outside any turn.
		requestEvents []parser.ParsedUsageEvent
	)

	resetAssistantTurn := func() {
		pendingText = nil
		pendingThinkingText = nil
		pendingToolCall = nil
		pendingModel = ""
		pendingTokenUsage = nil
		pendingContextTokens = 0
		pendingOutputTokens = 0
		pendingHasContextTokens = false
		pendingHasOutputTokens = false
		pendingStopReason = ""
		pendingTS = time.Time{}
		hasThinking = false
		hasToolUse = false
	}

	flushAssistantTurn := func() int {
		content := strings.Join(pendingText, "\n")
		if strings.TrimSpace(content) == "" &&
			len(pendingToolCall) == 0 {
			resetAssistantTurn()
			return -1
		}

		// Kimi wire logs often omit the model; fall back to the current
		// (defaulted) model so turns can still be priced.
		turnModel := pendingModel
		if turnModel == "" {
			turnModel = currentModel
		}

		messageIndex := len(messages)
		messages = append(messages, parser.ParsedMessage{
			Ordinal:          ordinal,
			Role:             parser.RoleAssistant,
			Content:          content,
			ThinkingText:     strings.Join(pendingThinkingText, "\n"),
			Timestamp:        pendingTS,
			HasThinking:      hasThinking,
			HasToolUse:       hasToolUse,
			ContentLength:    len(content),
			ToolCalls:        pendingToolCall,
			Model:            turnModel,
			TokenUsage:       pendingTokenUsage,
			ContextTokens:    pendingContextTokens,
			OutputTokens:     pendingOutputTokens,
			HasContextTokens: pendingHasContextTokens,
			HasOutputTokens:  pendingHasOutputTokens,
			StopReason:       pendingStopReason,
		})
		ordinal++
		resetAssistantTurn()
		return messageIndex
	}

	hasPendingAssistantTurn := func() bool {
		return strings.TrimSpace(strings.Join(pendingText, "\n")) != "" ||
			len(pendingToolCall) > 0
	}

	attachPendingTurn := func(message *parser.ParsedMessage) {
		if pendingModel != "" {
			message.Model = pendingModel
		} else if message.Model == "" {
			message.Model = currentModel
		}
		if len(message.TokenUsage) == 0 && len(pendingTokenUsage) > 0 {
			message.TokenUsage = pendingTokenUsage
			message.OutputTokens = pendingOutputTokens
			message.ContextTokens = pendingContextTokens
			message.HasOutputTokens = pendingHasOutputTokens
			message.HasContextTokens = pendingHasContextTokens
		}
		if pendingStopReason != "" {
			message.StopReason = pendingStopReason
		}
	}

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}

		root := gjson.Parse(line)
		recordType := root.Get("type").Str

		if t, ok := kimiRecordTimestamp(root); ok {
			if startTime.IsZero() || t.Before(startTime) {
				startTime = t
			}
			if t.After(endTime) {
				endTime = t
			}
			currentTS = t
		}

		// Top-level "type" = "metadata" line.
		if recordType == "metadata" {
			continue
		}

		msgType := root.Get("message.type").Str
		payload := root.Get("message.payload")

		if msgType == "" && recordType != "" {
			switch recordType {
			case "config.update":
				if model := root.Get("modelAlias").Str; model != "" {
					currentModel = model
				}
				if value := root.Get("cwd").Str; value != "" {
					cwd = value
				}

			case "turn.prompt", "turn.steer":
				flushAssistantTurn()
				pendingUsageMessageIndex = -1

				userText := kimiContentPartsText(root.Get("input"))
				if userText == "" {
					continue
				}

				if firstMessage == "" {
					firstMessage = parser.Truncate(
						strings.ReplaceAll(userText, "\n", " "),
						300,
					)
				}

				messages = append(messages, parser.ParsedMessage{
					Ordinal:       ordinal,
					Role:          parser.RoleUser,
					Content:       userText,
					Timestamp:     currentTS,
					ContentLength: len(userText),
				})
				ordinal++

			case "context.append_loop_event":
				event := root.Get("event")
				switch event.Get("type").Str {
				case "content.part":
					part := event.Get("part")
					contentType := part.Get("type").Str
					switch contentType {
					case "text":
						text := part.Get("text").Str
						if text != "" {
							if pendingTS.IsZero() {
								pendingTS = currentTS
							}
							pendingText = append(pendingText, text)
						}
					case "think":
						think := part.Get("think").Str
						if think == "" {
							think = part.Get("text").Str
						}
						if think != "" {
							if pendingTS.IsZero() {
								pendingTS = currentTS
							}
							hasThinking = true
							pendingThinkingText = append(
								pendingThinkingText, think,
							)
							pendingText = append(pendingText,
								"[Thinking]\n"+think+"\n[/Thinking]")
						}
					}

				case "tool.call":
					if pendingTS.IsZero() {
						pendingTS = currentTS
					}
					hasToolUse = true
					fnName := event.Get("name").Str
					fnArgs := kimiRawJSON(event.Get("args"))
					toolID := event.Get("toolCallId").Str

					tc := parser.ParsedToolCall{
						ToolUseID: toolID,
						ToolName:  fnName,
						Category:  parser.NormalizeToolCategory(fnName),
						InputJSON: fnArgs,
						SkillName: parser.InferToolSkillName(ctx,
							fnName, fnArgs,
						),
					}
					argsResult := kimiJSONResult(event.Get("args"))
					tc.Rendering = parser.FormatKimiToolUse(fnName, argsResult)
					pendingToolCall = append(pendingToolCall, tc)
					pendingText = append(pendingText, tc.Rendering)

				case "tool.result":
					if index := flushAssistantTurn(); index >= 0 {
						pendingUsageMessageIndex = index
					}

					toolCallID := event.Get("toolCallId").Str
					result := event.Get("result")
					isError := result.Get("isError").Bool()
					output := extractKimiToolOutput(result.Get("output"))
					if output == "" {
						output = result.Get("message").Str
					}
					if isError && output == "" {
						output = "[error]"
					}

					quoted, err := jsonutil.Marshal(output)
					if err != nil {
						continue
					}

					messages = append(messages, parser.ParsedMessage{
						Ordinal:   ordinal,
						Role:      parser.RoleUser,
						Timestamp: currentTS,
						ToolResults: []parser.ParsedToolResult{{
							ToolUseID:     toolCallID,
							ContentRaw:    string(quoted),
							ContentLength: len(output),
						}},
					})
					ordinal++

				case "step.end":
					if model := event.Get("model").Str; model != "" {
						pendingModel = model
					} else if pendingModel == "" {
						pendingModel = currentModel
					}
					pendingStopReason = event.Get("finishReason").Str
					if usage := event.Get("usage"); usage.Exists() {
						tokenUsage, outputTokens, contextTokens,
							hasOutput, hasContext := kimiNativeTokenUsage(usage)
						pendingTokenUsage = tokenUsage
						pendingOutputTokens = outputTokens
						pendingContextTokens = contextTokens
						pendingHasOutputTokens = hasOutput
						pendingHasContextTokens = hasContext
						if hasOutput {
							hasTotalOutputTokens = true
							totalOutputTokens += outputTokens
						}
						if hasContext {
							hasPeakContextTokens = true
							if contextTokens > peakContextTokens {
								peakContextTokens = contextTokens
							}
						}
					}
					if !hasPendingAssistantTurn() &&
						pendingUsageMessageIndex >= 0 &&
						pendingUsageMessageIndex < len(messages) {
						target := &messages[pendingUsageMessageIndex]
						attachPendingTurn(target)
						hasAttachedUsage := len(target.TokenUsage) > 0
						resetAssistantTurn()
						if hasAttachedUsage {
							pendingUsageMessageIndex = -1
						}
					} else {
						flushAssistantTurn()
						pendingUsageMessageIndex = -1
					}

				case "step.begin":
					pendingUsageMessageIndex = -1
				}

			case "usage.record":
				// Kimi Code repeats a turn's usage here. A compaction and a
				// prompt prediction are recorded nowhere else.
				if scope := root.Get("usageScope").Str; scope == "session" || scope == "prediction" {
					if event, ok := kimiRequestEvent(root, currentModel, currentTS); ok {
						event.DedupKey = fmt.Sprintf("kimi:request:%s:%d", sessionID, len(requestEvents))
						requestEvents = append(requestEvents, event)
						if event.OutputTokens > 0 {
							hasTotalOutputTokens = true
							totalOutputTokens += event.OutputTokens
						}
					}
					continue
				}
				if model := root.Get("model").Str; model != "" {
					currentModel = model
				}
				if usage := root.Get("usage"); usage.Exists() &&
					len(messages) > 0 {
					var target *parser.ParsedMessage
					last := &messages[len(messages)-1]
					if last.Role == parser.RoleAssistant && len(last.TokenUsage) == 0 {
						target = last
					} else if pendingUsageMessageIndex >= 0 &&
						pendingUsageMessageIndex < len(messages) {
						candidate := &messages[pendingUsageMessageIndex]
						if candidate.Role == parser.RoleAssistant &&
							len(candidate.TokenUsage) == 0 {
							target = candidate
						}
					}
					if target != nil {
						tokenUsage, outputTokens, contextTokens,
							hasOutput, hasContext := kimiNativeTokenUsage(usage)
						target.Model = currentModel
						target.TokenUsage = tokenUsage
						target.OutputTokens = outputTokens
						target.ContextTokens = contextTokens
						target.HasOutputTokens = hasOutput
						target.HasContextTokens = hasContext
						if hasOutput {
							hasTotalOutputTokens = true
							totalOutputTokens += outputTokens
						}
						if hasContext {
							hasPeakContextTokens = true
							if contextTokens > peakContextTokens {
								peakContextTokens = contextTokens
							}
						}
						if len(tokenUsage) > 0 {
							pendingUsageMessageIndex = -1
						}
					}
				}
			}
			continue
		}

		switch msgType {
		case "CompactionEnd":
			flushAssistantTurn()
			boundary := parser.CompactBoundary("", currentTS)
			boundary.Ordinal = ordinal
			messages = append(messages, boundary)
			ordinal++
		case "TurnBegin", "SteerInput":
			flushAssistantTurn()

			input := payload.Get("user_input")
			userText := input.Str
			if input.IsArray() {
				userText = kimiContentPartsText(input)
			}
			if userText == "" {
				continue
			}

			if firstMessage == "" {
				firstMessage = parser.Truncate(
					strings.ReplaceAll(userText, "\n", " "),
					300,
				)
			}

			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       userText,
				Timestamp:     currentTS,
				ContentLength: len(userText),
			})
			ordinal++

		case "ContentPart":
			contentType := payload.Get("type").Str
			switch contentType {
			case "text":
				text := payload.Get("text").Str
				if text != "" {
					if pendingTS.IsZero() {
						pendingTS = currentTS
					}
					pendingText = append(pendingText, text)
				}
			case "think":
				think := payload.Get("think").Str
				if think != "" {
					if pendingTS.IsZero() {
						pendingTS = currentTS
					}
					hasThinking = true
					pendingThinkingText = append(
						pendingThinkingText, think,
					)
					pendingText = append(pendingText,
						"[Thinking]\n"+think+"\n[/Thinking]")
				}
			}

		case "ToolCall":
			if pendingTS.IsZero() {
				pendingTS = currentTS
			}
			hasToolUse = true
			fnName := payload.Get("function.name").Str
			fnArgs := payload.Get("function.arguments").Str
			toolID := payload.Get("id").Str

			tc := parser.ParsedToolCall{
				ToolUseID: toolID,
				ToolName:  fnName,
				Category:  parser.NormalizeToolCategory(fnName),
				InputJSON: fnArgs,
				SkillName: parser.InferToolSkillName(ctx,
					fnName, fnArgs,
				),
			}
			// Format tool use display text and keep it on the call so
			// storage policies that drop tool inputs can replace it.
			tc.Rendering = parser.FormatKimiToolUse(fnName, gjson.Parse(fnArgs))
			pendingToolCall = append(pendingToolCall, tc)
			pendingText = append(pendingText, tc.Rendering)

		case "ToolResult":
			flushAssistantTurn()

			toolCallID := payload.Get("tool_call_id").Str
			returnVal := payload.Get("return_value")
			isError := returnVal.Get("is_error").Bool()

			output := extractKimiToolOutput(returnVal.Get("output"))
			if isError && output == "" {
				output = "[error]"
			}

			quoted, err := jsonutil.Marshal(output)
			if err != nil {
				continue
			}

			tr := parser.ParsedToolResult{
				ToolUseID:     toolCallID,
				ContentRaw:    string(quoted),
				ContentLength: len(output),
			}

			messages = append(messages, parser.ParsedMessage{
				Ordinal:     ordinal,
				Role:        parser.RoleUser,
				Timestamp:   currentTS,
				ToolResults: []parser.ParsedToolResult{tr},
			})
			ordinal++

		case "StatusUpdate":
			usage := payload.Get("token_usage")
			inputTokens += int(usage.Get("input_other").Int())
			cacheReadTokens += int(usage.Get("input_cache_read").Int())
			cacheCreationTokens += int(usage.Get("input_cache_creation").Int())
			if out := usage.Get("output"); out.Exists() {
				hasTotalOutputTokens = true
				totalOutputTokens += int(out.Int())
			}
			if ctx := payload.Get("context_tokens"); ctx.Exists() {
				hasPeakContextTokens = true
				ctxTokens := int(ctx.Int())
				if ctxTokens > peakContextTokens {
					peakContextTokens = ctxTokens
				}
			}

		case "TurnEnd":
			flushAssistantTurn()

		case "StepBegin":
			// Informational; no action needed.
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}

	// Flush any remaining assistant content.
	flushAssistantTurn()

	if len(messages) == 0 {
		return nil, nil, nil
	}

	// Derive a cleaner project name from the hash.
	displayProject := project
	if displayProject == "" {
		displayProject = "kimi"
	}

	userCount := 0
	for _, m := range messages {
		if m.Role == parser.RoleUser && m.Content != "" {
			userCount++
		}
	}

	sess := &parser.ParsedSession{
		MalformedLines:              lr.SkippedLines(),
		ID:                          "kimi:" + sessionID,
		Project:                     displayProject,
		Machine:                     machine,
		Agent:                       parser.AgentKimi,
		Cwd:                         cwd,
		FirstMessage:                firstMessage,
		StartedAt:                   startTime,
		EndedAt:                     endTime,
		MessageCount:                len(messages),
		UserMessageCount:            userCount,
		TotalOutputTokens:           totalOutputTokens,
		PeakContextTokens:           peakContextTokens,
		HasTotalOutputTokens:        hasTotalOutputTokens,
		HasPeakContextTokens:        hasPeakContextTokens,
		AggregateTokenPresenceKnown: true,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}

	for i := range requestEvents {
		requestEvents[i].SessionID = sess.ID
	}
	sess.UsageEvents = requestEvents

	// Price StatusUpdate totals once, unless messages carry their own usage.
	// Only Kimi CLI writes them, and only Kimi Code writes request events.
	if len(requestEvents) > 0 {
		return sess, messages, nil
	}
	if totalOutputTokens > 0 || inputTokens > 0 || cacheReadTokens > 0 || cacheCreationTokens > 0 {
		hasPerMessageTokens := false
		for _, m := range messages {
			if len(m.TokenUsage) > 0 {
				hasPerMessageTokens = true
				break
			}
		}
		if !hasPerMessageTokens {
			sess.UsageEvents = []parser.ParsedUsageEvent{{
				SessionID:                sess.ID,
				Source:                   "session",
				Model:                    currentModel,
				InputTokens:              inputTokens,
				CacheReadInputTokens:     cacheReadTokens,
				CacheCreationInputTokens: cacheCreationTokens,
				OutputTokens:             totalOutputTokens,
				OccurredAt:               parser.TimeString(endTime, startTime),
				DedupKey:                 "kimi:session:" + sessionID,
			}}
		}
	}

	return sess, messages, nil
}

func kimiRecordTimestamp(root gjson.Result) (time.Time, bool) {
	if ts := root.Get("timestamp"); ts.Type == gjson.Number {
		sec := int64(ts.Float())
		nsec := int64((ts.Float() - float64(sec)) * 1e9)
		return time.Unix(sec, nsec), true
	}
	if ts := root.Get("time"); ts.Type == gjson.Number {
		return time.UnixMilli(ts.Int()), true
	}
	if ts := root.Get("created_at"); ts.Type == gjson.Number {
		return time.UnixMilli(ts.Int()), true
	}
	return time.Time{}, false
}

func kimiContentPartsText(parts gjson.Result) string {
	if !parts.IsArray() {
		return ""
	}
	var out []string
	parts.ForEach(func(_, part gjson.Result) bool {
		if part.Get("type").Str == "text" {
			if text := part.Get("text").Str; text != "" {
				out = append(out, text)
			}
		}
		return true
	})
	return strings.Join(out, "\n")
}

func kimiRawJSON(value gjson.Result) string {
	if !value.Exists() {
		return ""
	}
	if value.Type == gjson.String && parser.ValidJSONText(value.Str) {
		return jsonutil.SanitizeRawJSON(jsontext.Value(value.Str))
	}
	return jsonutil.SanitizeRawJSON(jsontext.Value(value.Raw))
}

func kimiJSONResult(value gjson.Result) gjson.Result {
	raw := kimiRawJSON(value)
	if parser.ValidJSONText(raw) {
		return gjson.Parse(raw)
	}
	return value
}

// kimiRequestEvent returns the usage of a request that belongs to no turn.
func kimiRequestEvent(
	record gjson.Result, fallbackModel string, ts time.Time,
) (parser.ParsedUsageEvent, bool) {
	usage := record.Get("usage")
	event := parser.ParsedUsageEvent{
		Source:                   "usage-record", // One request, so prices for long prompts apply.
		Model:                    cmp.Or(record.Get("model").Str, fallbackModel),
		InputTokens:              int(usage.Get("inputOther").Int()),
		OutputTokens:             int(usage.Get("output").Int()),
		CacheReadInputTokens:     int(usage.Get("inputCacheRead").Int()),
		CacheCreationInputTokens: int(usage.Get("inputCacheCreation").Int()),
		OccurredAt:               parser.TimeString(ts.UTC(), time.Time{}),
	}
	return event, event.InputTokens > 0 || event.OutputTokens > 0 ||
		event.CacheReadInputTokens > 0 || event.CacheCreationInputTokens > 0
}

func kimiNativeTokenUsage(
	usage gjson.Result,
) (jsontext.Value, int, int, bool, bool) {
	var (
		inputOther          int
		output              int
		inputCacheRead      int
		inputCacheCreate    int
		hasInputOther       bool
		hasOutput           bool
		hasInputCacheRead   bool
		hasInputCacheCreate bool
	)

	if f := usage.Get("inputOther"); f.Exists() {
		inputOther = int(f.Int())
		hasInputOther = true
	}
	if f := usage.Get("output"); f.Exists() {
		output = int(f.Int())
		hasOutput = true
	}
	if f := usage.Get("inputCacheRead"); f.Exists() {
		inputCacheRead = int(f.Int())
		hasInputCacheRead = true
	}
	if f := usage.Get("inputCacheCreation"); f.Exists() {
		inputCacheCreate = int(f.Int())
		hasInputCacheCreate = true
	}

	if !hasInputOther && !hasOutput && !hasInputCacheRead &&
		!hasInputCacheCreate {
		return nil, 0, 0, false, false
	}

	normalized := map[string]int{
		"input_tokens":                inputOther,
		"output_tokens":               output,
		"cache_read_input_tokens":     inputCacheRead,
		"cache_creation_input_tokens": inputCacheCreate,
	}
	raw, err := jsonutil.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return nil, 0, 0, false, false
	}

	contextTokens := inputOther + inputCacheRead + inputCacheCreate
	hasContext := hasInputOther || hasInputCacheRead || hasInputCacheCreate
	return raw, output, contextTokens, hasOutput, hasContext
}

// extractKimiToolOutput extracts text from a Kimi tool result
// output field. The output can be a plain string or an array of
// objects with {"type": "text", "text": "..."} entries.
func extractKimiToolOutput(output gjson.Result) string {
	if output.Type == gjson.String {
		return output.Str
	}
	if output.IsArray() {
		var parts []string
		output.ForEach(func(_, item gjson.Result) bool {
			if t := item.Get("text").Str; t != "" {
				parts = append(parts, t)
			}
			return true
		})
		return strings.Join(parts, "\n")
	}
	if output.Raw != "" && output.Raw != "null" {
		return output.Raw
	}
	return ""
}
