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
	update, _ := ComputeSignalsFromToolRows(session, messages, db.AllToolCallRows(messages))
	return update
}

// ComputeSignalsFromMessagesWithContentFailures derives signals using staged
// content-failure verdicts.
func ComputeSignalsFromMessagesWithContentFailures(
	session db.Session, messages []db.Message, failures map[string]db.StagedToolVerdict,
) db.SessionSignalUpdate {
	rows := db.AllToolCallRows(messages)
	PatchToolCallRowsWithContentFailures(rows, messages, failures)
	update, _ := ComputeSignalsFromToolRows(session, messages, rows)
	return update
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
			if index >= len(rows) {
				return
			}
			occurrence := occurrences[call.ToolUseID]
			occurrences[call.ToolUseID] = occurrence + 1
			if verdict, ok := failures[db.StagedToolCallKey(call.ToolUseID, occurrence)]; ok {
				rows[index].ContentFailure = verdict.Failure
				rows[index].ContentFailureKnown = true
				rows[index].ContentOutcome = signals.ToolOutcome(verdict.Outcome)
				// Staged rows carry placeholder content, so only the verdict
				// knows that a completed Codex patch result reports a failure.
				if rows[index].EventStatus == "completed" && rows[index].ContentOutcome == signals.ToolOutcomeErrored {
					rows[index].EventStatus = "errored"
				}
			}
			index++
		}
	}
}

// ComputeSignalsFromToolRows returns the aggregate update and the kept rows used to seed incremental state.
func ComputeSignalsFromToolRows(
	session db.Session, messages []db.Message, rows []signals.ToolCallRow,
) (db.SessionSignalUpdate, []signals.ToolCallRow) {
	CacheContentFailures(rows)
	allRows := rows
	rows = db.KeptToolCallRows(rows)
	heuristics := signals.AnalyzeHeuristics(signals.HeuristicInput{
		Messages: ExtractHeuristicMessages(messages), ToolRows: signals.ProviderCalls(rows),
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
	midTaskCount := signals.CountMidTaskCompactions(boundaries, signals.CompactionCallOrdinals(rows))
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
	update.ToolObservations = computeToolObservations(session, rows, allRows)
	return RefreshSignalRecencyAt(session, messages, update, time.Now()), rows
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
	return computeToolObservations(session, db.KeptToolCallRows(rows), rows)
}

func computeToolObservations(session db.Session, rows, allRows []signals.ToolCallRow) []db.ToolObservation {
	complete := parser.TerminationComplete(session.TerminationStatus)
	extracted := signals.ExtractToolSequences(signals.ProviderCalls(rows), complete)
	observations := make([]db.ToolObservation, 0, len(allRows))
	for _, call := range extracted.Calls {
		observations = append(observations, db.ToolObservation{MessageOrdinal: call.MessageOrdinal, CallIndex: call.CallIndex, Outcome: string(call.Outcome), Repeat: string(call.Repeat)})
	}
	for _, sequence := range extracted.Sequences {
		ending := string(sequence.Ending)
		observations[sequence.Start].SequenceEnding = &ending
	}
	// Preserve individual outcomes for calls outside the model's tool sequence.
	for _, row := range allRows {
		if row.SourceSubtype == parser.SourceSubtypeWithdrawn || row.SourceSubtype == parser.SourceSubtypeCodexCommandFailure {
			observations = append(observations, db.ToolObservation{
				MessageOrdinal: row.MessageOrdinal, CallIndex: row.CallIndex,
				Outcome: string(signals.ClassifyToolOutcome(row)), Repeat: string(signals.ToolRepeatNone),
			})
		}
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

// ExtractToolCallRows builds the signal analyzer input from normalized calls.
func ExtractToolCallRows(messages []db.Message) []signals.ToolCallRow {
	return db.ExtractToolCallRows(messages)
}

// ComputeFinalStreak returns the trailing consecutive tool-failure count.
func ComputeFinalStreak(rows []signals.ToolCallRow) int {
	streak := 0
	for _, row := range slices.Backward(signals.ProviderCalls(rows)) {
		if !signals.IsFailure(row) {
			break
		}
		streak++
	}
	return streak
}

// ScanSecretsFromMessages detects secrets in normalized retained content.
// Expanded multi-file patch calls (apply_patch / patch) repeat the full patch
// payload across one row per touched file within a message; duplicate rows
// with identical tool_name, tool_use_id, and payload are scanned once so one
// secret in a multi-file patch is reported and counted once.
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
	type patchPayloadKey struct {
		toolName, toolUseID, content string
	}
	type patchEventKey struct {
		toolName, toolUseID string
		eventIndex          int
		content             string
	}
	var items []scanItem
	for _, message := range messages {
		items = append(items, scanItem{message.SessionID, "message", message.Ordinal, nil, nil, message.Content})
		var seenInput, seenResult map[patchPayloadKey]bool
		var seenEvent map[patchEventKey]bool
		for callIndex, call := range message.ToolCalls {
			resolvedCallIndex := db.ResolvedToolCallIndex(callIndex, call)
			isPatch := call.ToolName == "apply_patch" || call.ToolName == "patch"
			if isPatch && call.InputJSON != "" {
				if seenInput == nil {
					seenInput = make(map[patchPayloadKey]bool)
				}
				k := patchPayloadKey{call.ToolName, call.ToolUseID, call.InputJSON}
				if !seenInput[k] {
					seenInput[k] = true
					items = append(items, scanItem{message.SessionID, "tool_input", message.Ordinal, &resolvedCallIndex, nil, call.InputJSON})
				}
			} else {
				items = append(items, scanItem{message.SessionID, "tool_input", message.Ordinal, &resolvedCallIndex, nil, call.InputJSON})
			}
			if len(call.ResultEvents) > 0 {
				for eventIndex, event := range call.ResultEvents {
					if isPatch && event.Content != "" {
						if seenEvent == nil {
							seenEvent = make(map[patchEventKey]bool)
						}
						k := patchEventKey{call.ToolName, call.ToolUseID, eventIndex, event.Content}
						if seenEvent[k] {
							continue
						}
						seenEvent[k] = true
					}
					items = append(items, scanItem{
						message.SessionID, "tool_result_event", message.Ordinal,
						&resolvedCallIndex, &eventIndex, event.Content,
					})
				}
			} else {
				if isPatch && call.ResultContent != "" {
					if seenResult == nil {
						seenResult = make(map[patchPayloadKey]bool)
					}
					k := patchPayloadKey{call.ToolName, call.ToolUseID, call.ResultContent}
					if seenResult[k] {
						continue
					}
					seenResult[k] = true
				}
				items = append(items, scanItem{message.SessionID, "tool_result", message.Ordinal, &resolvedCallIndex, nil, call.ResultContent})
			}
		}
	}
	matches := make([][]secrets.Match, len(items))
	forEachLarge(len(items), func(i int) int { return len(items[i].content) }, func(i int) {
		matches[i] = secrets.ScanField(items[i].location, items[i].content, scan)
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

// ExtractLastMessageRole returns the last message that counts toward the outcome.
func ExtractLastMessageRole(messages []db.Message) (role, content string) {
	for _, message := range slices.Backward(messages) {
		if !message.IsSystem && message.SourceSubtype != parser.SourceSubtypeToolResult && message.SourceSubtype != parser.SourceSubtypeLocalCommand {
			return message.Role, message.Content
		}
	}
	return "", ""
}
