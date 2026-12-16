package ingest

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func reconcileFxOrOpenClawArchive(ctx context.Context, candidate Candidate, prior PriorSession, options ContentOptions, result HistoryResult) (HistoryResult, error) {
	if candidate.Parsed.Session.Agent != parser.AgentFx {
		return reconcileOpenClawSQLiteArchive(ctx, candidate, prior, options, result)
	}
	if len(candidate.Parsed.Session.FxMissingMessages) == 0 {
		return result, ctx.Err()
	}
	if err := prior.loadMessages(ctx); err != nil {
		return HistoryResult{}, err
	}
	previous, _ := ApplyBlockedResultCategories(prior.Messages, options.BlockedResultCategories)
	previous = dropToolResultImagesIfPolicy(previous, options)
	used := make(map[int]bool)
	original := append([]db.Message(nil), candidate.Messages...)
	added := 0
	for _, missing := range candidate.Parsed.Session.FxMissingMessages {
		match, count := -1, 0
		for i, old := range previous {
			if used[i] || old.Role != string(missing.Role) || old.Timestamp != timeutil.Format(missing.Timestamp) {
				continue
			}
			if old.SourceUUID != "" && old.SourceUUID != missing.SourceUUID {
				continue
			}
			match, count = i, count+1
		}
		if count != 1 {
			continue
		}
		used[match] = true
		row := previous[match]
		row.SourceUUID = missing.SourceUUID
		row.Ordinal = missing.Ordinal
		at := added
		for _, current := range original {
			if current.Ordinal >= missing.Ordinal {
				break
			}
			at++
		}
		if len(missing.ToolCalls) > 0 && at < len(candidate.Messages) {
			carrier := candidate.Messages[at]
			if carrier.Ordinal == missing.Ordinal && carrier.Role == "assistant" && carrier.Content == "" {
				row.ToolCalls = fxMergeCalls(row.ToolCalls, carrier.ToolCalls)
				row.HasToolUse = len(row.ToolCalls) > 0
				candidate.Messages = append(candidate.Messages[:at], candidate.Messages[at+1:]...)
				for i := range original {
					if original[i].Ordinal == carrier.Ordinal {
						original = append(original[:i], original[i+1:]...)
						break
					}
				}
			}
		}
		candidate.Messages = append(candidate.Messages, db.Message{})
		copy(candidate.Messages[at+1:], candidate.Messages[at:])
		candidate.Messages[at] = row
		if row.Role == "user" && prior.Session.FirstMessage != nil && missing.Ordinal == 0 {
			candidate.Session.FirstMessage = prior.Session.FirstMessage
			if candidate.Parsed.Session.FxNameFromFirst {
				candidate.Session.SessionName = prior.Session.FirstMessage
			}
		}
		added++
	}
	if added == 0 {
		return result, ctx.Err()
	}
	for i := range candidate.Messages {
		candidate.Messages[i].Ordinal = i
	}
	candidate.Session.NextOrdinal = len(candidate.Messages)
	if err := ApplySessionMessageDerivedFieldsContext(ctx, &candidate.Session, candidate.Messages, candidate.Parsed.Session.CountsAuthoritative); err != nil {
		return HistoryResult{}, err
	}
	result.Candidate, result.Action, result.PriorContributed = candidate, HistoryMerge, true
	return result, ctx.Err()
}

func fxMergeCalls(old, current []db.ToolCall) []db.ToolCall {
	old = append([]db.ToolCall(nil), old...)
	for _, call := range current {
		matched := false
		for i := range old {
			if old[i].ToolUseID == call.ToolUseID && call.ToolUseID != "" {
				old[i], matched = call, true
				break
			}
		}
		if !matched {
			old = append(old, call)
		}
	}
	return old
}
