package sessionwrite

import (
	"context"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
)

// Verdict says whether PrepareSessionWrite produced a
// writable session and, when it did not, why. The cwd-filter veto is
// distinguished from archive-preserve vetoes so sync stats can count
// filtered sessions: a resync where every discovered session is
// filtered must read as intentional, not as an empty rebuild.
type Verdict int

const (
	OK Verdict = iota
	sessionWritePreserved
	sessionWritePreservedResolved
	sessionWriteEmptyResolved
	sessionWritePreservedNeedsFullReparse
	sessionWritePreservedFromArchive
	SessionWriteCwdFiltered
	sessionWriteLongerCopyKept
)

// PrepareSessionWrite converts a parsed session to archive rows without writing
// them, and says whether they may be written.
func (w *Writer) PrepareSessionWrite(
	pw PendingWrite,
	resolveWorktreeProject WorktreeProjectResolver,
) (db.Session, []db.Message, Verdict) {
	prepared, verdict, _ := w.PrepareSessionNormalizedContext(
		context.Background(), pw, resolveWorktreeProject, false,
	)
	return prepared.Session, prepared.Messages, verdict
}

func (w *Writer) projectToolResultImagesForPrepare(
	messages []db.Message,
) ([]db.Message, db.ToolImageStats) {
	if !w.ForceParse && w.ToolResultImages != config.ToolResultImagesDrop {
		return messages, db.ToolImageStats{}
	}
	return w.DB.ProjectToolResultImagesForComparison(
		messages, w.ToolResultImages,
	)
}

func (w *Writer) PrepareSessionWriteContext(
	ctx context.Context,
	pw PendingWrite,
	resolveWorktreeProject WorktreeProjectResolver,
) (db.Session, []db.Message, Verdict, error) {
	prepared, verdict, err := w.PrepareSessionNormalizedContext(
		ctx, pw, resolveWorktreeProject, false,
	)
	return prepared.Session, prepared.Messages, verdict, err
}

func (w *Writer) PrepareSessionNormalizedContext(
	ctx context.Context,
	pw PendingWrite,
	resolveWorktreeProject WorktreeProjectResolver,
	derive bool,
) (preparedSessionWrite, Verdict, error) {
	return w.prepareSessionNormalizedWithObserverContext(
		ctx, pw, resolveWorktreeProject, derive, nil, true,
	)
}

func (w *Writer) prepareSessionNormalizedWithObserverContext(
	ctx context.Context,
	pw PendingWrite,
	resolveWorktreeProject WorktreeProjectResolver,
	derive bool,
	touchObserver *batchTouchObserver,
	recordAnomalies bool,
) (preparedSessionWrite, Verdict, error) {
	w.CaptureT3Images(ctx, pw.Sess, pw.Msgs)
	candidate, err := ingest.PrepareCandidate(ctx, parser.ParseResult{
		Session: pw.Sess, Messages: pw.Msgs, UsageEvents: pw.UsageEvents,
	}, ingest.ContentOptions{
		BlockedResultCategories: w.BlockedResultCategories,
		ToolResultImages:        w.ToolResultImages,
		ArchiveContent:          w.DB.ArchiveContent(),
	})
	if err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}
	candidate.Messages, _ = w.projectToolResultImagesForPrepare(candidate.Messages)
	s, msgs := candidate.Session, candidate.Messages
	if err := w.ApplyRemoteRewritesContext(ctx, &s, msgs); err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}
	if ComparesCopies(pw.Sess.Agent) {
		kept, err := w.keepLongerCopy(ctx, &s)
		if err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
		if kept {
			return preparedSessionWrite{}, sessionWriteLongerCopyKept, nil
		}
	}
	if w.ArchiveSessionPolicy != nil {
		keep, err := w.ArchiveSessionPolicy(ctx, &s, pw.Sess.ID)
		if err != nil || !keep {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	applySourceCwdResolution(
		&s, pw.SourceCwdResolution, pw.SourceCwdStored, pw.SourceCwdStoredOK,
	)
	// A label the transcript records now outranks one stored earlier.
	if !pw.sourceIdentityUnverified && !pw.Sess.RecordedProject && w.hasOriginIdentities(s.Machine) {
		if origProj, ok := w.originSessionProject(ctx, s.Machine, pw.Sess.ID, s.ID, s.FilePath); ok {
			s.Project = origProj
		}
	}
	if !pw.sourceIdentityUnverified &&
		s.Cwd != "" && resolveWorktreeProject != nil {
		if mapped, ok := resolveWorktreeProject(
			s.Machine, s.Cwd, s.Project,
		); ok {
			s.Project = mapped
		}
	}

	// Veto sessions outside the configured cwd allow-list before any
	// preserve/merge handling so a filtered session is not written by
	// any downstream path.
	if !w.CwdFilter.Allows(s.Cwd) {
		return preparedSessionWrite{}, SessionWriteCwdFiltered, nil
	}
	if err := ctx.Err(); err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}

	candidate.Session, candidate.Messages = s, msgs
	if w.localClaudeSubagentSources(pw) != nil {
		missing, err := w.missingClaudeSubagentSource(ctx, s.ID)
		if err != nil || missing {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	history, err := w.reconcileProviderHistoryContext(ctx, candidate, pw.TruncatedCopilot)
	if err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}
	if history.Action == ingest.HistoryPreserve &&
		candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		(candidate.Parsed.Session.IsTruncated || candidate.Parsed.Session.HasRotatedJournal) {
		isSubagent := strings.Contains(candidate.Session.ID, ":subagent:")
		upgradedLaunch := false
		var preservedLink *pendingToolCallSubagentLink
		if isSubagent && candidate.Parsed.Session.SubagentLaunchCallID != "" {
			upgraded, link, upErr := w.upgradePreservedCopilotLaunch(ctx, &history, candidate.Parsed.Session.SubagentLaunchCallID)
			if upErr != nil {
				return preparedSessionWrite{}, sessionWritePreserved, upErr
			}
			upgradedLaunch = upgraded
			preservedLink = link
		}
		if !upgradedLaunch {
			// Keep preparation strictly read-only (e.g. report-only parse-diff):
			// return deferred post-write actions on preparedSessionWrite so
			// writeBatchWithResolver applies them only when actually writing.
			var preserved preparedSessionWrite
			if preservedLink != nil {
				preserved.copilotSubagentLinks = append(preserved.copilotSubagentLinks, *preservedLink)
			}
			if !isSubagent {
				maxAt, hasModelShutdown, covErr := w.archivedCopilotMaxModelShutdownAt(ctx, candidate.Session.ID)
				if covErr != nil {
					return preparedSessionWrite{}, sessionWritePreserved, covErr
				}
				if hasModelShutdown {
					preserved.copilotShutdownCovers = append(preserved.copilotShutdownCovers, pendingCopilotShutdownCover{
						parentID:         candidate.Session.ID,
						maxShutdownAt:    maxAt,
						hasModelShutdown: true,
					})
				}
				for _, ll := range candidate.Parsed.Session.CopilotLaunchLinks {
					preserved.copilotLaunchRepairs = append(preserved.copilotLaunchRepairs, pendingCopilotLaunchRepair{
						rootID:            candidate.Session.ID,
						subagentSessionID: ApplyIDPrefixToID(w.IDPrefix, ll.SubagentSessionID),
						launchCallID:      ll.LaunchCallID,
					})
				}
			}
			if w.ArchiveStore != nil {
				preserved.copilotRebuildPromotionID = candidate.Session.ID
			}
			return preserved, sessionWritePreservedResolved, nil
		}
	}
	if w.ArchiveStore != nil && history.Action == ingest.HistoryPreserve &&
		ingest.IsEmptiedTranscript(candidate) {
		return preparedSessionWrite{}, sessionWritePreservedFromArchive, nil
	}
	if candidate.Parsed.Session.HasOpenClawStrippedNavigation &&
		len(history.Candidate.Messages) == 0 {
		return preparedSessionWrite{}, sessionWritePreserved, nil
	}
	if candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		(candidate.Parsed.Session.IsTruncated || candidate.Parsed.Session.HasRotatedJournal) &&
		history.Action != ingest.HistoryPreserve &&
		history.Action != ingest.HistoryMerge &&
		len(history.Candidate.Messages) == 0 &&
		len(history.Candidate.Parsed.UsageEvents) == 0 &&
		history.Candidate.Session.MessageCount == 0 &&
		history.Candidate.Session.UserMessageCount == 0 &&
		(history.Candidate.Session.SessionName == nil || *history.Candidate.Session.SessionName == "") {
		return preparedSessionWrite{}, sessionWriteEmptyResolved, nil
	}
	if history.Action == ingest.HistoryPreserve &&
		(w.ArchiveStore == nil || !candidate.Parsed.Session.HasOpenClawStrippedNavigation) {
		s := candidate.Parsed.Session
		empty := ingest.IsEmptiedTranscript(candidate)
		if ((s.IsTruncated || empty) && ingest.IsClaudeFormatTranscript(s.Agent, s.File.Path)) ||
			(empty && parser.IsCodexFormatAgent(s.Agent)) {
			return preparedSessionWrite{}, sessionWritePreservedNeedsFullReparse, nil
		}
		return preparedSessionWrite{}, sessionWritePreserved, nil
	}
	candidate = history.Candidate
	candidate, forkState, stagedToolKeys, err := w.reconcileCodexFork(ctx, candidate, pw.Staged)
	if err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}
	// Drop already ran when the transcript was read. What reconciliation took
	// from the archive keeps its images, so neither project nor write under Drop.
	imagePolicy := w.ToolResultImages
	if imagePolicy != config.ToolResultImagesDrop {
		candidate.Messages, _ = w.projectToolResultImagesForPrepare(candidate.Messages)
	} else if history.PriorContributed || (forkState != nil && forkState.PreserveHistory) {
		imagePolicy = config.ToolResultImagesKeep
	}
	if err := ctx.Err(); err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}
	options := ingest.ContentOptions{
		BlockedResultCategories: w.BlockedResultCategories,
		ToolResultImages:        w.ToolResultImages,
		ArchiveContent:          w.DB.ArchiveContent(),
	}
	rows, err := w.finalizeObservedRowsWithObserver(ctx, candidate, options, derive && !pw.sourceIdentityUnverified, touchObserver)
	if err != nil {
		return preparedSessionWrite{}, sessionWritePreserved, err
	}
	// Keep arguments through repository attribution and timestamp validation.
	// Fork digests and signals must describe the rows that will be stored.
	rows.Messages = w.DB.ProjectToolPayloads(rows.Messages, w.DB.ToolPayloadWriteCutoff(ctx))
	prepared := preparedSessionWrite{
		PreparedSession: rows, codexForkState: forkState,
		stagedToolKeys: stagedToolKeys, imagePolicy: imagePolicy,
	}
	if forkState != nil {
		// Totals describe the sanitized message and independent event rows that
		// will be committed. Session-summary events are not additive usage.
		if err := ingest.ApplySessionTokenTotalsFromMessagesContext(ctx, &prepared.Session, prepared.Messages); err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
		for _, event := range prepared.UsageEvents {
			if event.Source == "session" {
				continue
			}
			prepared.Session.TotalOutputTokens += event.OutputTokens
			prepared.Session.HasTotalOutputTokens = prepared.Session.HasTotalOutputTokens || event.OutputTokens > 0
			contextTokens := event.InputTokens + event.CacheCreationInputTokens + event.CacheReadInputTokens
			prepared.Session.PeakContextTokens = max(prepared.Session.PeakContextTokens, contextTokens)
			prepared.Session.HasPeakContextTokens = prepared.Session.HasPeakContextTokens || contextTokens > 0
		}
		for _, m := range prepared.Messages {
			digest, keyErr := w.codexForkProvenanceKey(candidate.Session, m)
			if keyErr != nil {
				return preparedSessionWrite{}, sessionWritePreserved, keyErr
			}
			forkState.Messages[m.Ordinal].Digest = digest
		}
	}

	if prepared.PlanUsage != nil {
		prepared.PlanUsage.CountedUnder = ApplyIDPrefixToID(
			w.IDPrefix, prepared.PlanUsage.CountedUnder,
		)
	}
	if keepsArchivedUsage(candidate.Parsed.Session) {
		if err := w.keepArchivedUsage(ctx, &prepared.PreparedSession); err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	if prompts := candidate.Parsed.Session.GrokUndeductedPrompts; len(prompts) > 0 {
		if err := w.keepGrokDeductions(ctx, &prepared.PreparedSession, prompts); err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	if missing := candidate.Parsed.Session.GrokMissingUsage; missing != nil {
		if err := w.keepGrokUsage(ctx, &prepared.PreparedSession, *missing); err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	if candidate.Parsed.Session.Agent == parser.AgentCodexCloud {
		if err := w.keepCodexCloudUsage(ctx, &prepared.PreparedSession); err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	if candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		candidate.Parsed.Session.SubagentLaunchCallID != "" &&
		strings.Contains(prepared.Session.ID, ":subagent:") {
		link, err := w.resolveArchivedCopilotLaunchParent(
			ctx, &prepared.Session, candidate.Parsed.Session.SubagentLaunchCallID,
		)
		if err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
		if link != nil {
			prepared.copilotSubagentLinks = append(prepared.copilotSubagentLinks, *link)
		}
	}
	if candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		!strings.Contains(prepared.Session.ID, ":subagent:") &&
		len(candidate.Parsed.Session.CopilotLaunchLinks) > 0 {
		for _, ll := range candidate.Parsed.Session.CopilotLaunchLinks {
			prepared.copilotLaunchRepairs = append(prepared.copilotLaunchRepairs, pendingCopilotLaunchRepair{
				rootID:            prepared.Session.ID,
				subagentSessionID: ApplyIDPrefixToID(w.IDPrefix, ll.SubagentSessionID),
				launchCallID:      ll.LaunchCallID,
			})
		}
	}
	if candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		history.TruncatedCopilotMerged &&
		history.Action == ingest.HistoryMerge {
		usageChanged, covers, childCosts, needsChildCleanup, err := w.keepTruncatedCopilotUsage(
			ctx, &prepared.PreparedSession,
			candidate.Parsed.Session,
			history,
		)
		if err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
		if len(covers) > 0 {
			prepared.copilotShutdownCovers = append(prepared.copilotShutdownCovers, covers...)
		}
		if len(childCosts) > 0 {
			prepared.copilotChildReportedCosts = append(prepared.copilotChildReportedCosts, childCosts...)
		}
		if !history.TruncatedCopilotContentChanged && !usageChanged &&
			len(prepared.copilotSubagentLinks) == 0 && !needsChildCleanup && len(childCosts) == 0 {
			var preserved preparedSessionWrite
			preserved.copilotLaunchRepairs = prepared.copilotLaunchRepairs
			if w.ArchiveStore != nil {
				preserved.copilotRebuildPromotionID = prepared.Session.ID
			}
			return preserved, sessionWritePreservedResolved, nil
		}
	} else if candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		!strings.Contains(prepared.Session.ID, ":subagent:") &&
		(candidate.Parsed.Session.IsTruncated || candidate.Parsed.Session.HasRotatedJournal) {
		covers, childCosts, err := w.collectCopilotRootReplacePostWork(
			ctx, &prepared.PreparedSession, candidate.Parsed.Session,
		)
		if err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
		if len(covers) > 0 {
			prepared.copilotShutdownCovers = append(prepared.copilotShutdownCovers, covers...)
		}
		if len(childCosts) > 0 {
			prepared.copilotChildReportedCosts = append(prepared.copilotChildReportedCosts, childCosts...)
		}
	} else if candidate.Parsed.Session.Agent == parser.AgentCopilot &&
		strings.Contains(prepared.Session.ID, ":subagent:") &&
		(candidate.Parsed.Session.IsTruncated || candidate.Parsed.Session.HasRotatedJournal) {
		if err := w.applyArchivedCopilotParentShutdownCover(ctx, &prepared.PreparedSession); err != nil {
			return preparedSessionWrite{}, sessionWritePreserved, err
		}
	}
	if derive && pw.Staged == nil && !w.DisableSignalRecompute {
		prepared.Signals, prepared.Findings = w.computeSignalsAndSecretsForStorage(
			ctx, prepared.Session, prepared.Messages, imagePolicy,
		)
	}
	if recordAnomalies {
		w.recordPreparedSessionAnomalies(pw, prepared)
	}
	return prepared, OK, ctx.Err()
}

func (w *Writer) recordPreparedSessionAnomalies(
	pw PendingWrite, prepared preparedSessionWrite,
) {
	s := prepared.Session
	w.Anomalies.RecordSanitize(prepared.Validation)
	w.Anomalies.RecordMalformedLines(
		s.Agent, pw.Sess.File.Path, s.ParserMalformedLines,
	)
	// An Antigravity session decoded from an unrecognized (newer) schema
	// carries an "agy-schema:" source_version; count it as an early warning
	// that a new agy build may have broken the heuristic decode. Reuse the
	// single-source-of-truth rule so the agent gate stays in one place.
	if antigravity.DecodeConfidence(s.Agent, s.SourceVersion) == antigravity.DecodeConfidenceLow {
		w.Anomalies.RecordUnknownSchemaSession(s.Agent)
	}
	// An Antigravity session whose gen_metadata table carried rows but decoded
	// into zero usage events warns that a newer agy build may have changed the
	// gen_metadata wire format the token-block heuristic depends on. The flag
	// is set by the parsers from the final UsageEvents, so a sidecar-rescued
	// session is not counted here.
	if pw.Sess.GenMetadataWithoutUsage {
		w.Anomalies.RecordGenMetadataWithoutUsageSession(s.Agent)
	}
}
