package postgres

import (
	"context"
	"database/sql"
	"strings"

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
	// The legacy preview and its SQLite successor describe the same source,
	// but the synthetic preview is not a prefix of the full transcript. Keep
	// the preview selected until its SQLite successor reaches full fidelity.
	if len(payloads) > 1 {
		rows, err := tx.QueryContext(ctx, `SELECT b.captured_session_id,m.source_key,p.device_id,p.configured_root_id FROM raw_session_branches b JOIN raw_source_projections p ON p.source_id=b.source_id JOIN raw_manifests m ON m.manifest_id=b.manifest_id WHERE b.group_id=$1 AND b.active AND p.provider='antigravity-cli'`, group)
		if err != nil {
			return err
		}
		defer rows.Close()
		type capture struct{ session, path, device, root string }
		var captures []capture
		for rows.Next() {
			var c capture
			if err = rows.Scan(&c.session, &c.path, &c.device, &c.root); err != nil {
				rows.Close()
				return err
			}
			c.path = strings.ReplaceAll(c.path, `\`, "/")
			captures = append(captures, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, older := range captures {
			if !strings.Contains(older.path, "/conversations/") || !strings.HasSuffix(older.path, ".pb") || extends[older.session] == nil {
				continue
			}
			for _, newer := range captures {
				if strings.TrimSuffix(older.path, ".pb")+".db" != newer.path || older.device != newer.device || older.root != newer.root || extends[newer.session] == nil || older.session == newer.session {
					continue
				}
				if payloads[newer.session].Session.TranscriptFidelity == parser.TranscriptFidelityFull {
					extends[older.session][newer.session] = true
					extends[newer.session][older.session] = false
				} else {
					extends[newer.session][older.session] = true
					extends[older.session][newer.session] = false
				}
			}
		}
	}
	for _, b := range branches {
		if !b.Active || overlays.boolean(b.ID, "excluded") {
			continue
		}
		selected := b.CapturedSession
		for id := range payloads {
			if extends[selected][id] {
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
				rawAutomationNormalizationRank(short.Session) >= rawAutomationNormalizationRank(long.Session) {
				return false, nil
			}
			sameTotalEqualLength = true
		}
	}
	// An empty transcript cannot prove it is a prefix of a longer capture.
	if len(short.Messages) == 0 && !sameTotalEqualLength {
		return false, nil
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
		copyRawSignalFields(s, db.SessionSignalUpdate{})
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
