package pi

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/agentsview/internal/timeutil"
	"go.kenn.io/agentsview/internal/usagefacts"
)

var errNotPiSession = errors.New("not a pi session")

func parsePiLikeSession(
	ctx context.Context,
	path, project, machine string,
	agent parser.AgentType,
	idPrefix string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	read := PiHeaderLookup(func(p string) (string, bool) { return PiSessionHeader(ctx, p) })
	return parsePiLikeSessionContext(ctx, path, project, machine, agent, idPrefix, read, nil, nil, nil)
}

type piSidecarReader func(path string) ([]byte, bool)

func parsePiLikeSessionContext(
	ctx context.Context,
	path, project, machine string,
	agent parser.AgentType,
	idPrefix string,
	read PiHeaderLookup,
	resolve func(string) (string, bool),
	readSidecar piSidecarReader,
	roots []string,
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

	// --- Parse session header (first non-whitespace line) ---
	// Skip whitespace-only lines to stay consistent with
	// IsPiSessionFile in discovery.go which uses TrimSpace. OMP (Oh My Pi)
	// v16.3+ prefixes the header with a fixed-width rewritable
	// {"type":"title",...} slot line holding the current session title;
	// skip it too (matching IsPiSessionFile) and keep its title.
	headerLine, slotTitle, ok := piHeaderCandidate(lr.Next)
	if !ok {
		if err := lr.Err(); err != nil {
			return nil, nil, fmt.Errorf("reading pi %s: %w", path, err)
		}
		return nil, nil, fmt.Errorf(
			"%w: missing session header in %s", errNotPiSession, path,
		)
	}

	if !gjson.Valid(headerLine) {
		return nil, nil, fmt.Errorf(
			"%w: invalid JSON header in %s", errNotPiSession, path,
		)
	}

	if gjson.Get(headerLine, "type").Str != "session" {
		return nil, nil, fmt.Errorf(
			"%w: missing session header in %s", errNotPiSession, path,
		)
	}

	sessionID := gjson.Get(headerLine, "id").Str
	cwd := gjson.Get(headerLine, "cwd").Str
	headerTitle := gjson.Get(headerLine, "title").Str
	headerTimestamp := parser.ParseTimestamp(gjson.Get(headerLine, "timestamp").Str)

	// If project was not passed in, derive from cwd.
	if project == "" && cwd != "" {
		project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	}

	parentSessionID, isOMPSubagent, isPiSubagent, parentFound := resolvePiLineageWithSidecar(
		path, headerLine, agent, idPrefix, read, resolve, readSidecar, roots,
	)
	var omoTaskName string
	if agent == parser.AgentOMO {
		if stateDir, taskID, ok := omoDelegatedTaskInfo(path); ok {
			_, omoTaskName = readOMOTaskRecord(stateDir, taskID, readSidecar)
		}
	}
	// Parent header reads stop at cancellation and report no header, so a
	// lineage built after it is not trusted.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	fork := agent == parser.AgentPi && parentFound && !headerTimestamp.IsZero()
	inherited := func(ts time.Time) bool { return fork && !ts.IsZero() && ts.Before(headerTimestamp) }

	// V1 detection: if header has no id, we may need to derive from filename.
	isV1 := sessionID == ""

	// --- Main message loop ---
	var (
		messages         []parser.ParsedMessage
		firstMessage     string
		sessionName      string
		ordinal          int
		userCount        int
		currentModel     string
		currentEffort    string
		assistantByID    map[string]int
		toolUsage        []parser.ParsedUsageEvent
		primeBaseUsage   map[string]parser.PrimeTokenUsage
		primeCurrUsage   map[string]parser.PrimeTokenUsage
		primeAttrTargets map[string]struct{}
		primeAttrEntries []parser.PrimeAttributionEntry
	)
	assistantByID = make(map[string]int)
	primeBaseUsage = make(map[string]parser.PrimeTokenUsage)
	primeCurrUsage = make(map[string]parser.PrimeTokenUsage)
	primeAttrTargets = make(map[string]struct{})
	// Pi emits metadata rows that stay in the tree, so bridge them to the
	// nearest visible ancestor before assigning SourceParentUUID.
	visibleAncestorByID := map[string]string{}
	resolveVisibleAncestor := func(id string) string {
		if id == "" {
			return ""
		}
		return visibleAncestorByID[id]
	}

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}

		if !gjson.Valid(line) {
			continue
		}

		entryType := gjson.Get(line, "type").Str
		if entryType == "" {
			continue
		}
		entryID := gjson.Get(line, "id").Str
		parentID := gjson.Get(line, "parentId").Str

		// If any message entry has an id field, this is a V2 session.
		if isV1 && entryID != "" {
			isV1 = false
		}

		switch entryType {
		case "message":
			role := gjson.Get(line, "message.role").Str
			switch role {
			case "user", "bashExecution":
				parent := resolveVisibleAncestor(parentID)
				var rows []parser.ParsedMessage
				if role == "bashExecution" {
					if gjson.Get(line, "message.excludeFromContext").Bool() {
						if entryID != "" {
							visibleAncestorByID[entryID] = parent
						}
						continue
					}
					rows = parsePiBashExecution(line, ordinal, entryID, parent)
				} else {
					rows = parsePiUserMessages(line, ordinal, entryID, parent)
				}
				for _, row := range rows {
					if !row.IsSystem && row.SourceSubtype != parser.SourceSubtypeToolResult {
						if firstMessage == "" && row.Content != "" {
							firstMessage = parser.Truncate(
								strings.ReplaceAll(row.Content, "\n", " "),
								300,
							)
						}
						userCount++
					}
					messages = append(messages, row)
					ordinal++
				}
				if entryID != "" {
					// Later entries parent onto the last emitted row.
					visibleAncestorByID[entryID] = rows[len(rows)-1].SourceUUID
				}

			case "assistant":
				sourceParentUUID := resolveVisibleAncestor(parentID)
				msg := parsePiAssistantMessage(
					ctx, line, ordinal, currentModel, currentEffort,
					entryID, sourceParentUUID, cwd,
				)
				if msg == nil {
					continue
				}
				if msg.Model != "" {
					currentModel = msg.Model
				}
				messages = append(messages, *msg)
				if entryID != "" {
					assistantByID[entryID] = len(messages) - 1
					visibleAncestorByID[entryID] = entryID
					if agent == parser.AgentPrimeAgent {
						u := parser.ParsePrimeTokenUsageJSON(msg.TokenUsage)
						primeBaseUsage[entryID] = u
						primeCurrUsage[entryID] = u
					}
				}
				ordinal++

			case "toolResult":
				sourceParentUUID := resolveVisibleAncestor(parentID)
				msg := parsePiToolResultMessage(
					line, ordinal, entryID, sourceParentUUID,
				)
				if msg == nil {
					continue
				}
				messages = append(messages, *msg)
				if entryID != "" {
					visibleAncestorByID[entryID] = sourceParentUUID
				}
				ordinal++
				// A tool that calls a model itself, such as a subagent
				// extension, reports that usage on its result. A subagent
				// with a session file of its own counts there.
				if agent == parser.AgentPi && !gjson.Get(line, "message.details.results.#.sessionFile|0").Exists() {
					if usage, ok := parsePiUsage(
						line, gjson.Get(line, "message.usage"), currentModel,
						ordinal, entryID, sourceParentUUID,
					); ok && !inherited(usage.Timestamp) {
						toolUsage = append(toolUsage, piToolUsageTotal(usage))
					}
				}

			default:
				if entryID != "" {
					visibleAncestorByID[entryID] = resolveVisibleAncestor(
						parentID,
					)
				}
				// skip silently
			}

		case "model_change":
			if entryID != "" {
				visibleAncestorByID[entryID] = resolveVisibleAncestor(
					parentID,
				)
			}
			if id := gjson.Get(line, "modelId").Str; id != "" {
				currentModel = id
			}

		case "thinking_level_change":
			if entryID != "" {
				visibleAncestorByID[entryID] = resolveVisibleAncestor(
					parentID,
				)
			}
			if level := gjson.Get(line, "thinkingLevel").Str; level != "" {
				currentEffort = level
			}

		case "compaction":
			sourceParentUUID := resolveVisibleAncestor(parentID)
			msg := parser.ParsePiCompactionMessage(
				line, ordinal, entryID, sourceParentUUID,
			)
			if msg == nil {
				continue
			}
			if usage := gjson.Get(line, "usage"); usage.IsObject() {
				msg.Model = currentModel
				applyPiUsage(msg, usage)
				// A split compaction sums two requests, so its input is not
				// the size of any context.
				msg.ContextTokens, msg.HasContextTokens = 0, false
			}
			messages = append(messages, *msg)
			if entryID != "" {
				visibleAncestorByID[entryID] = entryID
			}
			ordinal++

		case "branch_summary":
			sourceParentUUID := resolveVisibleAncestor(parentID)
			if entryID != "" {
				visibleAncestorByID[entryID] = sourceParentUUID
			}
			if msg, ok := parsePiUsage(
				line, gjson.Get(line, "usage"), currentModel,
				ordinal, entryID, sourceParentUUID,
			); ok {
				messages = append(messages, msg)
				ordinal++
			}

		case "usage":
			// Model requests outside the conversation, such as cache
			// warming. Pi hides them from the tree but counts their usage.
			sourceParentUUID := resolveVisibleAncestor(parentID)
			if entryID != "" {
				visibleAncestorByID[entryID] = sourceParentUUID
			}
			msg, ok := parsePiUsage(
				line, gjson.Get(line, "usage"), gjson.Get(line, "model").Str,
				ordinal, entryID, sourceParentUUID,
			)
			if !ok {
				continue
			}
			messages = append(messages, msg)
			ordinal++

		case "session_info":
			if entryID != "" {
				visibleAncestorByID[entryID] = resolveVisibleAncestor(
					parentID,
				)
			}
			if name := gjson.Get(line, "name"); name.Exists() {
				sessionName = name.Str
			}

		case "child_usage_attributed":
			if entryID != "" {
				visibleAncestorByID[entryID] = resolveVisibleAncestor(
					parentID,
				)
			}
			if agent != parser.AgentPrimeAgent {
				continue
			}
			targetID := gjson.Get(line, "targetId").Str
			aggResult := gjson.Get(line, "aggregateUsage")
			if index, ok := assistantByID[targetID]; ok &&
				index >= 0 && index < len(messages) &&
				piUsageHasFields(aggResult) {
				applyPiUsage(&messages[index], aggResult)
				agg := primeTokenUsageFromGJSON(aggResult)
				childUsageRes := gjson.Get(line, "childUsage")
				explicit := piUsageHasFields(childUsageRes)
				var entryUsage parser.PrimeTokenUsage
				if explicit {
					entryUsage = primeTokenUsageFromGJSON(childUsageRes)
				} else {
					entryUsage = agg.SubClamped(primeCurrUsage[targetID])
				}
				primeCurrUsage[targetID] = agg
				primeAttrTargets[targetID] = struct{}{}
				primeAttrEntries = append(primeAttrEntries, parser.PrimeAttributionEntry{
					Usage:              entryUsage,
					Timestamp:          piTimestamp(line),
					ExplicitChildUsage: explicit,
					TargetID:           targetID,
				})
			}

		default:
			if entryID != "" {
				visibleAncestorByID[entryID] = resolveVisibleAncestor(
					parentID,
				)
			}
			// skip silently (entry types with no visible content)
		}
	}

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading pi %s: %w", path, err)
	}

	// Pi checks entry IDs only within a session. A fork copies the ID and
	// timestamp together. Scope the visible tree after resolving metadata
	// and child usage, both of which refer to the original entry IDs.
	if agent == parser.AgentPi {
		clear(visibleAncestorByID)
		for i := range messages {
			m := &messages[i]
			if inherited(m.Timestamp) {
				m.MarkInherited()
			}
			if parent, ok := visibleAncestorByID[m.SourceParentUUID]; ok {
				m.SourceParentUUID = parent
			}
			if id := m.SourceUUID; id != "" {
				m.SourceUUID = id + "@" + timeutil.Format(m.Timestamp)
				visibleAncestorByID[id] = m.SourceUUID
			}
		}
	}

	// Session name precedence: the OMP title slot is rewritten in place
	// and always holds the current title, so it outranks session_info
	// renames; the header title is the initial auto-generated fallback.
	if slotTitle != "" {
		sessionName = slotTitle
	} else if sessionName == "" {
		sessionName = headerTitle
	}

	// OMP subagent transcripts have an empty title slot and header title; the
	// meaningful label is the agent name, which is the transcript's filename.
	if isOMPSubagent && sessionName == "" {
		sessionName = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if agent == parser.AgentOMO && sessionName == "" && omoTaskName != "" {
		sessionName = omoTaskName
	}

	// V1 fallback: derive session ID from filename.
	if isV1 || sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}

	// Compute StartedAt and EndedAt from message timestamps.
	startedAt := headerTimestamp
	if fork {
		startedAt = time.Time{}
	}
	var endedAt time.Time
	for _, m := range messages {
		if m.SourceType == parser.SourceTypeInherited || m.Timestamp.IsZero() {
			continue
		}
		if startedAt.IsZero() || m.Timestamp.Before(startedAt) {
			startedAt = m.Timestamp
		}
		if endedAt.IsZero() || m.Timestamp.After(endedAt) {
			endedAt = m.Timestamp
		}
	}

	if fork && startedAt.IsZero() {
		startedAt, endedAt = headerTimestamp, headerTimestamp
	}
	sess := &parser.ParsedSession{
		MalformedLines:   lr.SkippedLines(),
		ID:               idPrefix + sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            agent,
		ParentSessionID:  parentSessionID,
		Cwd:              cwd,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	// A persisted parent means the transcript was branched from another
	// session (/fork, /clone), not spawned as a subagent. A subagent child
	// found in a pi-subagents run directory still overrides this below.
	if (agent == parser.AgentPrimeAgent || agent == parser.AgentPi || agent == parser.AgentOMO ||
		agent == parser.AgentStepCode) && parentSessionID != "" {
		sess.RelationshipType = parser.RelFork
	}
	if isOMPSubagent || isPiSubagent || (agent == parser.AgentStepCode && isStepCodeChildSessionID(sessionID)) {
		sess.RelationshipType = parser.RelSubagent
	}

	// Older Prime Agent builds already rolled child token usage into the
	// parent transcript via child_usage_attributed entries. Record the applied
	// attribution budget on parent sessions, and when parsing a child session
	// suppress only the messages whose usage the parent demonstrably includes
	// so sibling subagents interrupted before attribution keep their tokens.
	// When the parent file is missing from disk, mark the candidate so archive
	// history reconciliation can preserve previously established attribution
	// or reconcile against a pruned archived parent.
	if agent == parser.AgentPrimeAgent {
		var totalDelta parser.PrimeTokenUsage
		for targetID := range primeAttrTargets {
			totalDelta = totalDelta.Add(primeCurrUsage[targetID].SubClamped(primeBaseUsage[targetID]))
		}
		if len(primeAttrEntries) > 0 && totalDelta.NonZero() {
			attr := parser.PrimeParentAttribution{
				Entries:      primeAttrEntries,
				TotalDelta:   totalDelta,
				DiskSiblings: collectPrimeParentDiskChildSummaries(ctx, path, sessionID, idPrefix, roots, readSidecar),
			}
			sess.PrimeAttribution = &attr
			sess.SourceVersion = parser.FormatPrimeParentAttributionSourceVersion(attr)
		}
		if artifactsDir, parentRawID, ok := primeAgentArtifactParentForRoots(path, roots); ok {
			state, attr := primeParentAttributionInfo(ctx, artifactsDir, parentRawID, roots, resolve, readSidecar)
			switch state {
			case primeAttributionConfirmed:
				summaries := collectPrimeSiblingChildSummaries(
					ctx, artifactsDir, parentRawID, path, sess.ID, idPrefix, messages, roots, readSidecar,
				)
				attrCopy := attr
				sess.PrimeChildParentAttr = &attrCopy
				if len(summaries) > 1 {
					sess.PrimeChildSiblings = summaries[1:]
				}
				matched := parser.MatchPrimeChildAttributions(attr, summaries)
				matchedOrdinals := matched[sess.ID]
				if matchedOrdinals == nil {
					matchedOrdinals = matched[filepath.Clean(path)]
				}
				var suppressedOrdinals []int
				var suppressedUsage parser.PrimeTokenUsage
				suppressedPerOrd := make(map[int]parser.PrimeTokenUsage)
				for i := range messages {
					u := parser.ParsePrimeTokenUsageJSON(messages[i].TokenUsage)
					if !u.NonZero() {
						continue
					}
					if matchedOrdinals[messages[i].Ordinal] {
						sess.PrimeChildOriginalUsage = append(sess.PrimeChildOriginalUsage, parser.PrimeChildOriginalMessageUsage{
							Ordinal:          messages[i].Ordinal,
							TokenUsage:       slices.Clone(messages[i].TokenUsage),
							OutputTokens:     messages[i].OutputTokens,
							HasOutputTokens:  messages[i].HasOutputTokens,
							ContextTokens:    messages[i].ContextTokens,
							HasContextTokens: messages[i].HasContextTokens,
						})
						suppressedOrdinals = append(suppressedOrdinals, messages[i].Ordinal)
						suppressedUsage = suppressedUsage.Add(u)
						suppressedPerOrd[messages[i].Ordinal] = u
						messages[i].TokenUsage = nil
						messages[i].OutputTokens = 0
						messages[i].HasOutputTokens = false
						messages[i].ContextTokens = 0
						messages[i].HasContextTokens = false
					}
				}
				if len(suppressedOrdinals) > 0 {
					sess.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(suppressedOrdinals, suppressedUsage, suppressedPerOrd)
				}
			case primeAttributionMissing:
				sess.SourceVersion = "prime-parent-missing"
			case primeAttributionUnattributed:
				// Parent exists with messages and no applied attribution; keep child usage.
			}
		}
	}

	parser.AccumulateMessageTokenUsage(sess, messages)
	for i := range toolUsage {
		toolUsage[i].SessionID = sess.ID
		sess.TotalOutputTokens += toolUsage[i].OutputTokens
		sess.HasTotalOutputTokens = true
	}
	sess.UsageEvents = toolUsage

	return sess, messages, nil
}

// piToolUsageTotal turns the usage of a tool result into a session total. A tool
// returns the combined usage of all its model calls, so the price for one long
// prompt and the token limit of one request do not apply.
func piToolUsageTotal(usage parser.ParsedMessage) parser.ParsedUsageEvent {
	tokens := usagefacts.ParseUncappedTokenUsage(string(usage.TokenUsage))
	event := parser.ParsedUsageEvent{
		Source:                   "session",
		Model:                    usage.Model,
		InputTokens:              int(tokens.InputTokens),
		OutputTokens:             int(tokens.OutputTokens),
		CacheReadInputTokens:     int(tokens.CacheReadTokens),
		CacheCreationInputTokens: int(tokens.CacheCreationTokens),
		OccurredAt:               parser.TimeString(usage.Timestamp, time.Time{}),
		DedupKey:                 fmt.Sprintf("pi:tool:%s:%d", usage.SourceUUID, usage.Ordinal),
	}
	if cost, ok := usage.RecordedCost(); ok {
		event.Cost, event.CostStatus, event.CostSource = &cost, usagefacts.CostStatusRecorded, "pi-tool"
	}
	return event
}

// isStepCodeChildSessionID reports whether a StepCode header ID belongs to a
// spawned subagent or workflow agent. StepCode writes those children beside
// the parent with no parentSession, so the ID prefix is the only marker.
func isStepCodeChildSessionID(id string) bool {
	return strings.HasPrefix(id, "subagent-") || strings.HasPrefix(id, "workflow-")
}

// primeParentID resolves a Pi-family parentSession reference. Absolute fallback
// is allowed for local parsing and successful alias resolution, and never
// probes the child itself.
func (read PiHeaderLookup) primeParentID(
	childPath, persistedPath string,
	allowAbsoluteFallback bool,
) (string, bool) {
	base := parser.PiPersistedPathBase(persistedPath)
	localSibling := filepath.Join(filepath.Dir(childPath), base)
	var found bool
	// pi-subagents names every child session.jsonl, so a nested child's parent
	// basename can match the child's own file. A session is never its own parent.
	if filepath.Clean(localSibling) != filepath.Clean(childPath) {
		headerID, ok := read.id(localSibling)
		found = ok
		if headerID != "" {
			return headerID, ok
		}
	}
	if allowAbsoluteFallback && filepath.IsAbs(persistedPath) &&
		filepath.Clean(persistedPath) != filepath.Clean(localSibling) &&
		filepath.Clean(persistedPath) != filepath.Clean(childPath) {
		headerID, ok := read.id(persistedPath)
		found = found || ok
		if headerID != "" {
			return headerID, ok
		}
	}
	return strings.TrimSuffix(base, filepath.Ext(base)), found
}

// piSkillExpansionRE matches the user message Pi builds when it expands
// a "/skill:NAME args" command. It mirrors Pi's own parser: group 1 is
// the skill name, group 2 the skill file location, group 3 the skill
// content (including the "References are relative to" line), and group
// 4 the optional user message that followed the command.
var piSkillExpansionRE = regexp.MustCompile(
	`^<skill name="([^"]+)" location="([^"]+)">\n` +
		`((?s:.*?))\n</skill>(?:\n\n((?s:.+)))?$`,
)

// piUserText returns the text of a user message entry. Array content
// joins its non-empty text blocks with newlines.
func piUserText(line string) (string, int) {
	content := gjson.Get(line, "message.content")
	if content.Type == gjson.String {
		return content.Str, 0
	}
	if !content.IsArray() {
		return "", 0
	}
	var images int
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").Str == "image" {
			images++
		}
		if block.Get("type").Str == "text" {
			if t := block.Get("text").Str; t != "" {
				parts = append(parts, t)
			}
		}
		return true
	})
	return strings.Join(parts, "\n"), images
}

func parsePiBashExecution(line string, ordinal int, id, parent string) []parser.ParsedMessage {
	msg := gjson.Get(line, "message")
	commandID := ""
	if id != "" {
		commandID = id + ":command"
	}
	command := "!" + msg.Get("command").Str
	output := msg.Get("output").Str
	if output == "" {
		output = "(no output)"
	}
	text := piFencedBlock("", output)
	if msg.Get("cancelled").Bool() {
		text += "\n(command cancelled)"
	} else if code := msg.Get("exitCode"); code.Type == gjson.Number {
		text += fmt.Sprintf("\nCommand exited with code %d", code.Int())
	}
	if msg.Get("truncated").Bool() {
		if path := msg.Get("fullOutputPath").Str; path != "" {
			text += "\n[Output truncated. Full output: " + path + "]"
		} else if reason := msg.Get("fullOutputError").Str; reason != "" {
			text += "\n[Output truncated. Could not save the full output: " + reason + "]"
		} else {
			text += "\n[Output truncated]"
		}
	}
	input := newPiUserMessage(line, ordinal, piFencedBlock("shell", command), commandID, parent)
	result := newPiUserMessage(line, ordinal+1, text, id, commandID)
	input.Role = parser.RoleTool
	input.SourceSubtype = parser.SourceSubtypeToolResult
	result.SourceSubtype = parser.SourceSubtypeToolResult
	return []parser.ParsedMessage{input, result}
}

// piFencedBlock keeps body literal in the transcript, whatever it holds.
func piFencedBlock(lang, body string) string {
	fence := parser.CodeFenceFor(body)
	return fence + lang + "\n" + body + "\n" + fence
}

// parsePiUserMessages parses a message entry with role="user" into the
// rows it produces. A skill expansion yields a skill_invocation system
// row followed by a user row holding the text the user typed: the
// command arguments, or "/skill:NAME" when there were none. Any other
// message yields a single user row.
func parsePiUserMessages(
	line string, ordinal int, sourceUUID, sourceParentUUID string,
) []parser.ParsedMessage {
	text, images := piUserText(line)
	withImages := func(prompt string) string {
		if images == 0 {
			return prompt
		}
		markers := strings.Repeat("\n"+parser.ImageMarker, images)
		if prompt == "" {
			return markers[1:]
		}
		return prompt + markers
	}
	m := piSkillExpansionRE.FindStringSubmatch(text)
	if m == nil {
		return []parser.ParsedMessage{
			newPiUserMessage(
				line, ordinal, withImages(text), sourceUUID, sourceParentUUID,
			),
		}
	}

	skillName := m[1]
	userText := strings.TrimSpace(m[4])
	if userText == "" {
		userText = "/skill:" + skillName
	}
	skillUUID := ""
	if sourceUUID != "" {
		skillUUID = sourceUUID + ":skill"
	}
	prompt := newPiUserMessage(line, ordinal+1, withImages(userText), sourceUUID, skillUUID)
	prompt.DirectSkills = []parser.SkillInvocation{{SkillName: skillName}}
	skillContent := "[Skill: " + skillName + "]\n" + m[3] + "\n[/Skill]"
	return []parser.ParsedMessage{
		{
			Ordinal:          ordinal,
			Role:             parser.RoleUser,
			Content:          skillContent,
			Timestamp:        piTimestamp(line),
			IsSystem:         true,
			ContentLength:    len(skillContent),
			SourceType:       "system",
			SourceSubtype:    "skill_invocation",
			SourceUUID:       skillUUID,
			SourceParentUUID: sourceParentUUID,
		},
		prompt,
	}
}

func newPiUserMessage(
	line string, ordinal int, text, sourceUUID, sourceParentUUID string,
) parser.ParsedMessage {
	return parser.ParsedMessage{
		Ordinal:          ordinal,
		Role:             parser.RoleUser,
		SourceType:       "user",
		SourceUUID:       sourceUUID,
		SourceParentUUID: sourceParentUUID,
		Content:          text,
		Timestamp:        piTimestamp(line),
		ContentLength:    len(text),
	}
}

// parsePiAssistantMessage parses a message entry with role="assistant".
// Returns nil if the entry is malformed. fallbackModel is the most
// recent model id seen (from a prior assistant message or
// model_change entry), used when this message has no inline model.
// fallbackEffort is the most recent thinking_level_change value, used
// when this message has no inline thinkingLevel.
func parsePiAssistantMessage(
	ctx context.Context,
	line string, ordinal int, fallbackModel, fallbackEffort, sourceUUID,
	sourceParentUUID, sessionCwd string,
) *parser.ParsedMessage {
	var (
		parts         []string
		dialogue      []string
		thinkingParts []string
		toolCalls     []parser.ParsedToolCall
		hasThinking   bool
		hasToolUse    bool
	)

	if gjson.Get(line, "message.stopReason").Str == "error" {
		apiError := "API Error: " + gjson.Get(line, "message.errorMessage").Str
		parts = append(parts, apiError)
		dialogue = append(dialogue, apiError)
	}

	msgContent := gjson.Get(line, "message.content")
	if msgContent.Type == gjson.String {
		// Plain string content (back-compat format variation).
		parts = append(parts, msgContent.Str)
		dialogue = append(dialogue, msgContent.Str)
	} else {
		msgContent.ForEach(func(_, block gjson.Result) bool {
			switch block.Get("type").Str {
			case "text":
				if t := block.Get("text").Str; t != "" {
					parts = append(parts, t)
					dialogue = append(dialogue, t)
				}
			case "thinking":
				// Set hasThinking regardless of whether the thinking
				// field is empty -- redacted thinking blocks have an
				// empty field but the block type presence is sufficient
				// to mark the message.
				hasThinking = true
				if thinking := block.Get("thinking").Str; thinking != "" {
					thinkingParts = append(thinkingParts, thinking)
					parts = append(parts, "[Thinking]\n"+thinking+"\n[/Thinking]")
				}
			case "toolCall":
				hasToolUse = true
				id := block.Get("id").Str
				name := block.Get("name").Str
				argsRaw := block.Get("arguments").Raw
				// Normalize Pi's agent__intent / _i field to
				// "description" so the frontend can use a single
				// params.description check across all agents.
				argsRaw = normalizePiIntent(argsRaw)
				rendering := formatPiToolUse(name, argsRaw)
				toolCalls = append(toolCalls, parser.ParsedToolCall{
					ToolUseID: id,
					ToolName:  name,
					Category:  parser.NormalizeToolCategory(name),
					InputJSON: argsRaw,
					SkillName: inferPiSkillName(
						ctx, name, argsRaw, sessionCwd,
					),
					Rendering: rendering,
				})
				parts = append(parts, rendering)
			}
			return true
		})
	}

	content := strings.Join(parts, "\n")
	ts := piTimestamp(line)

	pm := &parser.ParsedMessage{
		Ordinal:          ordinal,
		Role:             parser.RoleAssistant,
		SourceType:       "assistant",
		SourceUUID:       sourceUUID,
		SourceParentUUID: sourceParentUUID,
		Content:          content,
		DialogueText:     new(strings.Join(dialogue, "\n")),
		ThinkingText:     strings.Join(thinkingParts, "\n\n"),
		Timestamp:        ts,
		HasThinking:      hasThinking,
		HasToolUse:       hasToolUse,
		ContentLength:    len(content),
		ToolCalls:        toolCalls,
	}
	applyPiTokenUsage(pm, line, fallbackModel)
	applyPiReasoningEffort(pm, line, fallbackEffort)
	return pm
}

// inferPiSkillName attributes a Pi tool call to a skill when the call
// is a skill load. Pi has no dedicated skill tool: a native skill load
// is emitted as an ordinary `read` tool call whose path argument points
// at the skill's SKILL.md (Pi resolves skills from many roots:
// ~/.pi/agent/skills, project .pi/skills, .agents/skills, package
// skills/, --skill <path>), or, in newer OMP builds, at a
// skill://<name> URI in that read path. Without attribution these calls
// inflate the Read tool count and leave the Skills dimension empty.
// Relative SKILL.md paths resolve against the session working directory
// (sessionCwd).
func inferPiSkillName(ctx context.Context, toolName, inputJSON, sessionCwd string) string {
	if parser.IsCursorSkillReadTool(toolName) {
		// Pi's read input carries no cwd/workdir key, so
		// InferSkillNameFromJSONPaths can't resolve relative SKILL.md
		// paths; try the path keys directly against the session working
		// directory first, mirroring the OpenCode parser.
		for _, key := range []string{"path", "file_path"} {
			fp := gjson.Get(inputJSON, key).Str
			if skill, ok := piSkillURISkillName(fp); ok {
				return skill
			}
			if fp != "" && sessionCwd != "" {
				if name := parser.SkillNameFromPath(ctx, fp, sessionCwd); name != "" {
					return name
				}
			}
		}
		return parser.InferSkillNameFromJSONPaths(ctx, inputJSON)
	}
	return parser.InferCodexSkillNameWithBase(ctx, toolName, inputJSON, sessionCwd)
}

// piSkillURISkillName extracts the decoded skill name from the
// skill://<name> URI used as a Pi-family read path. ok is false when
// path is not a valid skill URI, leaving attribution to the SKILL.md
// path heuristic.
func piSkillURISkillName(path string) (string, bool) {
	path = strings.TrimSpace(path)
	if !strings.HasPrefix(path, "skill://") {
		return "", false
	}
	rest := path[len("skill://"):]
	if end := strings.IndexAny(rest, "/?# \t\n\r"); end >= 0 {
		rest = rest[:end]
	}
	if rest == "" {
		return "", false
	}
	name, err := url.PathUnescape(rest)
	if err != nil || name == "" {
		return "", false
	}
	return name, true
}

// applyPiTokenUsage extracts the assistant message's model and
// per-message token counts from a Pi JSONL line. Pi records
// usage as a flat object under message.usage with provider-
// agnostic input/output keys plus optional cache breakdowns.
// Cache fields are read from both the nested cache.{read,write}
// shape (OpenCode-style) and the flat cacheRead/cacheCreation/cacheWrite
// shapes used across Pi-family producers.
//
// Coverage semantics match the claude parser contract: a field
// present at zero is preserved as "known zero" and sets its
// coverage flag, while a usage object with no recognized
// fields (empty `{}` or a foreign schema) leaves TokenUsage
// empty so the usage query filter skips the row.
func applyPiTokenUsage(
	pm *parser.ParsedMessage, line, fallbackModel string,
) {
	if model := gjson.Get(line, "message.model").Str; model != "" {
		pm.Model = model
	} else if fallbackModel != "" {
		pm.Model = fallbackModel
	}

	usage := gjson.Get(line, "message.usage")
	applyPiUsage(pm, usage)
}

// applyPiReasoningEffort records the thinking level Pi requested for an
// assistant response. Newer Pi versions write it on the message as
// thinkingLevel; older ones only append thinking_level_change entries, so
// the most recent entry value fills in. The value is stored as Pi wrote it.
func applyPiReasoningEffort(pm *parser.ParsedMessage, line, fallback string) {
	if level := gjson.Get(line, "message.thinkingLevel").Str; level != "" {
		pm.ReasoningEffort = level
	} else {
		pm.ReasoningEffort = fallback
	}
}

func applyPiUsage(pm *parser.ParsedMessage, usage gjson.Result) {
	if !usage.Exists() {
		return
	}

	inputField := usage.Get("input")
	outputField := usage.Get("output")
	cacheReadField := usage.Get("cache.read")
	if !cacheReadField.Exists() {
		cacheReadField = usage.Get("cacheRead")
	}
	cacheWriteField := usage.Get("cache.write")
	if !cacheWriteField.Exists() {
		cacheWriteField = usage.Get("cacheCreation")
	}
	if !cacheWriteField.Exists() {
		cacheWriteField = usage.Get("cacheWrite")
	}

	if !inputField.Exists() && !outputField.Exists() &&
		!cacheReadField.Exists() && !cacheWriteField.Exists() {
		return
	}

	input := int(inputField.Int())
	output := int(outputField.Int())
	cacheRead := int(cacheReadField.Int())
	cacheCreate := int(cacheWriteField.Int())

	normalized := map[string]int{
		"input_tokens":                input,
		"output_tokens":               output,
		"cache_read_input_tokens":     cacheRead,
		"cache_creation_input_tokens": cacheCreate,
	}
	j, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	pm.TokenUsage = j
	pm.OutputTokens = output
	pm.HasOutputTokens = outputField.Exists()
	pm.ContextTokens = input + cacheRead + cacheCreate
	pm.HasContextTokens = inputField.Exists() ||
		cacheReadField.Exists() || cacheWriteField.Exists()
	// Pi computes usage.cost.total from its model registry; custom models
	// have zero rates and record $0.
	if cost, ok := parser.RecordedCostDollars(usage.Get("cost.total")); ok {
		pm.SetRecordedCost(cost)
	}
}

// parsePiToolResultMessage parses a message entry with role="toolResult".
// Returns nil if the entry is malformed.
func parsePiToolResultMessage(
	line string, ordinal int, sourceUUID, sourceParentUUID string,
) *parser.ParsedMessage {
	toolUseID := gjson.Get(line, "message.toolCallId").Str
	content := gjson.Get(line, "message.content")
	contentLen := parser.ToolResultContentLength(content)

	// Only an explicit outcome overrides content-based failure detection.
	var source, status string
	if isError := gjson.Get(line, "message.isError"); isError.IsBool() {
		source = "tool_result"
		status = "completed"
		if isError.Bool() {
			status = "errored"
		}
	}

	ts := piTimestamp(line)

	return &parser.ParsedMessage{
		Ordinal:          ordinal,
		Role:             parser.RoleUser,
		SourceType:       "toolResult",
		SourceUUID:       sourceUUID,
		SourceParentUUID: sourceParentUUID,
		Timestamp:        ts,
		ToolResults: []parser.ParsedToolResult{
			{
				ToolUseID:     toolUseID,
				Source:        source,
				Status:        status,
				ContentLength: contentLen,
				ContentRaw:    content.Raw,
			},
		},
	}
}

// parsePiUsage returns the hidden usage row for a model request that is not an
// assistant message, such as a cache warm, a branch summary, or a request made
// by a tool. Only usage entries name their model.
func parsePiUsage(
	line string, usage gjson.Result, model string,
	ordinal int, sourceUUID, sourceParentUUID string,
) (parser.ParsedMessage, bool) {
	pm := parser.ParsedMessage{
		Ordinal:          ordinal,
		SourceUUID:       sourceUUID,
		SourceParentUUID: sourceParentUUID,
		Timestamp:        piTimestamp(line),
		Model:            model,
	}
	applyPiUsage(&pm, usage)
	return parser.UsageOnlyMessage(pm)
}

// formatPiToolUse constructs a synthetic block with "input" mapped from
// Pi's "arguments" field and delegates to FormatToolUse. This avoids
// duplicating the tool-name switch logic.
func formatPiToolUse(name, argsRaw string) string {
	// Build {"name":"<name>","input":<args>} so FormatToolUse can
	// read input.* paths as usual.
	var sb strings.Builder
	sb.WriteString(`{"name":`)
	sb.WriteString(stringutil.QuoteJSON(name))
	sb.WriteString(`,"input":`)
	if argsRaw == "" {
		sb.WriteString("{}")
	} else {
		sb.WriteString(argsRaw)
	}
	sb.WriteByte('}')
	return parser.FormatToolUse(gjson.Parse(sb.String()))
}

// normalizePiIntent rewrites Pi's agent__intent or _i argument field to
// "description" so the frontend can use a uniform params.description check
// across all agents. Returns the original JSON unchanged if neither field
// is present or if "description" already exists.
func normalizePiIntent(argsRaw string) string {
	if argsRaw == "" {
		return argsRaw
	}
	// Don't overwrite an existing description field.
	if gjson.Get(argsRaw, "description").Exists() {
		return argsRaw
	}
	intent := gjson.Get(argsRaw, "agent__intent")
	if !intent.Exists() {
		intent = gjson.Get(argsRaw, "_i")
	}
	if !intent.Exists() {
		return argsRaw
	}
	// Unmarshal into a map, rename the intent key to "description",
	// and re-marshal to produce valid JSON with proper escaping.
	var m map[string]jsontext.Value
	if err := json.Unmarshal([]byte(argsRaw), &m); err != nil {
		return argsRaw
	}
	if v, ok := m["agent__intent"]; ok {
		m["description"] = v
	} else if v, ok := m["_i"]; ok {
		m["description"] = v
	} else {
		return argsRaw
	}
	delete(m, "agent__intent")
	delete(m, "_i")
	out, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return argsRaw
	}
	return string(out)
}

// piTimestamp extracts the timestamp for a pi JSONL entry.
// Tries the top-level "timestamp" field first (ISO 8601), then
// falls back to "message.timestamp" as Unix milliseconds.
func piTimestamp(line string) time.Time {
	if ts := parser.ParseTimestamp(gjson.Get(line, "timestamp").Str); !ts.IsZero() {
		return ts
	}
	if ms := gjson.Get(line, "message.timestamp").Int(); ms != 0 {
		return time.UnixMilli(ms).UTC()
	}
	return time.Time{}
}

// piOMPPathReference reports whether an OMP parentSession names a transcript
// path rather than a raw session ID.
func piOMPPathReference(reference string) bool {
	return strings.ContainsAny(reference, `/\`) || strings.HasSuffix(reference, ".jsonl")
}

// ompParentID preserves raw parent IDs and resolves path references through
// transcript headers. A stale path can use a matching local structural parent
// or sibling, but must not borrow an unrelated directory parent.
func (read PiHeaderLookup) ompParentID(
	childPath, parentReference, childID, structuralParentID string,
) string {
	if !piOMPPathReference(parentReference) {
		return parentReference
	}
	if childID == "" {
		childID = strings.TrimSuffix(filepath.Base(childPath), ".jsonl")
	}

	parentPath := filepath.FromSlash(strings.ReplaceAll(parentReference, `\`, "/"))
	if !filepath.IsAbs(parentPath) {
		parentPath = filepath.Join(filepath.Dir(childPath), parentPath)
	}
	cleanParentPath := filepath.Clean(parentPath)
	structuralParentPath := filepath.Clean(filepath.Dir(childPath) + ".jsonl")
	if cleanParentPath != structuralParentPath {
		if parentID := read.TranscriptID(parentPath, true); parentID != "" && parentID != childID {
			return parentID
		}
	}

	base := parser.PiPersistedPathBase(parentReference)
	if structuralParentID != "" && structuralParentID != childID && base == filepath.Base(structuralParentPath) {
		return structuralParentID
	}
	localSibling := filepath.Join(filepath.Dir(childPath), base)
	if filepath.Clean(localSibling) != cleanParentPath && filepath.Clean(localSibling) != structuralParentPath {
		if parentID := read.TranscriptID(localSibling, true); parentID != "" && parentID != childID {
			return parentID
		}
	}
	return ""
}

// subagentParentID returns the parent Pi session's stored raw ID for a
// pi-subagents child at <parent>/<runId>/run-N/session.jsonl, or "" when
// childPath does not have that shape or no Pi transcript sits at
// <parent>.jsonl. A delegated child's own children resolve to that child,
// because the extension nests them below its session.jsonl stem.
func (read PiHeaderLookup) subagentParentID(childPath string) string {
	if !isPiSubagentPath(childPath) {
		return ""
	}
	return read.TranscriptID(piSubagentParentPath(childPath), false)
}

func isPiSubagentPath(childPath string) bool {
	return filepath.Base(childPath) == "session.jsonl" &&
		isPiSubagentRunDir(filepath.Base(filepath.Dir(childPath)))
}

func piSubagentParentPath(childPath string) string {
	runDir := filepath.Dir(childPath)
	return filepath.Dir(filepath.Dir(runDir)) + ".jsonl"
}

// isPiSubagentRunDir reports whether name is a pi-subagents attempt directory
// (run-0, run-1, ...).
func isPiSubagentRunDir(name string) bool {
	n, ok := strings.CutPrefix(name, "run-")
	if !ok || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// piSessionHeaderID reads path's session header id, skipping a leading OMP
// title slot line. The boolean reports whether the file has a valid pi session
// header. os.Open intentionally follows symlinks to supported transcripts.
func piSessionHeaderID(ctx context.Context, path string) (string, bool) {
	header, ok := PiSessionHeader(ctx, path)
	return gjson.Get(header, "id").Str, ok
}

// PiSessionHeader stops reading once ctx is canceled and then reports no
// header; callers check ctx before trusting a lineage built from it.
func PiSessionHeader(ctx context.Context, path string) (string, bool) {
	header, ok, _ := readPiSessionHeader(ctx, path)
	return header, ok
}

func readPiSessionHeader(ctx context.Context, path string) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	return scanPiSessionHeaderStrict(ctxio.Reader{Context: ctx, Reader: f})
}

// scanPiSessionHeader skips oversized records so hosted capture of a primary
// still finds a valid header after one, matching the shared session parser.
// Parent identity lookups use scanPiSessionHeaderStrict instead.
func scanPiSessionHeader(reader io.Reader) (string, bool, error) {
	lr := parser.NewLineReader(reader, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	header, ok := selectPiSessionHeader(lr.Next)
	return header, ok, lr.Err()
}

// scanPiSessionHeaderStrict keeps the local parser's historical behavior: an
// oversized record ends the scan, so the parent falls back to its filename.
func scanPiSessionHeaderStrict(reader io.Reader) (string, bool, error) {
	s := bufio.NewScanner(reader)
	s.Buffer(make([]byte, 0, parser.InitialScanBufSize), parser.MaxLineSize)
	header, ok := selectPiSessionHeader(func() (string, bool) {
		if !s.Scan() || parser.NestsTooDeep(s.Bytes()) {
			return "", false
		}
		return s.Text(), true
	})
	return header, ok, s.Err()
}

// piHeaderCandidate returns the first line that is neither blank nor an OMP
// title slot, and the last slot's title.
func piHeaderCandidate(next func() (string, bool)) (string, string, bool) {
	title := ""
	for {
		line, ok := next()
		if !ok {
			return "", title, false
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if gjson.Get(line, "type").Str != "title" {
			return line, title, true
		}
		title = gjson.Get(line, "title").Str
	}
}

func selectPiSessionHeader(next func() (string, bool)) (string, bool) {
	line, _, ok := piHeaderCandidate(next)
	if !ok || gjson.Get(line, "type").Str != "session" {
		return "", false
	}
	return strings.TrimSpace(line), true
}

// resolvePiLineage shares the exact parent lookup order between parsing and
// raw capture.
func resolvePiLineage(
	path, headerLine string,
	agent parser.AgentType,
	idPrefix string,
	read PiHeaderLookup,
	resolve func(string) (string, bool),
) (string, bool, bool, bool) {
	return resolvePiLineageWithSidecar(path, headerLine, agent, idPrefix, read, resolve, nil, nil)
}

func resolvePiLineageWithSidecar(
	path, headerLine string,
	agent parser.AgentType,
	idPrefix string,
	read PiHeaderLookup,
	resolve func(string) (string, bool),
	readSidecar piSidecarReader,
	roots []string,
) (string, bool, bool, bool) {
	sessionID := gjson.Get(headerLine, "id").Str
	// OMP's directory layout identifies subagents independently of whether
	// their headers also carry lineage.
	var ompParentID string
	if agent == parser.AgentOMP {
		ompParentID = read.TranscriptID(filepath.Dir(path)+".jsonl", true)
	}
	isOMPSubagent := ompParentID != ""

	// branchedFrom keeps its existing filename identity and precedence.
	// OMP parentSession may be an opaque raw ID or a transcript path;
	// other Pi-family providers retain their existing path resolution.
	var parentSessionID string
	var parentFound bool
	parentSession := gjson.Get(headerLine, "parentSession").Str
	if branchedFrom := gjson.Get(headerLine, "branchedFrom").Str; branchedFrom != "" {
		parentSessionID = idPrefix + parser.PiPersistedPathSessionID(branchedFrom)
		parentSession = branchedFrom
	}
	if parentSession != "" && parser.IsPiRawCaptureAgent(agent) && (parentSessionID == "" || agent == parser.AgentPi) {
		resolvedAlias := false
		// Client aliases must resolve before host-specific absolute-path checks.
		if resolve != nil {
			if local, ok := resolve(parentSession); ok {
				parentSession = local
				resolvedAlias = true
			}
		}
		if agent == parser.AgentOMP {
			if parentID := read.ompParentID(path, parentSession, sessionID, ompParentID); parentID != "" {
				parentSessionID = idPrefix + parentID
			}
		} else {
			var id string
			id, parentFound = read.primeParentID(
				path, parentSession, resolve == nil || resolvedAlias,
			)
			if parentSessionID == "" {
				parentSessionID = idPrefix + id
			}
		}
	} else if parentSessionID == "" && ompParentID != "" {
		// Older OMP children omit parentSession entirely.
		parentSessionID = idPrefix + ompParentID
	}

	// The pi-subagents extension writes a fresh child to
	// <project>/<parent>/<runId>/run-N/session.jsonl. Older releases leave
	// parentSession out of the header, so lineage comes from the parent
	// transcript three levels up. Newer releases record parentSession, the same
	// field /fork uses, so the run directory is what marks the child as a
	// subagent. The header's parent wins when both are present.
	var isPiSubagent bool
	if agent == parser.AgentPi || agent == parser.AgentOMO {
		if parentID := read.subagentParentID(path); parentID != "" {
			if parentSessionID == "" {
				parentSessionID = idPrefix + parentID
			}
			isPiSubagent = true
		}
	}

	// Prime Agent saves RLM child sessions under
	// <agent_dir>/session-artifacts/<parent_session_id>/<child_id>/*.jsonl.
	// The directory name is already the parent session's canonical header ID
	// (rlm_child_session_dir receives parent_session_id), so use it directly
	// rather than reading an arbitrary file that happens to share that name.
	if agent == parser.AgentPrimeAgent {
		if _, parentRawID, ok := primeAgentArtifactParentForRoots(path, roots); ok {
			isPiSubagent = true
			if parentSessionID == "" {
				parentSessionID = idPrefix + parentRawID
			}
		}
	}

	// OMO saves senpi-task child sessions under
	// <state_dir>/children/<task_id>/sessions/<task_id>/*.jsonl with task
	// metadata in <state_dir>/tasks/<task_id>.json.
	if agent == parser.AgentOMO {
		if stateDir, taskID, ok := omoDelegatedTaskInfo(path); ok {
			isPiSubagent = true
			if parentSessionID == "" {
				if taskParent, _ := readOMOTaskRecord(stateDir, taskID, readSidecar); taskParent != "" {
					parentSessionID = idPrefix + taskParent
				}
			}
		}
	}

	return parentSessionID, isOMPSubagent, isPiSubagent, parentFound
}

// primeAgentArtifactParent parses a Prime Agent RLM child transcript path of
// the form .../<agent_dir>/session-artifacts/<parent_id>/<child_id>/<file>.jsonl.
func primeAgentArtifactParent(path string) (artifactsDir, parentRawID string, ok bool) {
	childDir := filepath.Dir(filepath.Clean(path))
	parentDir := filepath.Dir(childDir)
	artifactsDir = filepath.Dir(parentDir)
	if filepath.Base(artifactsDir) != "session-artifacts" {
		return "", "", false
	}
	parentRawID = filepath.Base(parentDir)
	childID := filepath.Base(childDir)
	if parentRawID == "" || parentRawID == "." || childID == "" || childID == "." {
		return "", "", false
	}
	return artifactsDir, parentRawID, true
}

// primeAgentArtifactParentForRoots also recognizes hosted-replay layouts where
// a captured session-artifacts root is materialized under a generic directory
// name as <root>/<parent_id>/<child_id>/<file>.jsonl.
func primeAgentArtifactParentForRoots(path string, roots []string) (artifactsDir, parentRawID string, ok bool) {
	if artifactsDir, parentRawID, ok := primeAgentArtifactParent(path); ok {
		return artifactsDir, parentRawID, true
	}
	cleanPath := filepath.Clean(path)
	for _, root := range roots {
		rel, under := parser.RelUnder(root, cleanPath)
		if !under {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) == 3 && parts[0] != "" && parts[1] != "" {
			return filepath.Clean(root), parts[0], true
		}
	}
	return "", "", false
}

type primeParentAttribution uint8

const (
	primeAttributionMissing primeParentAttribution = iota
	primeAttributionUnattributed
	primeAttributionConfirmed
)

const primeCapturedParentDirName = "_prime_parent"

func primeParentCandidateDirs(artifactsDir string, roots []string) []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		dirs = append(dirs, clean)
	}
	cleanArtifacts := filepath.Clean(artifactsDir)
	if len(roots) == 0 {
		// Direct parser calls without configured provider roots fall back to
		// the conventional sibling sessions directory layout.
		baseDir := filepath.Dir(cleanArtifacts)
		add(filepath.Join(baseDir, "sessions"))
		add(baseDir)
		return dirs
	}
	// Only inspect configured roots that can actually discover parent
	// transcripts. When only session-artifacts is configured, an unconfigured
	// sibling sessions/ directory is not synced, so probing it would suppress
	// child usage without syncing the parent.
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		if cleanRoot == cleanArtifacts || isPrimeAgentArtifactsRoot(cleanRoot) {
			continue
		}
		add(cleanRoot)
	}
	return dirs
}

func primeDirWithinRoots(dir string, roots []string) (string, string, bool) {
	cleanDir := filepath.Clean(dir)
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		if cleanDir == cleanRoot {
			return cleanRoot, ".", true
		}
		if rel, ok := parser.RelUnder(cleanRoot, cleanDir); ok {
			return cleanRoot, rel, true
		}
	}
	return "", "", false
}

func primeParentAttributionInfo(
	ctx context.Context,
	artifactsDir, parentRawID string,
	roots []string,
	resolve func(string) (string, bool),
	readSidecar piSidecarReader,
) (primeParentAttribution, parser.PrimeParentAttribution) {
	classify := func(hasMessages bool, attr parser.PrimeParentAttribution) (primeParentAttribution, parser.PrimeParentAttribution) {
		if len(attr.Entries) > 0 && attr.TotalDelta.NonZero() {
			return primeAttributionConfirmed, attr
		}
		if !hasMessages {
			return primeAttributionMissing, parser.PrimeParentAttribution{}
		}
		return primeAttributionUnattributed, parser.PrimeParentAttribution{}
	}
	// Check the hosted-replay captured parent dependency inside artifactsDir
	// before probing configured parent directories.
	capturedParent := filepath.Join(artifactsDir, primeCapturedParentDirName, parentRawID+".jsonl")
	if matched, hasMessages, attr := piInspectPrimeParentFile(ctx, capturedParent, parentRawID, readSidecar); matched {
		return classify(hasMessages, attr)
	}

	for _, dir := range primeParentCandidateDirs(artifactsDir, roots) {
		directPath := filepath.Join(dir, parentRawID+".jsonl")
		if resolve != nil {
			if local, ok := resolve(directPath); ok {
				directPath = local
			}
		}
		if matched, hasMessages, attr := piInspectPrimeParentFile(ctx, directPath, parentRawID, readSidecar); matched {
			return classify(hasMessages, attr)
		}
		// Header-based fallback for renamed parent files. When readSidecar is
		// active (remote import / hosted replay), confine directory listing to
		// configured roots via os.OpenRoot so replay never escapes its sandbox.
		var entries []os.DirEntry
		var err error
		if readSidecar != nil {
			matchedRoot, relDir, within := primeDirWithinRoots(dir, roots)
			if !within {
				continue
			}
			rootFS, openErr := os.OpenRoot(matchedRoot)
			if openErr != nil {
				continue
			}
			entries, err = fs.ReadDir(rootFS.FS(), filepath.ToSlash(relDir))
			_ = rootFS.Close()
		} else {
			entries, err = os.ReadDir(dir)
		}
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return primeAttributionMissing, parser.PrimeParentAttribution{}
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				continue
			}
			candidate := filepath.Join(dir, entry.Name())
			if candidate == directPath {
				continue
			}
			if matched, hasMessages, attr := piInspectPrimeParentFile(ctx, candidate, parentRawID, readSidecar); matched {
				return classify(hasMessages, attr)
			}
		}
	}
	return primeAttributionMissing, parser.PrimeParentAttribution{}
}

func primeTokenUsageFromGJSON(usage gjson.Result) parser.PrimeTokenUsage {
	if !usage.Exists() {
		return parser.PrimeTokenUsage{}
	}
	cacheReadField := usage.Get("cache.read")
	if !cacheReadField.Exists() {
		cacheReadField = usage.Get("cacheRead")
	}
	cacheWriteField := usage.Get("cache.write")
	if !cacheWriteField.Exists() {
		cacheWriteField = usage.Get("cacheCreation")
	}
	if !cacheWriteField.Exists() {
		cacheWriteField = usage.Get("cacheWrite")
	}
	return parser.PrimeTokenUsage{
		Input:      max(usage.Get("input").Int(), 0),
		Output:     max(usage.Get("output").Int(), 0),
		CacheRead:  max(cacheReadField.Int(), 0),
		CacheWrite: max(cacheWriteField.Int(), 0),
	}
}

func collectPrimeParentDiskChildSummaries(
	ctx context.Context,
	parentPath, parentRawID, idPrefix string,
	roots []string,
	readSidecar piSidecarReader,
) []parser.PrimeChildUsageSummary {
	if parentRawID == "" {
		return nil
	}
	var candidateDirs []string
	seenDirs := make(map[string]struct{})
	addDir := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, dup := seenDirs[clean]; dup {
			return
		}
		seenDirs[clean] = struct{}{}
		candidateDirs = append(candidateDirs, clean)
	}
	if len(roots) == 0 {
		cleanParent := filepath.Clean(parentPath)
		addDir(filepath.Join(filepath.Dir(filepath.Dir(cleanParent)), "session-artifacts", parentRawID))
		addDir(filepath.Join(filepath.Dir(cleanParent), "session-artifacts", parentRawID))
	} else {
		for _, root := range roots {
			cleanRoot := filepath.Clean(root)
			if isPrimeAgentArtifactsRoot(cleanRoot) {
				addDir(filepath.Join(cleanRoot, parentRawID))
			} else {
				addDir(filepath.Join(cleanRoot, "session-artifacts", parentRawID))
				addDir(filepath.Join(cleanRoot, parentRawID))
			}
		}
	}
	readDir := func(dir string) ([]os.DirEntry, error) {
		if readSidecar != nil {
			matchedRoot, relDir, within := primeDirWithinRoots(dir, roots)
			if !within {
				return nil, fs.ErrNotExist
			}
			rootFS, openErr := os.OpenRoot(matchedRoot)
			if openErr != nil {
				return nil, openErr
			}
			defer rootFS.Close()
			return fs.ReadDir(rootFS.FS(), filepath.ToSlash(relDir))
		}
		return os.ReadDir(dir)
	}
	seenFiles := make(map[string]struct{})
	var summaries []parser.PrimeChildUsageSummary
	for _, parentArtifactsDir := range candidateDirs {
		childDirs, err := readDir(parentArtifactsDir)
		if err != nil {
			continue
		}
		for _, childDir := range childDirs {
			if err := ctx.Err(); err != nil {
				return summaries
			}
			if !childDir.IsDir() {
				continue
			}
			subDir := filepath.Join(parentArtifactsDir, childDir.Name())
			files, err := readDir(subDir)
			if err != nil {
				continue
			}
			for _, f := range files {
				if err := ctx.Err(); err != nil {
					return summaries
				}
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
					continue
				}
				candidate := filepath.Clean(filepath.Join(subDir, f.Name()))
				if _, dup := seenFiles[candidate]; dup {
					continue
				}
				seenFiles[candidate] = struct{}{}
				if summary, ok := scanPrimeChildUsageSummary(ctx, candidate, idPrefix, readSidecar); ok {
					summaries = append(summaries, summary)
				}
			}
		}
	}
	return summaries
}

func collectPrimeSiblingChildSummaries(
	ctx context.Context,
	artifactsDir, parentRawID, currentPath, currentSessionID, idPrefix string,
	currentMessages []parser.ParsedMessage,
	roots []string,
	readSidecar piSidecarReader,
) []parser.PrimeChildUsageSummary {
	cleanCurrent := filepath.Clean(currentPath)
	current := parser.PrimeChildUsageSummary{
		ID:   currentSessionID,
		Path: cleanCurrent,
	}
	for _, m := range currentMessages {
		u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
		if !u.NonZero() {
			continue
		}
		current.Messages = append(current.Messages, parser.PrimeChildMessageUsage{
			Ordinal:   m.Ordinal,
			Usage:     u,
			Timestamp: m.Timestamp,
		})
	}
	summaries := []parser.PrimeChildUsageSummary{current}

	parentArtifactsDir := filepath.Join(artifactsDir, parentRawID)
	readDir := func(dir string) ([]os.DirEntry, error) {
		if readSidecar != nil {
			matchedRoot, relDir, within := primeDirWithinRoots(dir, roots)
			if !within {
				return nil, fs.ErrNotExist
			}
			rootFS, openErr := os.OpenRoot(matchedRoot)
			if openErr != nil {
				return nil, openErr
			}
			defer rootFS.Close()
			return fs.ReadDir(rootFS.FS(), filepath.ToSlash(relDir))
		}
		return os.ReadDir(dir)
	}
	childDirs, err := readDir(parentArtifactsDir)
	if err != nil {
		return summaries
	}
	for _, childDir := range childDirs {
		if err := ctx.Err(); err != nil {
			return summaries
		}
		if !childDir.IsDir() {
			continue
		}
		subDir := filepath.Join(parentArtifactsDir, childDir.Name())
		files, err := readDir(subDir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return summaries
			}
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			candidate := filepath.Clean(filepath.Join(subDir, f.Name()))
			if candidate == cleanCurrent {
				continue
			}
			if summary, ok := scanPrimeChildUsageSummary(ctx, candidate, idPrefix, readSidecar); ok {
				summaries = append(summaries, summary)
			}
		}
	}
	return summaries
}

func scanPrimeChildUsageSummary(
	ctx context.Context,
	path, idPrefix string,
	readSidecar piSidecarReader,
) (parser.PrimeChildUsageSummary, bool) {
	var r io.Reader
	if readSidecar != nil {
		data, ok := readSidecar(path)
		if !ok {
			return parser.PrimeChildUsageSummary{}, false
		}
		r = strings.NewReader(string(data))
	} else {
		f, err := os.Open(path)
		if err != nil {
			return parser.PrimeChildUsageSummary{}, false
		}
		defer f.Close()
		r = f
	}
	lr := parser.NewLineReaderContext(ctx, r, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	headerLine, _, ok := piHeaderCandidate(lr.Next)
	if !ok || !gjson.Valid(headerLine) || gjson.Get(headerLine, "type").Str != "session" {
		return parser.PrimeChildUsageSummary{}, false
	}
	sessionID := gjson.Get(headerLine, "id").Str
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	summary := parser.PrimeChildUsageSummary{
		ID:   idPrefix + sessionID,
		Path: filepath.Clean(path),
	}
	ordinal := 0
	for {
		line, ok := lr.Next()
		if !ok {
			return summary, true
		}
		if !gjson.Valid(line) {
			continue
		}
		if gjson.Get(line, "type").Str != "message" || gjson.Get(line, "message.role").Str != "assistant" {
			continue
		}
		msg := parsePiAssistantMessage(ctx, line, ordinal, "", "", gjson.Get(line, "id").Str, "", "")
		if msg == nil {
			continue
		}
		u := parser.ParsePrimeTokenUsageJSON(msg.TokenUsage)
		if u.NonZero() {
			summary.Messages = append(summary.Messages, parser.PrimeChildMessageUsage{
				Ordinal:   ordinal,
				Usage:     u,
				Timestamp: msg.Timestamp,
			})
		}
		ordinal++
	}
}

func findPrimeParentFile(
	ctx context.Context,
	artifactsDir, parentRawID string,
	roots []string,
	resolve func(string) (string, bool),
	confineToRoots bool,
) (string, bool) {
	capturedParent := filepath.Join(artifactsDir, primeCapturedParentDirName, parentRawID+".jsonl")
	if matched, _, _ := piInspectPrimeParentFile(ctx, capturedParent, parentRawID, nil); matched {
		return capturedParent, true
	}
	for _, dir := range primeParentCandidateDirs(artifactsDir, roots) {
		if confineToRoots {
			if _, _, within := primeDirWithinRoots(dir, roots); !within {
				continue
			}
		}
		directPath := filepath.Join(dir, parentRawID+".jsonl")
		if resolve != nil {
			if local, ok := resolve(directPath); ok {
				directPath = local
			}
		}
		if matched, _, _ := piInspectPrimeParentFile(ctx, directPath, parentRawID, nil); matched {
			return directPath, true
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return "", false
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
				continue
			}
			candidate := filepath.Join(dir, entry.Name())
			if candidate == directPath {
				continue
			}
			if matched, _, _ := piInspectPrimeParentFile(ctx, candidate, parentRawID, nil); matched {
				return candidate, true
			}
		}
	}
	return "", false
}

func piUsageHasFields(usage gjson.Result) bool {
	if !usage.Exists() {
		return false
	}
	return usage.Get("input").Exists() ||
		usage.Get("output").Exists() ||
		usage.Get("cache.read").Exists() ||
		usage.Get("cacheRead").Exists() ||
		usage.Get("cache.write").Exists() ||
		usage.Get("cacheCreation").Exists() ||
		usage.Get("cacheWrite").Exists()
}

// ReadPrimeParentAttribution inspects a Prime Agent parent transcript file on
// disk and returns its applied child_usage_attributed entries and net delta.
func ReadPrimeParentAttribution(ctx context.Context, path string) (parser.PrimeParentAttribution, bool) {
	matched, _, attr := piInspectPrimeParentFile(ctx, path, "", nil)
	return attr, matched && len(attr.Entries) > 0 && attr.TotalDelta.NonZero()
}

// primeSiblingArtifactsFingerprint returns a deterministic digest of sibling
// child transcripts under <artifactsDir>/<parentRawID> so a child's fingerprint
// invalidates whenever a sibling arrives, disappears, or changes.
func primeSiblingArtifactsFingerprint(
	ctx context.Context,
	artifactsDir, parentRawID, currentPath string,
	roots []string,
	readSidecar piSidecarReader,
) string {
	cleanCurrent := filepath.Clean(currentPath)
	parentArtifactsDir := filepath.Join(artifactsDir, parentRawID)
	readDir := func(dir string) ([]os.DirEntry, error) {
		if readSidecar != nil {
			matchedRoot, relDir, within := primeDirWithinRoots(dir, roots)
			if !within {
				return nil, fs.ErrNotExist
			}
			rootFS, openErr := os.OpenRoot(matchedRoot)
			if openErr != nil {
				return nil, openErr
			}
			defer rootFS.Close()
			return fs.ReadDir(rootFS.FS(), filepath.ToSlash(relDir))
		}
		return os.ReadDir(dir)
	}
	childDirs, err := readDir(parentArtifactsDir)
	if err != nil {
		return ""
	}
	var entries []string
	for _, childDir := range childDirs {
		if err := ctx.Err(); err != nil {
			return ""
		}
		if !childDir.IsDir() {
			continue
		}
		subDir := filepath.Join(parentArtifactsDir, childDir.Name())
		files, err := readDir(subDir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return ""
			}
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}
			candidate := filepath.Clean(filepath.Join(subDir, f.Name()))
			if candidate == cleanCurrent {
				continue
			}
			rel := childDir.Name() + "/" + f.Name()
			if readSidecar != nil {
				if data, ok := readSidecar(candidate); ok {
					sum := sha256.Sum256(data)
					entries = append(entries, fmt.Sprintf("%s:%d:%x", rel, len(data), sum[:8]))
				}
				continue
			}
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
				entries = append(entries, fmt.Sprintf("%s:%d:%d", rel, info.Size(), info.ModTime().UnixNano()))
			}
		}
	}
	if len(entries) == 0 {
		return ""
	}
	slices.Sort(entries)
	return strings.Join(entries, "|")
}

// piInspectPrimeParentFile verifies that path belongs to wantSessionID and
// reports whether the file contains any messages and all applied
// child_usage_attributed entries whose targetId matches an earlier emitted
// assistant message and carries usage fields (matching the parent parser's
// exact application criteria).
func piInspectPrimeParentFile(
	ctx context.Context,
	path, wantSessionID string,
	readSidecar piSidecarReader,
) (matched, hasMessages bool, attr parser.PrimeParentAttribution) {
	var r io.Reader
	if readSidecar != nil {
		data, ok := readSidecar(path)
		if !ok {
			return false, false, parser.PrimeParentAttribution{}
		}
		r = strings.NewReader(string(data))
	} else {
		f, err := os.Open(path)
		if err != nil {
			return false, false, parser.PrimeParentAttribution{}
		}
		defer f.Close()
		r = f
	}
	lr := parser.NewLineReaderContext(ctx, r, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)
	headerLine, _, ok := piHeaderCandidate(lr.Next)
	if !ok || !gjson.Valid(headerLine) || gjson.Get(headerLine, "type").Str != "session" {
		return false, false, parser.PrimeParentAttribution{}
	}
	headerID := gjson.Get(headerLine, "id").Str
	if wantSessionID != "" {
		if headerID != "" {
			if headerID != wantSessionID {
				return false, false, parser.PrimeParentAttribution{}
			}
		} else if strings.TrimSuffix(filepath.Base(path), ".jsonl") != wantSessionID {
			return false, false, parser.PrimeParentAttribution{}
		}
	}
	baseUsage := make(map[string]parser.PrimeTokenUsage)
	currUsage := make(map[string]parser.PrimeTokenUsage)
	attrTargets := make(map[string]struct{})
	for {
		line, ok := lr.Next()
		if !ok {
			for targetID := range attrTargets {
				attr.TotalDelta = attr.TotalDelta.Add(currUsage[targetID].SubClamped(baseUsage[targetID]))
			}
			return true, hasMessages, attr
		}
		if !gjson.Valid(line) {
			continue
		}
		switch gjson.Get(line, "type").Str {
		case "message":
			hasMessages = true
			if gjson.Get(line, "message.role").Str != "assistant" {
				continue
			}
			entryID := gjson.Get(line, "id").Str
			if entryID == "" {
				continue
			}
			if msg := parsePiAssistantMessage(ctx, line, 0, "", "", entryID, "", ""); msg != nil {
				u := parser.ParsePrimeTokenUsageJSON(msg.TokenUsage)
				baseUsage[entryID] = u
				currUsage[entryID] = u
			}
		case "child_usage_attributed":
			targetID := gjson.Get(line, "targetId").Str
			aggResult := gjson.Get(line, "aggregateUsage")
			if _, ok := baseUsage[targetID]; ok && piUsageHasFields(aggResult) {
				agg := primeTokenUsageFromGJSON(aggResult)
				childUsageRes := gjson.Get(line, "childUsage")
				explicit := piUsageHasFields(childUsageRes)
				var entryUsage parser.PrimeTokenUsage
				if explicit {
					entryUsage = primeTokenUsageFromGJSON(childUsageRes)
				} else {
					entryUsage = agg.SubClamped(currUsage[targetID])
				}
				currUsage[targetID] = agg
				attrTargets[targetID] = struct{}{}
				attr.Entries = append(attr.Entries, parser.PrimeAttributionEntry{
					Usage:              entryUsage,
					Timestamp:          piTimestamp(line),
					ExplicitChildUsage: explicit,
					TargetID:           targetID,
				})
			}
		}
	}
}

// omoDelegatedTaskInfo parses an OMO senpi-task child transcript path of the
// form .../<state_dir>/children/<task_id>/sessions/<task_id>/<file>.jsonl.
func omoDelegatedTaskInfo(path string) (stateDir, taskID string, ok bool) {
	sessionTaskDir := filepath.Dir(filepath.Clean(path))
	sessionsDir := filepath.Dir(sessionTaskDir)
	childTaskDir := filepath.Dir(sessionsDir)
	childrenDir := filepath.Dir(childTaskDir)
	stateDir = filepath.Dir(childrenDir)
	if filepath.Base(sessionsDir) != "sessions" || filepath.Base(childrenDir) != "children" {
		return "", "", false
	}
	taskID = filepath.Base(childTaskDir)
	if taskID == "" || taskID == "." || filepath.Base(sessionTaskDir) != taskID {
		return "", "", false
	}
	return stateDir, taskID, true
}

func readOMOTaskRecord(
	stateDir, taskID string,
	readSidecar piSidecarReader,
) (parentSessionID, name string) {
	recordPath := filepath.Join(stateDir, "tasks", taskID+".json")
	var data []byte
	if readSidecar != nil {
		var ok bool
		data, ok = readSidecar(recordPath)
		if !ok {
			return "", ""
		}
	} else {
		var err error
		data, err = os.ReadFile(recordPath)
		if err != nil {
			return "", ""
		}
	}
	if !gjson.ValidBytes(data) {
		return "", ""
	}
	parentSessionID = strings.TrimSpace(gjson.GetBytes(data, "parent_session_id").Str)
	if parentSessionID == "" {
		parentSessionID = strings.TrimSpace(gjson.GetBytes(data, "root_session_id").Str)
	}
	name = strings.TrimSpace(gjson.GetBytes(data, "name").Str)
	if name == "" {
		name = strings.TrimSpace(gjson.GetBytes(data, "agent_type").Str)
	}
	return parentSessionID, name
}

// PiHeaderLookup confines reads during hosted replay or records physical
// capture dependencies during raw capture planning.
type PiHeaderLookup func(string) (string, bool)

func (read PiHeaderLookup) id(path string) (string, bool) {
	header, ok := read(path)
	return gjson.Get(header, "id").Str, ok && gjson.Valid(header)
}

func (read PiHeaderLookup) TranscriptID(path string, strict bool) string {
	header, ok := read(path)
	if !ok || strict && !gjson.Valid(header) {
		return ""
	}
	if id := gjson.Get(header, "id").Str; id != "" {
		return id
	}
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

// IsPiSessionFile reads the first non-blank line of path and returns true
// when the JSON type field equals "session". OMP (Oh My Pi) v16.3+ prefixes
// session files with a fixed-width rewritable {"type":"title",...} slot
// line, so title lines before the session header are skipped, matching the
// header scan in parsePiLikeSession. The scanner buffer grows up to 64 MiB
// to match parser.MaxLineSize. Leading blank lines are skipped to match
// LineReader behavior.
func IsPiSessionFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 0, 64*1024), 64*1024*1024) // up to 64 MiB, matches parser.MaxLineSize
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		typ := gjson.Get(line, "type").Str
		if typ == "title" {
			continue
		}
		return typ == "session"
	}
	return false
}
