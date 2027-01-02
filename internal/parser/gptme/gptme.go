package gptme

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
)

// parseSession parses a gptme conversation.jsonl file. gptme stores one
// message per line with role/content/timestamp fields. Assistant messages
// carry an optional metadata object with model and usage sub-fields.
func (p *gptmeProvider) parseSession(
	ctx context.Context, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)

	sessionName := filepath.Base(filepath.Dir(path))
	sessionID := "gptme:" + sessionName

	var (
		messages       []parser.ParsedMessage
		events         []parser.ParsedUsageEvent
		tsObs          []parser.GptmeTimestampObservation
		startedAt      time.Time
		endedAt        time.Time
		ordinal        int
		userCount      int
		malformedLines int
		firstMsg       string
		currentModel   string
	)

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !gjson.Valid(line) || !gjson.Parse(line).IsObject() {
			malformedLines++
			continue
		}

		roleField := gjson.Get(line, "role")
		if roleField.Type != gjson.String {
			malformedLines++
			continue
		}
		role := roleField.Str
		if role != "user" && role != "assistant" && role != "system" {
			malformedLines++
			continue
		}
		rawTS := gjson.Get(line, "timestamp").Str
		ts := parser.ParseHermesTimestamp(strings.Replace(rawTS, " ", "T", 1))
		obsUTC, obsPre262UTC, obsExplicit, obsOK := classifyGptmeTimestamp(rawTS)
		if !ts.IsZero() {
			if startedAt.IsZero() {
				startedAt = ts
			}
			endedAt = ts
		}

		// Carry model forward from assistant messages.
		if role == "assistant" {
			if m := gjson.Get(line, "metadata.model").Str; m != "" {
				currentModel = gptmeModelID(m)
			}
		}

		switch role {
		case "user":
			contentField := gjson.Get(line, "content")
			if !contentField.Exists() || contentField.Type != gjson.String {
				malformedLines++
				continue
			}
			content := strings.TrimSpace(contentField.Str)
			if content == "" {
				continue
			}
			if firstMsg == "" {
				firstMsg = parser.Truncate(
					strings.ReplaceAll(content, "\n", " "), 300,
				)
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       content,
				Timestamp:     ts,
				ContentLength: len(content),
			})
			if obsOK {
				tsObs = append(tsObs, parser.GptmeTimestampObservation{
					Role:       parser.RoleUser,
					UTC:        obsUTC,
					Pre262UTC:  obsPre262UTC,
					Content:    content,
					IsExplicit: obsExplicit,
				})
			}
			ordinal++
			userCount++

		case "assistant":
			contentField := gjson.Get(line, "content")
			if !contentField.Exists() || contentField.Type != gjson.String {
				malformedLines++
				continue
			}
			content := strings.TrimSpace(contentField.Str)
			if content == "" {
				continue
			}
			pm := parser.ParsedMessage{
				Ordinal:            ordinal,
				Role:               parser.RoleAssistant,
				Content:            content,
				Timestamp:          ts,
				Model:              currentModel,
				ContentLength:      len(content),
				TokenPresenceKnown: true,
			}
			applyGptmeTokenUsage(&pm, line)
			if ev, ok := gptmeExactCostEvent(line, sessionID, ordinal, currentModel, ts, startedAt); ok {
				// Keep the display fields and presence flags, but bill tokens only
				// through the usage event to avoid double-counting in the DB.
				pm.TokenUsage = nil
				events = append(events, ev)
			}
			messages = append(messages, pm)
			if obsOK {
				tsObs = append(tsObs, parser.GptmeTimestampObservation{
					Role:       parser.RoleAssistant,
					UTC:        obsUTC,
					Pre262UTC:  obsPre262UTC,
					Content:    content,
					IsExplicit: obsExplicit,
				})
			}
			ordinal++

		case "system":
			// gptme uses system messages for both injected context and tool output.
			if gjson.Get(line, "pinned").Bool() || gjson.Get(line, "hide").Bool() || gjson.Get(line, "ui_only").Bool() {
				continue
			}
			contentField := gjson.Get(line, "content")
			if !contentField.Exists() || contentField.Type != gjson.String {
				malformedLines++
				continue
			}
			content := strings.TrimSpace(contentField.Str)
			if content == "" {
				continue
			}
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleAssistant,
				SourceSubtype: parser.SourceSubtypeToolResult,
				Model:         currentModel,
				Content:       content,
				Timestamp:     ts,
				ContentLength: len(content),
			})
			if obsOK {
				tsObs = append(tsObs, parser.GptmeTimestampObservation{
					Role:       parser.RoleAssistant,
					UTC:        obsUTC,
					Pre262UTC:  obsPre262UTC,
					Content:    content,
					IsExplicit: obsExplicit,
				})
			}
			ordinal++
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("reading gptme %s: %w", path, err)
	}

	if len(messages) == 0 {
		return nil, nil, nil, nil
	}

	project := gptmeProjectFromSessionName(sessionName)
	if project == "" {
		project = "unknown"
	}

	sess := &parser.ParsedSession{
		MalformedLines:             lr.SkippedLines() + malformedLines,
		GptmeTimestampObservations: tsObs,
		ID:                         sessionID,
		Project:                    project,
		Machine:                    machine,
		Agent:                      parser.AgentGptme,
		FirstMessage:               firstMsg,
		StartedAt:                  startedAt,
		EndedAt:                    endedAt,
		MessageCount:               len(messages),
		UserMessageCount:           userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}

	parser.AccumulateMessageTokenUsage(sess, messages)

	return sess, messages, events, nil
}

func classifyGptmeTimestamp(rawTS string) (utcTS, pre262UTC string, isExplicit, ok bool) {
	if rawTS == "" {
		return "", "", false, false
	}
	s := strings.Replace(rawTS, " ", "T", 1)
	if t, err := time.ParseInLocation("2006-01-02T15:04:05.999999", s, time.Local); err == nil { //nolint:forbidigo // gptme v262 parses naive wall-clock timestamps in time.Local.
		pre := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
		return t.UTC().Format(time.RFC3339Nano), pre.Format(time.RFC3339Nano), false, true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339Nano), "", true, true
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", s, time.Local); err == nil { //nolint:forbidigo // gptme v262 parses naive wall-clock timestamps in time.Local.
		pre := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
		return t.UTC().Format(time.RFC3339Nano), pre.Format(time.RFC3339Nano), false, true
	}
	return "", "", false, false
}

// gptmeExactCostEvent builds a ParsedUsageEvent when the assistant message
// carries a provider-reported billed cost (metadata.cost_source == "provider").
// The caller must clear the message's TokenUsage when this returns an event;
// display token fields remain on the message, but billing tokens belong only
// to the event.
func gptmeExactCostEvent(
	line, sessionID string,
	ordinal int,
	model string,
	ts, sessionStart time.Time,
) (parser.ParsedUsageEvent, bool) {
	if gjson.Get(line, "metadata.cost_source").Str != "provider" {
		return parser.ParsedUsageEvent{}, false
	}
	costField := gjson.Get(line, "metadata.cost")
	if !costField.Exists() || costField.Type != gjson.Number || costField.Num < 0 {
		return parser.ParsedUsageEvent{}, false
	}
	cost, err := money.ParseDollars(costField.Raw)
	if err != nil {
		return parser.ParsedUsageEvent{}, false
	}

	usage := gjson.Get(line, "metadata.usage")
	input := max(int(usage.Get("input_tokens").Int()), 0)
	output := max(int(usage.Get("output_tokens").Int()), 0)
	cacheWrite := max(int(usage.Get("cache_creation_tokens").Int()), 0)
	cacheRead := max(int(usage.Get("cache_read_tokens").Int()), 0)

	ev := parser.ParsedUsageEvent{
		SessionID:                sessionID,
		MessageOrdinal:           &ordinal,
		Source:                   "llm-response",
		Model:                    model,
		InputTokens:              input,
		OutputTokens:             output,
		CacheCreationInputTokens: cacheWrite,
		CacheReadInputTokens:     cacheRead,
		Cost:                     &cost,
		CostStatus:               "exact",
		CostSource:               "gptme-provider-cost",
		OccurredAt:               parser.TimeString(ts.UTC(), sessionStart.UTC()),
		DedupKey:                 fmt.Sprintf("gptme:%s:message:%d", sessionID, ordinal),
	}
	return ev, true
}

// applyGptmeTokenUsage reads metadata.usage from an assistant message
// and populates the ParsedMessage token accounting fields.
// gptme uses the field names:
//
//	metadata.usage.input_tokens
//	metadata.usage.output_tokens
//	metadata.usage.cache_read_tokens       (→ cache_read_input_tokens)
//	metadata.usage.cache_creation_tokens   (→ cache_creation_input_tokens)
func applyGptmeTokenUsage(pm *parser.ParsedMessage, line string) {
	usage := gjson.Get(line, "metadata.usage")
	if !usage.Exists() {
		return
	}

	fInput := usage.Get("input_tokens")
	fOutput := usage.Get("output_tokens")
	fCacheRead := usage.Get("cache_read_tokens")
	fCacheWrite := usage.Get("cache_creation_tokens")

	if !fInput.Exists() && !fOutput.Exists() &&
		!fCacheRead.Exists() && !fCacheWrite.Exists() {
		return
	}

	input := int(fInput.Int())
	output := int(fOutput.Int())
	cacheRead := int(fCacheRead.Int())
	cacheWrite := int(fCacheWrite.Int())

	normalized := map[string]int{
		"input_tokens":                input,
		"output_tokens":               output,
		"cache_read_input_tokens":     cacheRead,
		"cache_creation_input_tokens": cacheWrite,
	}
	j, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	pm.TokenUsage = j
	pm.OutputTokens = output
	pm.HasOutputTokens = fOutput.Exists()
	pm.ContextTokens = input + cacheRead + cacheWrite
	pm.HasContextTokens = fInput.Exists() || fCacheRead.Exists() || fCacheWrite.Exists()
}

// gptmeProjectFromSessionName extracts a project name from a gptme
// session directory name. Names follow the pattern
// "YYYY-MM-DD-topic-words" or "YYYY-MM-DD-HHMMSS-topic-words".
// The leading date (and optional time) prefix is stripped.
func gptmeProjectFromSessionName(name string) string {
	parts := strings.SplitN(name, "-", 4)
	if len(parts) < 4 {
		return name
	}
	for _, p := range parts[:3] {
		if !gptmeAllDigits(p) {
			return name
		}
	}
	topic := parts[3]
	// Strip optional HHMMSS- segment from the topic part.
	sub := strings.SplitN(topic, "-", 2)
	if len(sub) == 2 && len(sub[0]) == 6 && gptmeAllDigits(sub[0]) {
		topic = sub[1]
	}
	return topic
}

func gptmeAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// gptmeModelID drops gptme's provider-routing suffix from a model id.
// gptme pins OpenRouter upstream hosts as "openrouter/z-ai/glm-5.3-flash@z-ai"
// (or a comma-separated host list after "@"). The suffix selects a host, not
// a model, and prevents the id from matching any pricing catalog key.
func gptmeModelID(model string) string {
	if at := strings.LastIndex(model, "@"); at > strings.LastIndex(model, "/") {
		return model[:at]
	}
	return model
}
