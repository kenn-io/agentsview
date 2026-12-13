package ingest

import (
	"slices"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/signals"
)

var secretScanBytes atomic.Int64

// SecretScanBytes returns the total content bytes scanned by shared ingestion.
func SecretScanBytes() int64 {
	return secretScanBytes.Load()
}

// ComputeSignalsAndSecrets derives aggregate signals and definite findings
// from the same retained message graph.
func ComputeSignalsAndSecrets(
	session db.Session, messages []db.Message,
) (db.SessionSignalUpdate, []db.SecretFinding) {
	return withSecretScan(session, messages, func() db.SessionSignalUpdate {
		return ComputeSignalsFromMessages(session, messages)
	})
}

// ComputeSignalsAndSecretsWithContentFailures uses precomputed staged result
// failures when placeholder content cannot carry the verdict.
func ComputeSignalsAndSecretsWithContentFailures(
	session db.Session, messages []db.Message, failures map[string]db.StagedToolVerdict,
) (db.SessionSignalUpdate, []db.SecretFinding) {
	return withSecretScan(session, messages, func() db.SessionSignalUpdate {
		return ComputeSignalsFromMessagesWithContentFailures(
			session, messages, failures,
		)
	})
}

// withSecretScan runs the definite secret scan and adds the leak count to the
// update computeSignals returns. On a session with parallelMinBytes of content
// or more, the scan runs while computeSignals does: both only read messages,
// and with large tool output each takes about as long as the other.
func withSecretScan(
	session db.Session, messages []db.Message,
	computeSignals func() db.SessionSignalUpdate,
) (db.SessionSignalUpdate, []db.SecretFinding) {
	var findings []db.SecretFinding
	var leak int
	scan := func() {
		findings, leak = ScanSecretsFromMessages(
			session, messages, secrets.ScanDefinite,
		)
	}
	var update db.SessionSignalUpdate
	if sessionContentBytes(messages) < parallelMinBytes {
		update = computeSignals()
		scan()
	} else {
		done := make(chan struct{})
		go func() {
			defer close(done)
			scan()
		}()
		update = computeSignals()
		<-done
	}
	update.SecretLeakCount = leak
	update.SecretsRulesVersion = secrets.DefiniteRulesVersion()
	return update, findings
}

// sessionContentBytes totals the text ScanSecretsFromMessages reads.
func sessionContentBytes(messages []db.Message) int {
	total := 0
	for _, message := range messages {
		total += len(message.Content)
		for _, call := range message.ToolCalls {
			total += len(call.InputJSON) + len(call.ResultContent)
			for _, event := range call.ResultEvents {
				total += len(event.Content)
			}
		}
	}
	return total
}

// ComputeSignalsFromMessages derives session signals from normalized rows.
func ComputeSignalsFromMessages(
	session db.Session, messages []db.Message,
) db.SessionSignalUpdate {
	return ComputeSignalsFromToolRows(
		session, messages, ExtractToolCallRows(messages),
	)
}

// ComputeSignalsFromMessagesWithContentFailures derives signals using staged
// content-failure verdicts.
func ComputeSignalsFromMessagesWithContentFailures(
	session db.Session, messages []db.Message, failures map[string]db.StagedToolVerdict,
) db.SessionSignalUpdate {
	rows := ExtractToolCallRows(messages)
	PatchToolCallRowsWithContentFailures(rows, messages, failures)
	return ComputeSignalsFromToolRows(session, messages, rows)
}

// PatchToolCallRowsWithContentFailures applies staged verdicts to matching
// occurrence-qualified calls whose event status does not already decide them.
func PatchToolCallRowsWithContentFailures(
	rows []signals.ToolCallRow, messages []db.Message,
	failures map[string]db.StagedToolVerdict,
) {
	if len(failures) == 0 {
		return
	}
	index := 0
	occurrences := make(map[string]int)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			occurrence := occurrences[call.ToolUseID]
			occurrences[call.ToolUseID] = occurrence + 1
			if IsCodeModeEdit(message, call) {
				continue
			}
			if index >= len(rows) {
				return
			}
			if verdict, ok := failures[db.StagedToolCallKey(call.ToolUseID, occurrence)]; ok {
				rows[index].ContentFailure = verdict.Failure
				rows[index].ContentFailureKnown = true
				rows[index].ContentOutcome = signals.ToolOutcome(verdict.Outcome)
			}
			index++
		}
	}
}

// ComputeSignalsFromToolRows derives the complete aggregate signal update.
func ComputeSignalsFromToolRows(
	session db.Session, messages []db.Message, rows []signals.ToolCallRow,
) db.SessionSignalUpdate {
	CacheContentFailures(rows)
	heuristics := signals.AnalyzeHeuristics(signals.HeuristicInput{
		Messages: ExtractHeuristicMessages(messages), ToolRows: rows,
	})
	contextTokens := ExtractContextTokens(messages)
	boundaries := ExtractCompactBoundaryOrdinals(messages)
	model := ExtractMostCommonModel(messages)
	lastRole, _ := ExtractLastMessageRole(messages)
	toolHealth := signals.ComputeToolHealth(rows)
	contextPressure := signals.ComputeContextPressure(
		contextTokens, session.PeakContextTokens, model,
	)
	compactionCount := 0
	if len(boundaries) > 0 {
		compactionCount = len(boundaries)
	} else if parser.AgentType(session.Agent).HasConversationContext() {
		compactionCount = contextPressure.CompactionCount
	}
	ordinalRows := make([]signals.ToolCallOrdinal, 0, len(rows))
	for _, row := range rows {
		ordinalRows = append(ordinalRows, signals.ToolCallOrdinal{
			MessageOrdinal: row.MessageOrdinal, ToolName: row.ToolName,
		})
	}
	midTaskCount := signals.CountMidTaskCompactions(boundaries, ordinalRows)
	finalStreak := ComputeFinalStreak(rows)
	hasContextData := session.HasPeakContextTokens
	if !hasContextData {
		for _, row := range contextTokens {
			if row.HasContextTokens {
				hasContextData = true
				break
			}
		}
	}
	update := db.SessionSignalUpdate{
		ToolFailureSignalCount: toolHealth.FailureSignalCount,
		ToolRetryCount:         toolHealth.RetryCount,
		EditChurnCount:         toolHealth.EditChurnCount,
		ConsecutiveFailureMax:  toolHealth.ConsecutiveFailureMax,
		EndedWithRole:          lastRole, FinalFailureStreak: finalStreak,
		CompactionCount:        compactionCount,
		MidTaskCompactionCount: midTaskCount,
		ContextPressureMax:     contextPressure.PressureMax,
		HasToolCalls:           len(rows) > 0, HasContextData: hasContextData,
		QualitySignals: db.QualitySignals{
			Version:                     db.CurrentQualitySignalVersion,
			ShortPromptCount:            heuristics.ShortPromptCount,
			UnstructuredStart:           heuristics.UnstructuredStart,
			MissingSuccessCriteriaCount: heuristics.MissingSuccessCriteriaCount,
			MissingVerificationCount:    heuristics.MissingVerificationCount,
			DuplicatePromptCount:        heuristics.DuplicatePromptCount,
			NoCodeContextCount:          heuristics.NoCodeContextCount,
			RunawayToolLoopCount:        heuristics.RunawayToolLoopCount,
		},
	}
	update.ToolObservations = ComputeToolObservations(session, rows)
	return RefreshSignalRecencyAt(session, messages, update, time.Now())
}

// CacheContentFailures classifies each row's result content once. The
// heuristics, tool health, sequence, and final-streak detectors each ask
// IsFailure, and a large Bash output would otherwise be scanned by every one.
func CacheContentFailures(rows []signals.ToolCallRow) {
	forEachLarge(len(rows), func(i int) int { return len(rows[i].ResultContent) }, func(i int) {
		if rows[i].EventStatus == "" && !rows[i].ContentFailureKnown {
			rows[i].ContentFailure = signals.IsFailure(rows[i])
			rows[i].ContentFailureKnown = true
		}
	})
}

// ComputeToolObservations derives only call outcomes and sequence endings.
func ComputeToolObservations(session db.Session, rows []signals.ToolCallRow) []db.ToolObservation {
	complete := parser.TerminationComplete(session.TerminationStatus)
	extracted := signals.ExtractToolSequences(rows, complete)
	observations := make([]db.ToolObservation, len(extracted.Calls))
	for i, call := range extracted.Calls {
		observations[i] = db.ToolObservation{MessageOrdinal: call.MessageOrdinal, CallIndex: call.CallIndex, Outcome: string(call.Outcome), Repeat: string(call.Repeat)}
	}
	for _, sequence := range extracted.Sequences {
		ending := string(sequence.Ending)
		observations[sequence.Start].SequenceEnding = &ending
	}
	return observations
}

// RefreshSignalRecencyAt settles only clock-derived state using the same stable
// signal counters and retained transcript. It does not rescan secrets or tools.
func RefreshSignalRecencyAt(session db.Session, messages []db.Message, update db.SessionSignalUpdate, now time.Time) db.SessionSignalUpdate {
	var lastActivity time.Time
	if session.EndedAt != nil {
		lastActivity, _ = time.Parse(time.RFC3339Nano, *session.EndedAt)
	}
	lastRole, lastContent := ExtractLastMessageRole(messages)
	outcome := signals.ClassifyOutcomeAt(signals.OutcomeInput{
		IsAutomated: session.IsAutomated, MessageCount: session.MessageCount,
		EndedWithRole: lastRole, FinalFailureStreak: update.FinalFailureStreak,
		LastAssistantText: lastContent, LastActivity: lastActivity,
	}, now)
	q := update.QualitySignals
	score := signals.ComputeHealthScore(signals.ScoreInput{
		Outcome: outcome.Outcome, OutcomeConfidence: outcome.Confidence,
		HasToolCalls: update.HasToolCalls, FailureSignalCount: update.ToolFailureSignalCount,
		RetryCount: update.ToolRetryCount, EditChurnCount: update.EditChurnCount,
		ConsecutiveFailMax: update.ConsecutiveFailureMax, HasContextData: update.HasContextData,
		CompactionCount: update.CompactionCount, MidTaskCompactionCount: update.MidTaskCompactionCount,
		PressureMax: update.ContextPressureMax, Heuristics: signals.HeuristicSignals{
			ShortPromptCount: q.ShortPromptCount, UnstructuredStart: q.UnstructuredStart,
			MissingSuccessCriteriaCount: q.MissingSuccessCriteriaCount, MissingVerificationCount: q.MissingVerificationCount,
			DuplicatePromptCount: q.DuplicatePromptCount, NoCodeContextCount: q.NoCodeContextCount,
			RunawayToolLoopCount: q.RunawayToolLoopCount,
		},
	})
	update.Outcome, update.OutcomeConfidence = outcome.Outcome, outcome.Confidence
	update.SignalsPendingSince = nil
	if outcome.IsRecent {
		pending := now.UTC().Format(time.RFC3339)
		update.SignalsPendingSince = &pending
	}
	update.HealthScore, update.HealthGrade = score.Score, nil
	if score.Grade != "" {
		update.HealthGrade = &score.Grade
	}
	return update
}

// IsCodeModeEdit identifies a per-file display row added to an exec call.
func IsCodeModeEdit(message db.Message, call db.ToolCall) bool {
	return call.ToolName == "apply_patch" && call.ToolUseID != "" && len(message.ToolCalls) > 0 &&
		message.ToolCalls[0].ToolName == "exec" && message.ToolCalls[0].ToolUseID == call.ToolUseID
}

// ExtractToolCallRows builds the signal analyzer input from normalized calls.
func ExtractToolCallRows(messages []db.Message) []signals.ToolCallRow {
	rows := make([]signals.ToolCallRow, 0)
	for _, message := range messages {
		for callIndex, call := range message.ToolCalls {
			if IsCodeModeEdit(message, call) {
				continue
			}
			db.RestoreToolCallResultContent(&call)
			status := ""
			if count := len(call.ResultEvents); count > 0 {
				status = call.ResultEvents[count-1].Status
			}
			rows = append(rows, signals.ToolCallRow{
				ToolName: call.ToolName, Category: call.Category,
				InputJSON: call.InputJSON, ResultContent: call.ResultContent,
				FilePath:       call.FilePath,
				MessageOrdinal: message.Ordinal, CallIndex: db.ResolvedToolCallIndex(callIndex, call),
				ToolUseID: call.ToolUseID, ResultContentLength: call.ResultContentLength,
				EventStatus:          status,
				ResultContentUnknown: ToolResultContentUnknown(call),
			})
		}
	}
	return rows
}

// ComputeFinalStreak returns the trailing consecutive tool-failure count.
func ComputeFinalStreak(rows []signals.ToolCallRow) int {
	streak := 0
	for _, row := range slices.Backward(rows) {
		if !signals.IsFailure(row) {
			break
		}
		streak++
	}
	return streak
}

// ScanSecretsFromMessages detects secrets in normalized retained content.
func ScanSecretsFromMessages(
	_ db.Session, messages []db.Message,
	scan func(string) []secrets.Match,
) (findings []db.SecretFinding, definiteCount int) {
	type scanItem struct {
		sessionID, location   string
		ordinal               int
		callIndex, eventIndex *int
		content               string
	}
	var items []scanItem
	for _, message := range messages {
		items = append(items, scanItem{message.SessionID, "message", message.Ordinal, nil, nil, message.Content})
		seenCalls := make(map[string]bool, len(message.ToolCalls))
		for callIndex, call := range message.ToolCalls {
			resolvedCallIndex := db.ResolvedToolCallIndex(callIndex, call)
			// Skip the input of a patch row sharing an earlier row's
			// ToolUseID, so one provider call's patch is not counted once
			// per file.
			if call.ToolName != "apply_patch" || !seenCalls[call.ToolUseID] {
				items = append(items, scanItem{message.SessionID, "tool_input", message.Ordinal, &resolvedCallIndex, nil, call.InputJSON})
			}
			seenCalls[call.ToolUseID] = call.ToolUseID != ""
			if len(call.ResultEvents) > 0 {
				for eventIndex, event := range call.ResultEvents {
					items = append(items, scanItem{
						message.SessionID, "tool_result_event", message.Ordinal,
						&resolvedCallIndex, &eventIndex, event.Content,
					})
				}
			} else {
				items = append(items, scanItem{message.SessionID, "tool_result", message.Ordinal, &resolvedCallIndex, nil, call.ResultContent})
			}
		}
	}
	matches := make([][]secrets.Match, len(items))
	forEachLarge(len(items), func(i int) int { return len(items[i].content) }, func(i int) {
		matches[i] = scan(items[i].content)
	})
	findings = make([]db.SecretFinding, 0)
	for i, item := range items {
		secretScanBytes.Add(int64(len(item.content)))
		for _, match := range matches[i] {
			findings = append(findings, db.SecretFinding{
				SessionID: item.sessionID, RuleName: match.Rule,
				Confidence: match.Confidence, LocationKind: item.location,
				MessageOrdinal: item.ordinal, CallIndex: item.callIndex,
				EventIndex: item.eventIndex, MatchStart: match.Start,
				MatchEnd: match.End, MatchIndex: match.Index,
				RedactedMatch: match.Redacted,
				RulesVersion:  secrets.DefiniteRulesVersion(),
			})
			if match.Confidence == secrets.ConfidenceDefinite {
				definiteCount++
			}
		}
	}
	return findings, definiteCount
}

// ExtractHeuristicMessages builds prompt-quality analyzer inputs.
func ExtractHeuristicMessages(messages []db.Message) []signals.HeuristicMessage {
	rows := make([]signals.HeuristicMessage, 0, len(messages))
	for _, message := range messages {
		rows = append(rows, signals.HeuristicMessage{
			Role: message.Role, SourceSubtype: message.SourceSubtype,
			Content: message.Content, IsSystem: message.IsSystem,
			Ordinal: message.Ordinal, Timestamp: message.Timestamp,
		})
	}
	return rows
}

// ExtractContextTokens returns assistant context measurements in order.
func ExtractContextTokens(messages []db.Message) []signals.ContextTokenRow {
	var rows []signals.ContextTokenRow
	for _, message := range messages {
		if message.Role == "assistant" {
			rows = append(rows, signals.ContextTokenRow{
				ContextTokens:    message.ContextTokens,
				HasContextTokens: message.HasContextTokens,
			})
		}
	}
	return rows
}

// ExtractCompactBoundaryOrdinals returns explicit compaction boundaries.
func ExtractCompactBoundaryOrdinals(messages []db.Message) []int {
	var ordinals []int
	for _, message := range messages {
		if message.IsCompactBoundary {
			ordinals = append(ordinals, message.Ordinal)
		}
	}
	return ordinals
}

// ExtractMostCommonModel returns the majority assistant model, with first-seen
// order breaking ties.
func ExtractMostCommonModel(messages []db.Message) string {
	counts := make(map[string]int)
	firstSeen := make(map[string]int)
	for index, message := range messages {
		if message.Role != "assistant" || message.Model == "" {
			continue
		}
		counts[message.Model]++
		if _, exists := firstSeen[message.Model]; !exists {
			firstSeen[message.Model] = index
		}
	}
	best := ""
	bestCount := -1
	for model, count := range counts {
		if count > bestCount ||
			(count == bestCount && firstSeen[model] < firstSeen[best]) {
			best, bestCount = model, count
		}
	}
	return best
}

// ExtractLastMessageRole returns the final visible transcript row.
func ExtractLastMessageRole(messages []db.Message) (role, content string) {
	for _, message := range slices.Backward(messages) {
		if !message.IsSystem && message.SourceSubtype != "tool_result" {
			return message.Role, message.Content
		}
	}
	return "", ""
}
