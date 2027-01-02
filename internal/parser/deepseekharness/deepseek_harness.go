package deepseekharness

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

type deepSeekHarnessTurnStep struct {
	Turn int64
	Step int64
}

type deepSeekHarnessUsage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	ReasoningTokens  int
}

type deepSeekHarnessBlockState struct {
	BlockType      string
	Text           strings.Builder
	Arguments      strings.Builder
	ToolCallID     string
	ToolName       string
	CompletedBlock jsontext.Value
}

type deepSeekHarnessResponse struct {
	Key            deepSeekHarnessTurnStep
	FirstChunkSeq  int64
	FirstChunkTime int64
	HasChunk       bool
	Blocks         map[int64]*deepSeekHarnessBlockState
	FinalSeen      bool
	FinalSeq       int64
	FinalUsage     *deepSeekHarnessUsage
	ChunkUsage     *deepSeekHarnessUsage
	UsageTime      int64
	Model          string
	RequestModel   string
	StopReason     string
	CandidateID    int
}

type deepSeekHarnessUsageRecord struct {
	Seq   int64
	Time  int64
	Model string
	Usage deepSeekHarnessUsage
}

type deepSeekHarnessLifecycle struct {
	OpenTurn     int64
	OpenStep     int64
	NextTurn     int64
	NextStep     int64
	HasOpenTurn  bool
	HasOpenStep  bool
	PendingCalls map[string]struct{}

	// CanRestartOpenTurn records a non-empty next-turn inbox splice immediately
	// before the next turn/start. Released v3 logs use that legacy restart
	// shape instead of emitting an explicit turn/end for the interrupted turn.
	CanRestartOpenTurn bool
}

type deepSeekHarnessCandidate struct {
	ID      int
	Seq     int64
	Message parser.ParsedMessage
}

func parseDeepSeekHarnessSession(
	ctx context.Context, path, machine string,
) (parser.ParseResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return parser.ParseResult{}, err
	}

	responses := make(map[deepSeekHarnessTurnStep]*deepSeekHarnessResponse)
	compactionUsage := make([]deepSeekHarnessUsageRecord, 0)
	candidates := make([]deepSeekHarnessCandidate, 0)
	nextCandidateID := 1
	var currentStep *deepSeekHarnessTurnStep
	latestRequestModel := ""
	latestTitle := ""
	latestAgentPreset := ""
	latestOwnedTime := int64(0)
	headerSeen := false
	hasInheritedCut := false
	inheritedCutSeq := int64(0)
	lastTurnEndKind := ""
	lifecycle := deepSeekHarnessLifecycle{
		NextTurn: 1, NextStep: 1, PendingCalls: make(map[string]struct{}),
	}

	responseFor := func(key deepSeekHarnessTurnStep) *deepSeekHarnessResponse {
		response := responses[key]
		if response == nil {
			response = &deepSeekHarnessResponse{
				Key:         key,
				Blocks:      make(map[int64]*deepSeekHarnessBlockState),
				CandidateID: -1,
			}
			responses[key] = response
		}
		return response
	}
	appendCandidate := func(seq int64, message parser.ParsedMessage) int {
		id := nextCandidateID
		nextCandidateID++
		candidates = append(candidates, deepSeekHarnessCandidate{
			ID: id, Seq: seq, Message: message,
		})
		return id
	}

	consumeEvent := func(
		header deepSeekHarnessHeader, event deepSeekHarnessEvent,
	) (consumeErr error) {
		if !headerSeen {
			latestOwnedTime = header.CreatedAt
			latestAgentPreset = header.AgentPreset
			headerSeen = true
		}
		if err := lifecycle.validate(event); err != nil {
			return eventError(event, err)
		}
		if event.Type == "session/title" {
			title, err := deepSeekHarnessTitle(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			latestTitle = title
		}
		if event.Type == "agent-preset/selected" {
			preset, err := deepSeekHarnessAgentPreset(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			latestAgentPreset = preset
		}
		if event.Type == "request/header" {
			model, err := deepSeekHarnessRequestModel(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			latestRequestModel = model
		}
		ownedFrom := int64(0)
		if header.HasSeedLength {
			ownedFrom = header.SeedLength
		}
		if event.Seq < ownedFrom {
			if err := validateDeepSeekHarnessSemanticEvent(event); err != nil {
				return eventError(event, err)
			}
			return nil
		}
		trackingInheritedCut := header.Version >= 2 && header.IsSeeded
		defer func() {
			if consumeErr == nil && event.Time > latestOwnedTime &&
				(!trackingInheritedCut || hasInheritedCut) {
				latestOwnedTime = event.Time
			}
		}()
		if trackingInheritedCut && event.Type == "session/end-seed" &&
			deepSeekHarnessInheritedSeed(event.Data) {
			hasInheritedCut = true
			inheritedCutSeq = event.Seq
			lastTurnEndKind = ""
			currentStep = nil
		}
		switch event.Type {
		case "turn/start":
			if _, err := deepSeekHarnessEventTurn(event.Data); err != nil {
				return eventError(event, err)
			}
			lastTurnEndKind = ""
		case "turn/end":
			kind, err := deepSeekHarnessTurnEndKind(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			lastTurnEndKind = kind
			currentStep = nil
		case "step/start":
			key, err := deepSeekHarnessEventTurnStep(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			currentStep = &key
			responseFor(key).RequestModel = latestRequestModel
		case "step/end":
			if _, err := deepSeekHarnessEventTurnStep(event.Data); err != nil {
				return eventError(event, err)
			}
			currentStep = nil
		case "request/header":
			if currentStep != nil {
				responseFor(*currentStep).RequestModel = latestRequestModel
			}
		case "user/message":
			message, err := deepSeekHarnessUserMessage(event)
			if err != nil {
				return eventError(event, err)
			}
			if !deepSeekHarnessSurfaceAppend(event.SurfaceOp) {
				return nil
			}
			appendCandidate(event.Seq, message)
		case "system/message", "developer/message":
			message, err := deepSeekHarnessSystemMessage(event)
			if err != nil {
				return eventError(event, err)
			}
			if !deepSeekHarnessSurfaceAppend(event.SurfaceOp) {
				return nil
			}
			if !deepSeekHarnessMessageVisible(message) {
				return nil
			}
			appendCandidate(event.Seq, message)
		case "assistant/chunk":
			key, chunk, err := deepSeekHarnessChunkData(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			response := responseFor(key)
			if response.RequestModel == "" {
				response.RequestModel = latestRequestModel
			}
			if err := applyDeepSeekHarnessChunk(response, chunk, event.Time); err != nil {
				return eventError(event, err)
			}
			if !response.HasChunk {
				response.FirstChunkSeq = event.Seq
				response.FirstChunkTime = event.Time
				response.HasChunk = true
			}
		case "assistant/message":
			key, rawMessage, usage, err := deepSeekHarnessAssistantData(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			streamUsage, stopReason, err := deepSeekHarnessEmbeddedAssistantStream(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			if usage == nil {
				usage = streamUsage
			}
			message, model, err := deepSeekHarnessAssistantMessage(rawMessage, event.Time)
			if err != nil {
				return eventError(event, err)
			}
			if !deepSeekHarnessSurfaceAppend(event.SurfaceOp) {
				return nil
			}
			response := responseFor(key)
			if response.RequestModel == "" {
				response.RequestModel = latestRequestModel
			}
			response.FinalSeen = true
			response.FinalSeq = event.Seq
			if stopReason != "" {
				response.StopReason = stopReason
			}
			if usage != nil {
				response.FinalUsage = usage
				response.UsageTime = event.Time
			}
			if model != "" {
				response.Model = model
			}
			if !deepSeekHarnessMessageVisible(message) {
				return nil
			}
			message.StopReason = response.StopReason
			response.CandidateID = appendCandidate(event.Seq, message)
		case "tool/result":
			message, err := deepSeekHarnessToolResultMessage(event)
			if err != nil {
				return eventError(event, err)
			}
			if !deepSeekHarnessSurfaceAppend(event.SurfaceOp) {
				return nil
			}
			appendCandidate(event.Seq, message)
		case "compaction/summary":
			model, usage, err := deepSeekHarnessCompactionUsage(event.Data)
			if err != nil {
				return eventError(event, err)
			}
			if usage != nil {
				compactionUsage = append(compactionUsage, deepSeekHarnessUsageRecord{
					Seq: event.Seq, Time: event.Time, Model: model, Usage: *usage,
				})
			}
		}
		return nil
	}

	scan, err := scanDeepSeekHarnessLog(ctx, path, consumeEvent)
	if err != nil {
		return parser.ParseResult{}, err
	}
	if !headerSeen {
		latestOwnedTime = scan.Header.CreatedAt
		latestAgentPreset = scan.Header.AgentPreset
	}
	if scan.Header.HasSeedLength && scan.Header.SeedLength > scan.EventCount {
		return parser.ParseResult{}, fmt.Errorf(
			"DeepSeek Harness seedLength %d exceeds decoded event count %d",
			scan.Header.SeedLength, scan.EventCount,
		)
	}
	if hasInheritedCut {
		candidates = slices.DeleteFunc(candidates, func(candidate deepSeekHarnessCandidate) bool {
			return candidate.Seq < inheritedCutSeq
		})
		compactionUsage = slices.DeleteFunc(compactionUsage, func(record deepSeekHarnessUsageRecord) bool {
			return record.Seq < inheritedCutSeq
		})
		for key, response := range responses {
			if response.FinalSeq < inheritedCutSeq &&
				response.FirstChunkSeq < inheritedCutSeq {
				delete(responses, key)
			}
		}
	}

	for _, response := range responses {
		if response.FinalSeen || !response.HasChunk {
			continue
		}
		message, err := buildDeepSeekHarnessPartialMessage(response)
		if err != nil {
			return parser.ParseResult{}, err
		}
		if !deepSeekHarnessMessageVisible(message) {
			continue
		}
		response.CandidateID = appendCandidate(response.FirstChunkSeq, message)
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].Seq < candidates[j].Seq
	})
	messages := make([]parser.ParsedMessage, 0, len(candidates))
	candidateOrdinals := make(map[int]int, len(candidates))
	for _, candidate := range candidates {
		message := candidate.Message
		message.Ordinal = len(messages)
		candidateOrdinals[candidate.ID] = message.Ordinal
		messages = append(messages, message)
	}

	fullSessionID := deepSeekHarnessCanonicalSessionID(scan.Header.ID)
	usageEvents := make([]parser.ParsedUsageEvent, 0, len(responses)+len(compactionUsage))
	for _, response := range responses {
		if value, ok := candidateOrdinals[response.CandidateID]; ok {
			if messages[value].Model == "" {
				messages[value].Model = parser.FirstNonEmptyJSONLString(
					response.Model, response.RequestModel,
				)
			}
			if messages[value].StopReason == "" {
				messages[value].StopReason = response.StopReason
			}
		}
		usage := response.FinalUsage
		if usage == nil {
			usage = response.ChunkUsage
		}
		if usage == nil {
			continue
		}
		model := response.Model
		if model == "" {
			model = response.RequestModel
		}
		var ordinal *int
		if value, ok := candidateOrdinals[response.CandidateID]; ok {
			messages[value] = deepSeekHarnessApplyUsage(messages[value], usage, model)
			ordinalValue := value
			ordinal = &ordinalValue
		}
		occurredAt := time.UnixMilli(response.UsageTime).UTC()
		usageEvents = append(usageEvents, parser.ParsedUsageEvent{
			SessionID:                fullSessionID,
			MessageOrdinal:           ordinal,
			Source:                   "deepseek-harness",
			Model:                    model,
			InputTokens:              usage.InputTokens,
			OutputTokens:             usage.OutputTokens,
			CacheCreationInputTokens: usage.CacheWriteTokens,
			CacheReadInputTokens:     usage.CacheReadTokens,
			ReasoningTokens:          usage.ReasoningTokens,
			OccurredAt:               occurredAt.Format(time.RFC3339Nano),
			DedupKey: fmt.Sprintf(
				"session:%s|response:%d:%d",
				fullSessionID, response.Key.Turn, response.Key.Step,
			),
		})
	}
	for _, record := range compactionUsage {
		usage := record.Usage
		usageEvents = append(usageEvents, parser.ParsedUsageEvent{
			SessionID:                fullSessionID,
			Source:                   "deepseek-harness",
			Model:                    record.Model,
			InputTokens:              usage.InputTokens,
			OutputTokens:             usage.OutputTokens,
			CacheCreationInputTokens: usage.CacheWriteTokens,
			CacheReadInputTokens:     usage.CacheReadTokens,
			ReasoningTokens:          usage.ReasoningTokens,
			OccurredAt:               time.UnixMilli(record.Time).UTC().Format(time.RFC3339Nano),
			DedupKey: fmt.Sprintf(
				"session:%s|compaction:%d", fullSessionID, record.Seq,
			),
		})
	}
	sort.Slice(usageEvents, func(i, j int) bool {
		return usageEvents[i].DedupKey < usageEvents[j].DedupKey
	})

	firstMessage, userCount, err := parser.FirstMessageAndUserCountContext(ctx, messages)
	if err != nil {
		return parser.ParseResult{}, err
	}
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, scan.Header.Cwd, "")
	if project == "" {
		project = "deepseek_harness"
	}
	inode, device := parser.SourceFileIdentity(info)
	session := parser.ParsedSession{
		ID:               fullSessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentDeepSeekHarness,
		AgentLabel:       latestAgentPreset,
		Cwd:              scan.Header.Cwd,
		SourceSessionID:  scan.Header.ID,
		SourceVersion:    strconv.FormatInt(scan.Header.Version, 10),
		MalformedLines:   scan.MalformedLines,
		IsTruncated:      scan.Truncated,
		FirstMessage:     firstMessage,
		SessionName:      latestTitle,
		StartedAt:        time.UnixMilli(scan.Header.CreatedAt),
		EndedAt:          time.UnixMilli(latestOwnedTime),
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path: path, Size: info.Size(), Mtime: info.ModTime().UnixNano(),
			Inode: int64(inode), Device: int64(device),
		},
		UsageEvents: usageEvents,
	}
	if scan.Header.ParentSession != "" {
		session.ParentSessionID = deepSeekHarnessCanonicalSessionID(
			scan.Header.ParentSession,
		)
		if scan.Header.Origin == "subagent" {
			session.RelationshipType = parser.RelSubagent
		} else {
			session.RelationshipType = parser.RelFork
		}
	}
	switch {
	case scan.Truncated:
		session.TerminationStatus = parser.TerminationTruncated
	case lifecycle.HasOpenTurn:
		if parser.HasOrphanedToolCall(messages) {
			session.TerminationStatus = parser.TerminationToolCallPending
		}
	case lastTurnEndKind == "completed":
		session.TerminationStatus = parser.TerminationAwaitingUser
	case lastTurnEndKind != "":
		session.TerminationStatus = parser.TerminationClean
	}
	parser.AccumulateMessageTokenUsage(&session, messages)
	parser.ApplyUsageEventTokenTotals(&session, usageEvents)
	return parser.ParseResult{
		Session: session, Messages: messages, UsageEvents: usageEvents,
	}, nil
}

func validateDeepSeekHarnessSemanticEvent(event deepSeekHarnessEvent) error {
	switch event.Type {
	case "agent-preset/selected":
		_, err := deepSeekHarnessAgentPreset(event.Data)
		return err
	case "turn/start":
		_, err := deepSeekHarnessEventTurn(event.Data)
		return err
	case "turn/end":
		_, err := deepSeekHarnessTurnEndKind(event.Data)
		return err
	case "step/start", "step/end":
		_, err := deepSeekHarnessEventTurnStep(event.Data)
		return err
	case "request/header":
		_, err := deepSeekHarnessRequestModel(event.Data)
		return err
	case "session/title":
		_, err := deepSeekHarnessTitle(event.Data)
		return err
	case "user/message":
		_, err := deepSeekHarnessUserMessage(event)
		return err
	case "system/message", "developer/message":
		_, err := deepSeekHarnessSystemMessage(event)
		return err
	case "assistant/chunk":
		_, chunk, err := deepSeekHarnessChunkData(event.Data)
		if err != nil {
			return err
		}
		response := &deepSeekHarnessResponse{
			Blocks: make(map[int64]*deepSeekHarnessBlockState),
		}
		return applyDeepSeekHarnessChunk(response, chunk, event.Time)
	case "assistant/message":
		_, message, _, err := deepSeekHarnessAssistantData(event.Data)
		if err != nil {
			return err
		}
		_, _, err = deepSeekHarnessAssistantMessage(message, event.Time)
		return err
	case "tool/call":
		_, _, err := deepSeekHarnessToolCallData(event.Data)
		return err
	case "tool/result":
		_, err := deepSeekHarnessToolResultMessage(event)
		return err
	case "compaction/summary":
		_, _, err := deepSeekHarnessCompactionUsage(event.Data)
		return err
	default:
		return nil
	}
}

func (state *deepSeekHarnessLifecycle) validate(event deepSeekHarnessEvent) error {
	requireOpenStep := func(key deepSeekHarnessTurnStep) error {
		if !state.HasOpenTurn || !state.HasOpenStep ||
			state.OpenTurn != key.Turn || state.OpenStep != key.Step {
			return fmt.Errorf(
				"%s names turn %d/step %d but open is turn %s/step %s",
				event.Type, key.Turn, key.Step,
				deepSeekHarnessOpenNumber(state.OpenTurn, state.HasOpenTurn),
				deepSeekHarnessOpenNumber(state.OpenStep, state.HasOpenStep),
			)
		}
		return nil
	}

	restartAfterInbox := state.CanRestartOpenTurn
	state.CanRestartOpenTurn = false
	if event.Type == "agent/inbox/spliced" {
		state.CanRestartOpenTurn = deepSeekHarnessNextTurnSpliceRestart(event.Data)
		return nil
	}

	switch event.Type {
	case "turn/start":
		turn, err := deepSeekHarnessEventTurn(event.Data)
		if err != nil {
			return err
		}
		if state.HasOpenTurn {
			switch {
			case restartAfterInbox && !state.HasOpenStep && turn == state.OpenTurn+1:
				state.HasOpenTurn = false
				state.OpenTurn = 0
				state.NextTurn = turn
				clear(state.PendingCalls)
			default:
				return fmt.Errorf(
					"turn/start %d while turn %d is still open", turn, state.OpenTurn,
				)
			}
		}
		if turn != state.NextTurn {
			return fmt.Errorf("turn/start expected turn %d, got %d", state.NextTurn, turn)
		}
		state.OpenTurn = turn
		state.HasOpenTurn = true
		state.NextStep = 1
	case "turn/end":
		fields, err := decodeDeepSeekHarnessObject(event.Data)
		if err != nil {
			return errors.New("turn end data is not an object")
		}
		turn, err := deepSeekHarnessRequiredSafeInt(fields, "turn", true)
		if err != nil {
			return err
		}
		if _, err := deepSeekHarnessTurnEndKind(event.Data); err != nil {
			return err
		}
		if !state.HasOpenTurn || state.OpenTurn != turn {
			return fmt.Errorf(
				"turn/end %d does not match open turn %s",
				turn, deepSeekHarnessOpenNumber(state.OpenTurn, state.HasOpenTurn),
			)
		}
		if state.HasOpenStep {
			return fmt.Errorf("turn/end %d while step %d is still open", turn, state.OpenStep)
		}
		state.HasOpenTurn = false
		state.NextTurn++
	case "step/start":
		key, err := deepSeekHarnessEventTurnStep(event.Data)
		if err != nil {
			return err
		}
		if !state.HasOpenTurn || state.OpenTurn != key.Turn {
			return fmt.Errorf(
				"step/start in turn %d but open turn is %s",
				key.Turn, deepSeekHarnessOpenNumber(state.OpenTurn, state.HasOpenTurn),
			)
		}
		if state.HasOpenStep {
			return fmt.Errorf("step/start %d while step %d is still open", key.Step, state.OpenStep)
		}
		if key.Step != state.NextStep {
			return fmt.Errorf(
				"step/start expected step %d in turn %d, got %d",
				state.NextStep, key.Turn, key.Step,
			)
		}
		state.OpenStep = key.Step
		state.HasOpenStep = true
	case "step/end":
		key, err := deepSeekHarnessEventTurnStep(event.Data)
		if err != nil {
			return err
		}
		if err := requireOpenStep(key); err != nil {
			return err
		}
		clear(state.PendingCalls)
		state.HasOpenStep = false
		state.NextStep++
	case "assistant/chunk", "assistant/message", "developer/message":
		key, err := deepSeekHarnessEventTurnStep(event.Data)
		if err != nil {
			return err
		}
		return requireOpenStep(key)
	case "tool/call":
		key, callID, err := deepSeekHarnessToolCallData(event.Data)
		if err != nil {
			return err
		}
		if err := requireOpenStep(key); err != nil {
			return err
		}
		state.PendingCalls[callID] = struct{}{}
	case "tool/result":
		key, message, isError, errorCode, err := deepSeekHarnessToolResultData(event)
		if err != nil {
			return err
		}
		if deepSeekHarnessSurfaceAppend(event.SurfaceOp) {
			if err := requireOpenStep(key); err != nil {
				return err
			}
			callID := message.ToolResults[0].ToolUseID
			_, pending := state.PendingCalls[callID]
			if !pending && (!isError || errorCode != "TOOL_NOT_STARTED") {
				return fmt.Errorf("tool/result for %s with no prior tool/call in this step", callID)
			}
			delete(state.PendingCalls, callID)
			return nil
		}
		if !state.HasOpenTurn {
			return errors.New("tool/result surface replacement appended outside any open turn")
		}
	case "request/header", "request/context", "todo/write":
		if !state.HasOpenTurn {
			return fmt.Errorf("%s appended outside any open turn", event.Type)
		}
	}
	return nil
}

func deepSeekHarnessInheritedSeed(raw jsontext.Value) bool {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return false
	}
	rawInherited, ok := fields["inherited"]
	if !ok {
		return false
	}
	var inherited bool
	if err := jsonutil.Unmarshal(rawInherited, &inherited); err != nil {
		return false
	}
	return inherited
}

func deepSeekHarnessNextTurnSpliceRestart(raw jsontext.Value) bool {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return false
	}
	target, err := deepSeekHarnessRequiredString(fields, "target")
	if err != nil || target != "next-turn" {
		return false
	}
	var inserted []jsontext.Value
	if err := jsonutil.Unmarshal(fields["inserted"], &inserted); err != nil {
		return false
	}
	return len(inserted) > 0
}

func deepSeekHarnessOpenNumber(value int64, present bool) string {
	if !present {
		return "none"
	}
	return strconv.FormatInt(value, 10)
}

func eventError(event deepSeekHarnessEvent, err error) error {
	return fmt.Errorf("DeepSeek Harness event %d (%s): %w", event.Seq, event.Type, err)
}

func deepSeekHarnessSurfaceAppend(raw jsontext.Value) bool {
	return string(raw) == `"append"`
}

func deepSeekHarnessTitle(raw jsontext.Value) (string, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return "", errors.New("session title data is not an object")
	}
	title, err := deepSeekHarnessRequiredString(fields, "title")
	if err != nil || strings.TrimSpace(title) == "" {
		return "", errors.New("session title is invalid")
	}
	return title, nil
}

func deepSeekHarnessAgentPreset(raw jsontext.Value) (string, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return "", errors.New("agent preset selection data is not an object")
	}
	preset, err := deepSeekHarnessRequiredString(fields, "agentPreset")
	if err != nil {
		return "", errors.New("agent preset selection is invalid")
	}
	return preset, nil
}

func deepSeekHarnessEventTurn(raw jsontext.Value) (int64, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return 0, errors.New("turn data is not an object")
	}
	return deepSeekHarnessRequiredSafeInt(fields, "turn", true)
}

func deepSeekHarnessEventTurnStep(raw jsontext.Value) (deepSeekHarnessTurnStep, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, errors.New("step data is not an object")
	}
	turn, err := deepSeekHarnessRequiredSafeInt(fields, "turn", true)
	if err != nil {
		return deepSeekHarnessTurnStep{}, err
	}
	step, err := deepSeekHarnessRequiredSafeInt(fields, "step", true)
	if err != nil {
		return deepSeekHarnessTurnStep{}, err
	}
	return deepSeekHarnessTurnStep{Turn: turn, Step: step}, nil
}

func deepSeekHarnessToolCallData(
	raw jsontext.Value,
) (deepSeekHarnessTurnStep, string, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, "", errors.New("tool call data is not an object")
	}
	key, err := deepSeekHarnessEventTurnStep(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, "", err
	}
	callID, callIDErr := deepSeekHarnessRequiredStrictString(fields, "callId")
	name, nameErr := deepSeekHarnessRequiredString(fields, "name")
	_, argumentsErr := deepSeekHarnessRequiredString(fields, "arguments")
	if callIDErr != nil || nameErr != nil || argumentsErr != nil || callID == "" || name == "" {
		return deepSeekHarnessTurnStep{}, "", errors.New("tool call data is invalid")
	}
	return key, callID, nil
}

func deepSeekHarnessTurnEndKind(raw jsontext.Value) (string, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return "", errors.New("turn end data is not an object")
	}
	if _, err := deepSeekHarnessRequiredSafeInt(fields, "turn", true); err != nil {
		return "", err
	}
	reason, err := decodeDeepSeekHarnessObject(fields["reason"])
	if err != nil {
		return "", errors.New("turn end reason is not an object")
	}
	kind, err := deepSeekHarnessRequiredString(reason, "kind")
	if err != nil {
		return "", err
	}
	if kind == "" {
		return "", errors.New("turn end reason has empty kind")
	}
	return kind, nil
}

func deepSeekHarnessRequestModel(raw jsontext.Value) (string, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return "", errors.New("request header data is not an object")
	}
	header, err := decodeDeepSeekHarnessObject(fields["header"])
	if err != nil {
		return "", errors.New("request header snapshot is not an object")
	}
	config, err := decodeDeepSeekHarnessObject(header["config"])
	if err != nil {
		return "", errors.New("request config is not an object")
	}
	model, err := deepSeekHarnessRequiredString(config, "model")
	if err != nil || model == "" {
		return "", errors.New("request config has invalid model")
	}
	if provider, err := deepSeekHarnessRequiredString(config, "provider"); err != nil || provider == "" {
		return "", errors.New("request config has invalid provider")
	}
	return model, nil
}

func deepSeekHarnessChunkData(raw jsontext.Value) (
	deepSeekHarnessTurnStep, jsontext.Value, error,
) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, nil, errors.New("chunk data is not an object")
	}
	key, err := deepSeekHarnessEventTurnStep(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, nil, err
	}
	chunk, ok := fields["chunk"]
	if !ok {
		return deepSeekHarnessTurnStep{}, nil, errors.New("chunk data has no chunk")
	}
	return key, chunk, nil
}

func deepSeekHarnessAssistantData(raw jsontext.Value) (
	deepSeekHarnessTurnStep, jsontext.Value, *deepSeekHarnessUsage, error,
) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, nil, nil, errors.New("assistant data is not an object")
	}
	key, err := deepSeekHarnessEventTurnStep(raw)
	if err != nil {
		return deepSeekHarnessTurnStep{}, nil, nil, err
	}
	message, ok := fields["message"]
	if !ok {
		return deepSeekHarnessTurnStep{}, nil, nil, errors.New("assistant data has no message")
	}
	var usage *deepSeekHarnessUsage
	if rawUsage, ok := fields["usage"]; ok {
		parsed, err := parseDeepSeekHarnessUsage(rawUsage)
		if err != nil {
			return deepSeekHarnessTurnStep{}, nil, nil, err
		}
		usage = &parsed
	}
	return key, message, usage, nil
}

// deepSeekHarnessEmbeddedAssistantStream reads the generation-2+ assistant
// message stream envelope for settlement facts Agentsview renders: the usage
// fallback when the outer data omits it, and the terminal finish reason.
func deepSeekHarnessEmbeddedAssistantStream(raw jsontext.Value) (
	*deepSeekHarnessUsage, string, error,
) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return nil, "", errors.New("assistant data is not an object")
	}
	rawStream, ok := fields["stream"]
	if !ok {
		return nil, "", nil
	}
	var stream []jsontext.Value
	if err := jsonutil.Unmarshal(rawStream, &stream); err != nil {
		return nil, "", errors.New("assistant stream is not an array")
	}
	var usage *deepSeekHarnessUsage
	stopReason := ""
	for _, rawItem := range stream {
		item, err := decodeDeepSeekHarnessObject(rawItem)
		if err != nil {
			return nil, "", errors.New("assistant stream item is not an object")
		}
		rawChunk, ok := item["chunk"]
		if !ok {
			continue
		}
		chunk, err := decodeDeepSeekHarnessObject(rawChunk)
		if err != nil {
			return nil, "", errors.New("assistant stream chunk is not an object")
		}
		chunkType, err := deepSeekHarnessRequiredString(chunk, "type")
		if err != nil {
			return nil, "", err
		}
		switch chunkType {
		case "usage":
			rawUsage, ok := chunk["usage"]
			if !ok {
				return nil, "", errors.New("assistant stream usage has no usage")
			}
			parsed, err := parseDeepSeekHarnessUsage(rawUsage)
			if err != nil {
				return nil, "", err
			}
			usage = &parsed
		case "finish":
			rawReason, ok := chunk["reason"]
			if !ok {
				return nil, "", errors.New("assistant stream finish has no reason")
			}
			reason, err := decodeDeepSeekHarnessObject(rawReason)
			if err != nil {
				return nil, "", errors.New("assistant stream finish reason is not an object")
			}
			kind, err := deepSeekHarnessRequiredString(reason, "kind")
			if err != nil || kind == "" {
				return nil, "", errors.New("assistant stream finish reason has no kind")
			}
			stopReason = kind
		}
	}
	return usage, stopReason, nil
}

func deepSeekHarnessUserMessage(event deepSeekHarnessEvent) (parser.ParsedMessage, error) {
	envelope, err := deepSeekHarnessMessageEnvelope(event.Data, "user")
	if err != nil {
		return parser.ParsedMessage{}, err
	}
	parsed, err := parseDeepSeekHarnessContent(envelope.Content, event.Time, false)
	if err != nil {
		return parser.ParsedMessage{}, err
	}
	parsed.Role = parser.RoleUser
	parsed.IsSystem = envelope.SourceKind != "user"
	parsed.SourceType = envelope.SourceKind
	parsed.SourceUUID = envelope.ID
	return parsed, nil
}

func deepSeekHarnessSystemMessage(event deepSeekHarnessEvent) (parser.ParsedMessage, error) {
	fields, err := decodeDeepSeekHarnessObject(event.Data)
	if err != nil {
		return parser.ParsedMessage{}, errors.New("system message data is not an object")
	}
	rawMessage, ok := fields["message"]
	if !ok {
		return parser.ParsedMessage{}, errors.New("system message data has no message")
	}
	role := "system"
	if event.Type == "developer/message" {
		role = "developer"
	}
	envelope, err := deepSeekHarnessMessageEnvelope(rawMessage, role)
	if err != nil {
		return parser.ParsedMessage{}, err
	}
	parsed, err := parseDeepSeekHarnessContent(envelope.Content, event.Time, role == "developer")
	if err != nil {
		return parser.ParsedMessage{}, err
	}
	parsed.Role = parser.RoleSystem
	parsed.IsSystem = true
	parsed.SourceType = envelope.SourceKind
	parsed.SourceUUID = envelope.ID
	return parsed, nil
}

func deepSeekHarnessAssistantMessage(
	raw jsontext.Value, eventTime int64,
) (parser.ParsedMessage, string, error) {
	envelope, err := deepSeekHarnessMessageEnvelope(raw, "assistant")
	if err != nil {
		return parser.ParsedMessage{}, "", err
	}
	if envelope.SourceKind != "model" {
		return parser.ParsedMessage{}, "", errors.New("assistant source is not model")
	}
	parsed, err := parseDeepSeekHarnessContent(envelope.Content, eventTime, false)
	if err != nil {
		return parser.ParsedMessage{}, "", err
	}
	parsed.Role = parser.RoleAssistant
	parsed.Model = envelope.Model
	parsed.SourceUUID = envelope.ID
	return parsed, envelope.Model, nil
}

// deepSeekHarnessEnvelope is a validated Harness message envelope. ID is the
// native message identity, which Harness keeps across every representation
// of the message, including generation migrations.
type deepSeekHarnessEnvelope struct {
	ID         string
	Content    jsontext.Value
	SourceKind string
	Model      string
}

func deepSeekHarnessMessageEnvelope(
	raw jsontext.Value, wantRole string,
) (deepSeekHarnessEnvelope, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return deepSeekHarnessEnvelope{}, errors.New("message is not an object")
	}
	id, err := deepSeekHarnessRequiredStrictString(fields, "id")
	if err != nil || id == "" {
		return deepSeekHarnessEnvelope{}, errors.New("message has invalid id")
	}
	role, err := deepSeekHarnessRequiredString(fields, "role")
	if err != nil || role != wantRole {
		return deepSeekHarnessEnvelope{}, fmt.Errorf("message role is not %q", wantRole)
	}
	content, ok := fields["content"]
	if !ok {
		return deepSeekHarnessEnvelope{}, errors.New("message has no content")
	}
	source, err := decodeDeepSeekHarnessObject(fields["source"])
	if err != nil {
		return deepSeekHarnessEnvelope{}, errors.New("message source is not an object")
	}
	sourceKind, err := deepSeekHarnessRequiredString(source, "kind")
	if err != nil || sourceKind == "" {
		return deepSeekHarnessEnvelope{}, errors.New("message source has invalid kind")
	}
	model := ""
	if sourceKind == "model" {
		model, err = deepSeekHarnessRequiredString(source, "model")
		if err != nil || model == "" {
			return deepSeekHarnessEnvelope{}, errors.New("model message source has invalid model")
		}
		if provider, err := deepSeekHarnessRequiredString(source, "provider"); err != nil || provider == "" {
			return deepSeekHarnessEnvelope{}, errors.New("model message source has invalid provider")
		}
	}
	return deepSeekHarnessEnvelope{
		ID: id, Content: content, SourceKind: sourceKind, Model: model,
	}, nil
}

func parseDeepSeekHarnessContent(
	raw jsontext.Value, eventTime int64, allowToolChanges bool,
) (parser.ParsedMessage, error) {
	var blocks []jsontext.Value
	if err := jsonutil.Unmarshal(raw, &blocks); err != nil {
		return parser.ParsedMessage{}, errors.New("message content is not an array")
	}
	parsed := parser.ParsedMessage{Timestamp: time.UnixMilli(eventTime)}
	visible := make([]string, 0)
	thinking := make([]string, 0)
	for _, rawBlock := range blocks {
		fields, err := decodeDeepSeekHarnessObject(rawBlock)
		if err != nil {
			return parser.ParsedMessage{}, errors.New("content block is not an object")
		}
		blockType, err := deepSeekHarnessRequiredString(fields, "type")
		if err != nil {
			return parser.ParsedMessage{}, err
		}
		switch blockType {
		case "text":
			text, err := deepSeekHarnessRequiredString(fields, "text")
			if err != nil {
				return parser.ParsedMessage{}, err
			}
			visible = append(visible, text)
		case "tool-addition", "tool-removal":
			if !allowToolChanges {
				return parser.ParsedMessage{}, deepSeekHarnessUnsupportedError{message: fmt.Sprintf(
					"unsupported content block type %q", blockType,
				)}
			}
			name, err := deepSeekHarnessRequiredString(fields, "toolName")
			if err != nil || name == "" {
				return parser.ParsedMessage{}, errors.New("developer tool change has invalid toolName")
			}
			text := "Tool added: " + name
			if blockType == "tool-removal" {
				text = "Tool removed: " + name
			}
			visible = append(visible, text)
		case "reasoning":
			text, err := deepSeekHarnessRequiredString(fields, "text")
			if err != nil {
				return parser.ParsedMessage{}, err
			}
			thinking = append(thinking, text)
		case "image", "file":
			if _, ok := fields["attachment"]; !ok {
				return parser.ParsedMessage{}, fmt.Errorf("%s block has no attachment", blockType)
			}
			visible = append(visible, "["+blockType+"]")
		case "tool-call":
			id, idErr := deepSeekHarnessRequiredStrictString(fields, "id")
			name, nameErr := deepSeekHarnessRequiredString(fields, "name")
			arguments, argumentsErr := deepSeekHarnessRequiredString(fields, "arguments")
			if idErr != nil || nameErr != nil || argumentsErr != nil || id == "" || name == "" {
				return parser.ParsedMessage{}, errors.New("tool-call block is invalid")
			}
			parsed.ToolCalls = append(parsed.ToolCalls, parser.ParsedToolCall{
				ToolUseID: id, ToolName: name,
				Category:  parser.NormalizeToolCategory(name),
				InputJSON: jsonutil.SanitizeRawJSON(jsontext.Value(arguments)),
			})
		case "tool-result":
			id, err := deepSeekHarnessRequiredStrictString(fields, "toolCallId")
			if err != nil || id == "" {
				return parser.ParsedMessage{}, errors.New("tool-result block has invalid toolCallId")
			}
			content, ok := fields["content"]
			if !ok {
				return parser.ParsedMessage{}, errors.New("tool-result block has no content")
			}
			normalizedContent, err := normalizeDeepSeekHarnessContentImages(content)
			if err != nil {
				return parser.ParsedMessage{}, err
			}
			text, err := deepSeekHarnessContentText(normalizedContent)
			if err != nil {
				return parser.ParsedMessage{}, err
			}
			parsed.ToolResults = append(parsed.ToolResults, parser.ParsedToolResult{
				ToolUseID: id, ContentLength: len(text), ContentRaw: string(normalizedContent),
			})
		default:
			return parser.ParsedMessage{}, deepSeekHarnessUnsupportedError{message: fmt.Sprintf(
				"unsupported content block type %q", blockType,
			)}
		}
	}
	parsed.Content = strings.Join(visible, "\n")
	parsed.ThinkingText = strings.Join(thinking, "\n")
	parsed.HasThinking = parsed.ThinkingText != ""
	parsed.HasToolUse = len(parsed.ToolCalls) > 0
	parsed.ContentLength = len(parsed.Content)
	return parsed, nil
}

func deepSeekHarnessContentText(raw jsontext.Value) (string, error) {
	parsed, err := parseDeepSeekHarnessContent(raw, 0, false)
	if err != nil {
		return "", err
	}
	parts := []string{parsed.Content, parsed.ThinkingText}
	return strings.Trim(strings.Join(parts, "\n"), "\n"), nil
}

func normalizeDeepSeekHarnessContentImages(
	raw jsontext.Value,
) (jsontext.Value, error) {
	var blocks []jsontext.Value
	if err := jsonutil.Unmarshal(raw, &blocks); err != nil {
		return nil, errors.New("message content is not an array")
	}
	normalized := make([]jsontext.Value, 0, len(blocks))
	for _, block := range blocks {
		fields, err := decodeDeepSeekHarnessObject(block)
		if err != nil {
			return nil, errors.New("content block is not an object")
		}
		blockType, err := deepSeekHarnessRequiredString(fields, "type")
		if err != nil {
			return nil, err
		}
		switch blockType {
		case "image", "file":
			if _, ok := fields["attachment"]; !ok {
				return nil, fmt.Errorf("%s block has no attachment", blockType)
			}
			block = jsontext.Value(stringutil.JSONObject(
				[2]string{"text", "[" + blockType + "]"}, [2]string{"type", "text"},
			))
		case "tool-call":
			if _, err := deepSeekHarnessRequiredStrictString(fields, "id"); err != nil {
				return nil, errors.New("tool-call block has invalid id")
			}
		case "tool-result":
			if _, err := deepSeekHarnessRequiredStrictString(fields, "toolCallId"); err != nil {
				return nil, errors.New("tool-result block has invalid toolCallId")
			}
			content, ok := fields["content"]
			if !ok {
				return nil, errors.New("tool-result block has no content")
			}
			nested, err := normalizeDeepSeekHarnessContentImages(content)
			if err != nil {
				return nil, err
			}
			fields["content"] = nested
			block, err = jsonutil.Marshal(fields, json.Deterministic(true))
			if err != nil {
				return nil, fmt.Errorf("encode tool-result block: %w", err)
			}
		}
		normalized = append(normalized, block)
	}
	return jsonutil.Marshal(normalized)
}

func deepSeekHarnessToolResultMessage(event deepSeekHarnessEvent) (parser.ParsedMessage, error) {
	_, message, _, _, err := deepSeekHarnessToolResultData(event)
	return message, err
}

func deepSeekHarnessToolResultData(
	event deepSeekHarnessEvent,
) (deepSeekHarnessTurnStep, parser.ParsedMessage, bool, string, error) {
	fields, err := decodeDeepSeekHarnessObject(event.Data)
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result data is not an object")
	}
	key, err := deepSeekHarnessEventTurnStep(event.Data)
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "", err
	}
	rawMessage, ok := fields["message"]
	if !ok {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result data has no message")
	}
	messageFields, err := decodeDeepSeekHarnessObject(rawMessage)
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "", err
	}
	role := "user"
	messageRole, err := deepSeekHarnessRequiredString(messageFields, "role")
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "", err
	}
	if messageRole == "tool" {
		role = "tool"
	}
	envelope, err := deepSeekHarnessMessageEnvelope(rawMessage, role)
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "", err
	}
	content := envelope.Content
	if envelope.SourceKind != "tool" {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result message source is not tool")
	}
	sourceFields, err := decodeDeepSeekHarnessObject(messageFields["source"])
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result source is not an object")
	}
	sourceCallID, err := deepSeekHarnessRequiredStrictString(sourceFields, "callId")
	if err != nil || sourceCallID == "" {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result source has invalid callId")
	}
	if role == "tool" {
		if _, err := deepSeekHarnessRequiredStrictString(messageFields, "toolCallId"); err != nil {
			return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
				errors.New("tool result has invalid toolCallId")
		}
		block := map[string]any{"type": "tool-result", "toolCallId": messageFields["toolCallId"], "content": content}
		if rawIsError, ok := messageFields["isError"]; ok {
			block["isError"] = rawIsError
		}
		content, err = jsonutil.Marshal([]any{block})
		if err != nil {
			return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
				fmt.Errorf("encode tool result content: %w", err)
		}
	}
	var rawBlocks []jsontext.Value
	if err := jsonutil.Unmarshal(content, &rawBlocks); err != nil || len(rawBlocks) != 1 {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result content must contain exactly one block")
	}
	blockFields, err := decodeDeepSeekHarnessObject(rawBlocks[0])
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result content block is not an object")
	}
	isError := false
	if rawIsError, ok := blockFields["isError"]; ok {
		if err := jsonutil.Unmarshal(rawIsError, &isError); err != nil || (role == "tool" && string(rawIsError) == "null") {
			return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
				errors.New("tool result isError is not a boolean")
		}
	}
	errorCode := ""
	if rawError, ok := fields["error"]; ok {
		errorFields, err := decodeDeepSeekHarnessObject(rawError)
		if err != nil {
			return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
				errors.New("tool result error is not an object")
		}
		name, nameErr := deepSeekHarnessRequiredString(errorFields, "name")
		code, codeErr := deepSeekHarnessRequiredString(errorFields, "code")
		if nameErr != nil || codeErr != nil || name == "" || code == "" {
			return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
				errors.New("tool result error is invalid")
		}
		errorCode = code
	}
	parsed, err := parseDeepSeekHarnessContent(content, event.Time, false)
	if err != nil {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "", err
	}
	if len(parsed.ToolResults) != 1 || parsed.ToolResults[0].ToolUseID != sourceCallID {
		return deepSeekHarnessTurnStep{}, parser.ParsedMessage{}, false, "",
			errors.New("tool result call id does not match its source")
	}
	parsed.Role = parser.RoleUser
	parsed.IsSystem = true
	parsed.Content = ""
	parsed.ContentLength = 0
	parsed.SourceType = "tool"
	parsed.SourceUUID = envelope.ID
	return key, parsed, isError, errorCode, nil
}

func deepSeekHarnessMessageVisible(message parser.ParsedMessage) bool {
	return message.Content != "" || message.ThinkingText != "" ||
		len(message.ToolCalls) > 0 || len(message.ToolResults) > 0
}

func parseDeepSeekHarnessUsage(raw jsontext.Value) (deepSeekHarnessUsage, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return deepSeekHarnessUsage{}, errors.New("token usage is not an object")
	}
	input, err := deepSeekHarnessRequiredSafeInt(fields, "inputTokens", true)
	if err != nil {
		return deepSeekHarnessUsage{}, err
	}
	output, err := deepSeekHarnessRequiredSafeInt(fields, "outputTokens", true)
	if err != nil {
		return deepSeekHarnessUsage{}, err
	}
	usage := deepSeekHarnessUsage{
		InputTokens: int(input), OutputTokens: int(output),
	}
	optional := []struct {
		key    string
		target *int
	}{
		{"cacheReadTokens", &usage.CacheReadTokens},
		{"cacheWriteTokens", &usage.CacheWriteTokens},
		{"reasoningTokens", &usage.ReasoningTokens},
	}
	for _, field := range optional {
		if _, ok := fields[field.key]; !ok {
			continue
		}
		value, err := deepSeekHarnessRequiredSafeInt(fields, field.key, true)
		if err != nil {
			return deepSeekHarnessUsage{}, err
		}
		*field.target = int(value)
	}
	return usage, nil
}

func deepSeekHarnessCompactionUsage(
	raw jsontext.Value,
) (string, *deepSeekHarnessUsage, error) {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return "", nil, errors.New("compaction summary data is not an object")
	}
	compactionID, err := deepSeekHarnessRequiredStrictString(fields, "compactionId")
	if err != nil || compactionID == "" {
		return "", nil, errors.New("compaction summary has invalid compactionId")
	}
	provider, err := deepSeekHarnessRequiredString(fields, "provider")
	if err != nil || provider == "" {
		return "", nil, errors.New("compaction summary has invalid provider")
	}
	model, err := deepSeekHarnessRequiredString(fields, "model")
	if err != nil || model == "" {
		return "", nil, errors.New("compaction summary has invalid model")
	}
	if summary, ok := fields["summary"]; !ok {
		return "", nil, errors.New("compaction summary has no summary content")
	} else if _, err := parseDeepSeekHarnessContent(summary, 0, false); err != nil {
		return "", nil, fmt.Errorf("compaction summary content: %w", err)
	}
	rangeFields, err := decodeDeepSeekHarnessObject(fields["shadowedRange"])
	if err != nil {
		return "", nil, errors.New("compaction summary has invalid shadowedRange")
	}
	start, err := deepSeekHarnessRequiredSafeInt(rangeFields, "start", true)
	if err != nil {
		return "", nil, fmt.Errorf("compaction summary shadowedRange: %w", err)
	}
	end, err := deepSeekHarnessRequiredSafeInt(rangeFields, "end", true)
	if err != nil {
		return "", nil, errors.New("compaction summary has invalid shadowedRange end")
	}
	shadowedSeqs, err := deepSeekHarnessSafeIntArray(fields["shadowedSeqs"], true)
	if err != nil || len(shadowedSeqs) == 0 ||
		shadowedSeqs[0] != start || shadowedSeqs[len(shadowedSeqs)-1] != end {
		return "", nil, errors.New("compaction summary has invalid shadowedSeqs")
	}
	if _, err := deepSeekHarnessRequiredSafeInt(fields, "shadowedTokenCount", true); err != nil {
		return "", nil, fmt.Errorf("compaction summary: %w", err)
	}
	rawOutput, hasRawOutput := fields["rawOutput"]
	if hasRawOutput {
		if _, err := parseDeepSeekHarnessContent(rawOutput, 0, false); err != nil {
			return "", nil, fmt.Errorf("compaction summary raw output: %w", err)
		}
	}
	if rawCall, ok := fields["llmStreamCall"]; ok {
		if string(rawCall) != "true" {
			return "", nil, errors.New("compaction summary has invalid llmStreamCall")
		}
		if !hasRawOutput {
			return "", nil, errors.New("compaction summary llmStreamCall has no rawOutput")
		}
	}
	if rawMaxTokens, ok := fields["maxTokens"]; ok {
		if _, err := deepSeekHarnessRequiredSafeInt(
			map[string]jsontext.Value{"maxTokens": rawMaxTokens}, "maxTokens", true,
		); err != nil {
			return "", nil, fmt.Errorf("compaction summary: %w", err)
		}
	}
	rawUsage, ok := fields["usage"]
	if !ok {
		return model, nil, nil
	}
	usage, err := parseDeepSeekHarnessUsage(rawUsage)
	if err != nil {
		return "", nil, fmt.Errorf("compaction summary usage: %w", err)
	}
	return model, &usage, nil
}

func deepSeekHarnessApplyUsage(
	message parser.ParsedMessage, usage *deepSeekHarnessUsage, model string,
) parser.ParsedMessage {
	message.Model = parser.FirstNonEmptyJSONLString(message.Model, model)
	message.ContextTokens = usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
	message.OutputTokens = usage.OutputTokens
	message.HasContextTokens = true
	message.HasOutputTokens = true
	message.TokenPresenceKnown = true
	return message
}

func applyDeepSeekHarnessChunk(
	response *deepSeekHarnessResponse, raw jsontext.Value, eventTime int64,
) error {
	fields, err := decodeDeepSeekHarnessObject(raw)
	if err != nil {
		return errors.New("stream chunk is not an object")
	}
	chunkType, err := deepSeekHarnessRequiredString(fields, "type")
	if err != nil {
		return err
	}
	blockFor := func(index int64) *deepSeekHarnessBlockState {
		block := response.Blocks[index]
		if block == nil {
			block = &deepSeekHarnessBlockState{}
			response.Blocks[index] = block
		}
		return block
	}
	switch chunkType {
	case "block-start":
		index, err := deepSeekHarnessRequiredSafeInt(fields, "index", true)
		if err != nil {
			return err
		}
		blockType, err := deepSeekHarnessRequiredString(fields, "blockType")
		if err != nil {
			return err
		}
		switch blockType {
		case "text", "reasoning", "image", "tool-call", "tool-result":
		default:
			return deepSeekHarnessUnsupportedError{message: fmt.Sprintf(
				"unsupported content block type %q", blockType,
			)}
		}
		blockFor(index).BlockType = blockType
	case "text-delta", "reasoning-delta":
		index, err := deepSeekHarnessRequiredSafeInt(fields, "index", true)
		if err != nil {
			return err
		}
		text, err := deepSeekHarnessRequiredString(fields, "text")
		if err != nil {
			return err
		}
		block := blockFor(index)
		if chunkType == "text-delta" {
			block.BlockType = "text"
		} else {
			block.BlockType = "reasoning"
		}
		block.Text.WriteString(text)
	case "tool-call-delta":
		index, err := deepSeekHarnessRequiredSafeInt(fields, "index", true)
		if err != nil {
			return err
		}
		id, err := deepSeekHarnessRequiredStrictString(fields, "id")
		if err != nil || id == "" {
			return errors.New("tool-call delta has invalid id")
		}
		arguments, err := deepSeekHarnessRequiredString(fields, "argumentsDelta")
		if err != nil {
			return err
		}
		block := blockFor(index)
		block.BlockType, block.ToolCallID = "tool-call", id
		if rawName, ok := fields["name"]; ok {
			block.ToolName, err = deepSeekHarnessString(rawName)
			if err != nil {
				return errors.New("tool-call delta has invalid name")
			}
		}
		block.Arguments.WriteString(arguments)
	case "block-end":
		index, err := deepSeekHarnessRequiredSafeInt(fields, "index", true)
		if err != nil {
			return err
		}
		completed, ok := fields["block"]
		if !ok {
			return errors.New("block-end has no block")
		}
		if _, err := parseDeepSeekHarnessContent(jsontext.Value("["+string(completed)+"]"), eventTime, false); err != nil {
			return err
		}
		blockFor(index).CompletedBlock = append(jsontext.Value(nil), completed...)
	case "usage":
		rawUsage, ok := fields["usage"]
		if !ok {
			return errors.New("usage chunk has no usage")
		}
		usage, err := parseDeepSeekHarnessUsage(rawUsage)
		if err != nil {
			return err
		}
		response.ChunkUsage = &usage
		response.UsageTime = eventTime
	case "finish":
		reason, err := decodeDeepSeekHarnessObject(fields["reason"])
		if err != nil {
			return errors.New("finish chunk reason is not an object")
		}
		kind, err := deepSeekHarnessRequiredString(reason, "kind")
		if err != nil {
			return err
		}
		if kind == "" {
			return errors.New("finish chunk reason has empty kind")
		}
		response.StopReason = kind
	default:
		return deepSeekHarnessUnsupportedError{message: fmt.Sprintf(
			"unsupported stream chunk type %q", chunkType,
		)}
	}
	return nil
}

func buildDeepSeekHarnessPartialMessage(
	response *deepSeekHarnessResponse,
) (parser.ParsedMessage, error) {
	indexes := make([]int64, 0, len(response.Blocks))
	for index := range response.Blocks {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	blocks := make([]jsontext.Value, 0, len(indexes))
	for _, index := range indexes {
		block := response.Blocks[index]
		if block == nil {
			continue
		}
		if len(block.CompletedBlock) > 0 {
			blocks = append(blocks, block.CompletedBlock)
			continue
		}
		var value any
		switch block.BlockType {
		case "text":
			value = map[string]any{"type": "text", "text": block.Text.String()}
		case "reasoning":
			value = map[string]any{"type": "reasoning", "text": block.Text.String()}
		case "tool-call":
			if block.ToolCallID == "" || block.ToolName == "" {
				continue
			}
			value = map[string]any{
				"type": "tool-call", "id": block.ToolCallID,
				"name": block.ToolName, "arguments": block.Arguments.String(),
			}
		default:
			continue
		}
		encoded, err := jsonutil.Marshal(value)
		if err != nil {
			return parser.ParsedMessage{}, fmt.Errorf("encode streamed block: %w", err)
		}
		blocks = append(blocks, encoded)
	}
	encoded, err := jsonutil.Marshal(blocks)
	if err != nil {
		return parser.ParsedMessage{}, fmt.Errorf("encode streamed blocks: %w", err)
	}
	message, err := parseDeepSeekHarnessContent(encoded, response.FirstChunkTime, false)
	if err != nil {
		return parser.ParsedMessage{}, err
	}
	message.Role = parser.RoleAssistant
	message.Model = response.RequestModel
	message.StopReason = response.StopReason
	return message, nil
}
