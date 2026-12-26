package postgres

import (
	"context"
	"database/sql"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

// Keep captured revisions intact while making a proven stale prefix a member
// of its unique longest current copy. Retraction or divergence recomputes this
// choice from captures, never from the previously selected display payload.
func reconcileRawPrefixes(ctx context.Context, tx *sql.Tx, group string) error {
	branches, err := loadRawBranches(ctx, tx, "group_id", group)
	if err != nil {
		return err
	}
	overlays, err := loadRawOverlays(ctx, tx, group)
	if err != nil {
		return err
	}
	payloads := map[string]ingest.PreparedSession{}
	for _, b := range branches {
		if b.Active && !overlays.boolean(b.ID, "excluded") {
			payloads[b.CapturedSession] = ingest.PreparedSession{}
		}
	}
	if len(payloads) > 1 {
		for id := range payloads {
			payloads[id], err = loadRawPayload(ctx, tx, id)
			if err != nil {
				return err
			}
		}
	}
	// ponytail: compare the few device copies per group; cache prefix digests if
	// groups with many independent captures make this quadratic scan expensive.
	extends := map[string]map[string]bool{}
	for id, p := range payloads {
		extends[id] = map[string]bool{id: true}
		for other, q := range payloads {
			if id == other {
				continue
			}
			extends[id][other], err = rawTranscriptPrefix(p, q)
			if err != nil {
				return err
			}
		}
	}
	for _, b := range branches {
		if !b.Active || overlays.boolean(b.ID, "excluded") {
			continue
		}
		selected := b.CapturedSession
		for id := range payloads {
			if extends[selected][id] && (!extends[id][selected] || id < selected) {
				selected = id
			}
		}
		// A common prefix of divergent continuations supplies no evidence for
		// selecting either one, so retain it as a separate variant.
		for id := range payloads {
			if extends[b.CapturedSession][id] && !extends[id][selected] {
				selected = b.CapturedSession
				break
			}
		}
		if b.Session != selected {
			_, err = tx.ExecContext(ctx, `UPDATE raw_session_branches b SET session_id=c.session_id,content_revision=c.content_revision FROM raw_content_revisions c WHERE b.branch_id=$1 AND c.session_id=$2`, b.ID, selected)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Prefix equality includes complete normalized messages and usage events, not
// just rendered text. Metadata disagreements remain conflicts; only aggregate
// and signal fields that naturally change on append are excluded.
func rawTranscriptPrefix(short, long ingest.PreparedSession) (bool, error) {
	if len(short.Messages) > len(long.Messages) || len(short.UsageEvents) > len(long.UsageEvents) {
		return false, nil
	}
	shortInferred := db.SessionRelationshipInferred(short.Session)
	longInferred := db.SessionRelationshipInferred(long.Session)
	// Never merge an explicit child into an inferred worker.
	if !shortInferred && longInferred {
		return false, nil
	}
	sameTotalEqualLength := false
	if len(short.Messages) == len(long.Messages) {
		if len(short.UsageEvents) != len(long.UsageEvents) {
			return false, nil
		}
		if !rawSessionTotalGrew(short.SessionTotal, long.SessionTotal) {
			if rawSessionTotalGrew(long.SessionTotal, short.SessionTotal) ||
				shortInferred != longInferred ||
				(rawNormalizationBlocks(short.Session, long.Session) &&
					!rawClaudeOutputCorrection(short, long)) {
				return false, nil
			}
			sameTotalEqualLength = true
		}
	}
	// An empty transcript cannot prove it is a prefix of a longer capture.
	if len(short.Messages) == 0 && !sameTotalEqualLength {
		return false, nil
	}
	if sameTotalEqualLength && rawClaudeOutputCorrection(short, long) {
		// Compare the totals the messages support; the stored aggregate only
		// records which capture predates the split-response correction.
		total, _ := retainedClaudeOutputTotal(short.Messages)
		short.Session.TotalOutputTokens, long.Session.TotalOutputTokens = total, total
		short.Session.HasTotalOutputTokens, long.Session.HasTotalOutputTokens = true, true
	}
	long.Messages = long.Messages[:len(short.Messages)]
	long.UsageEvents = long.UsageEvents[:len(short.UsageEvents)]
	key := func(p ingest.PreparedSession) (string, error) {
		s := &p.Session
		if !sameTotalEqualLength {
			s.EndedAt, s.TerminationStatus = nil, nil
			s.MessageCount, s.UserMessageCount = 0, 0
			s.TotalOutputTokens, s.PeakContextTokens = 0, 0
			s.HasTotalOutputTokens, s.HasPeakContextTokens = false, false
			// Plan usage and the agent's session total are later reports about
			// the whole thread, so they change as the thread grows.
			p.PlanUsage = nil
			p.SessionTotal = nil
		}
		s.IsAutomated = false
		s.RelationshipType = db.PersistedParserRelationship(*s)
		clearRawContinuationFields(s)
		s.QualitySignals = nil
		p.Signals = db.SessionSignalUpdate{}
		p.Findings = nil
		return rawContentRevision(p)
	}
	a, err := key(short)
	if err != nil {
		return false, err
	}
	b, err := key(long)
	return a == b, err
}

// clearRawContinuationFields ignores derived signals and Antigravity's
// decoding metadata, which changes when protobuf captures migrate to SQLite.
func clearRawContinuationFields(s *db.Session) {
	copyRawSignalFields(s, db.SessionSignalUpdate{})
	if s.Agent == string(parser.AgentAntigravityCLI) {
		s.SourceVersion, s.TranscriptFidelity = "", ""
	}
}

// rawAutomationNormalizationRank orders equal-length captures that differ only
// in automation or relationship normalization across upgrades, preferring the
// normalized automated form over legacy subagent representations.
func rawAutomationNormalizationRank(s db.Session) int {
	switch {
	case s.IsAutomated && s.RelationshipType == "":
		return 2
	case s.IsAutomated:
		return 1
	default:
		return 0
	}
}

// rawNormalizationBlocks reports whether an equal-length capture is no older
// than long. Captures that differ only in decoding metadata have no order, so
// they extend each other.
func rawNormalizationBlocks(short, long db.Session) bool {
	rank, longRank := rawAutomationNormalizationRank(short), rawAutomationNormalizationRank(long)
	return rank > longRank || rank == longRank &&
		short.SourceVersion == long.SourceVersion && short.TranscriptFidelity == long.TranscriptFidelity
}

// rawClaudeOutputCorrection reports whether short stores an output total its
// messages do not support while long stores the total those messages derive.
// A capture kept before db.ClaudeSplitResponseDataVersion is a stale reading
// of the corrected capture, not a conflicting revision: it extends the
// corrected one and never the other way round.
func rawClaudeOutputCorrection(short, long ingest.PreparedSession) bool {
	s, l := short.Session, long.Session
	if !isClaudeSplitResponseAgent(s.Agent) || s.Agent != l.Agent ||
		!s.HasTotalOutputTokens || !l.HasTotalOutputTokens ||
		s.TotalOutputTokens == l.TotalOutputTokens {
		return false
	}
	shortDerived, hasShort := retainedClaudeOutputTotal(short.Messages)
	longDerived, hasLong := retainedClaudeOutputTotal(long.Messages)
	if !hasShort || !hasLong || shortDerived != longDerived {
		return false
	}
	return s.TotalOutputTokens != shortDerived && l.TotalOutputTokens == longDerived
}

// rawSessionTotalGrew reports whether next is a later cumulative snapshot of
// the agent's session total than prev: it records more cost, or the same cost
// over more tokens.
func rawSessionTotalGrew(prev, next *db.SessionUsageTotal) bool {
	if next == nil {
		return false
	}
	if prev == nil {
		return true
	}
	if prevCost, nextCost := rawSessionTotalCost(prev), rawSessionTotalCost(next); nextCost != prevCost {
		return nextCost > prevCost
	}
	return rawSessionTotalTokens(next) > rawSessionTotalTokens(prev)
}

func rawSessionTotalCost(t *db.SessionUsageTotal) int64 {
	if t.Cost == nil {
		return -1
	}
	return t.Cost.Microdollars
}

func rawSessionTotalTokens(t *db.SessionUsageTotal) int64 {
	var total int64
	for _, model := range t.Models {
		total += model.InputTokens + model.OutputTokens +
			model.CacheCreationInputTokens + model.CacheReadInputTokens
	}
	return total
}
