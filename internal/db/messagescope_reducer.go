package db

import (
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// ScopeReducer applies model membership, user-turn pairing, and the day/hour
// match to a stream of candidate rows, calling emit for each matched
// ScopedMessage. Emit order mirrors the reference
// getAnalyticsModelScopedMessages (analytics.go): buffered user turns are
// flushed only when their selected assistant arrives, so a selected
// non-assistant row that lands between a pending user and that assistant is
// emitted ahead of the user. Changing this ordering is a cross-backend behavior
// change, not a local fix.
//
// Candidate rows MUST be grouped by session (every row of a session
// contiguous) with non-decreasing Ordinal within each session -- exactly what
// SQL "ORDER BY session_id, ordinal" yields under any collation. Cross-session
// order is unconstrained, so the reducer never assumes Go byte order matches
// the database collation. A session reappearing after its group ended, or an
// ordinal moving backwards within a session, is a query bug and is returned as
// an error (never a panic), since this runs in request handling.
type ScopeReducer struct {
	filter      ScopeFilter
	emit        func(ScopedMessage)
	session     string
	lastOrd     int
	timingGroup int
	toolTimes   []time.Time
	started     bool
	pending     []ScopedMessage
	seen        map[string]struct{}
}

// NewScopeReducer returns a ScopeReducer that calls emit for each matched row.
func NewScopeReducer(f ScopeFilter, emit func(ScopedMessage)) *ScopeReducer {
	return &ScopeReducer{filter: f, emit: emit, seen: make(map[string]struct{})}
}

// Push feeds one candidate row. O(1) grouping check, no allocation beyond the
// pending buffer (and one map entry per completed session).
func (r *ScopeReducer) Push(row MessageInput) error {
	switch {
	case !r.started:
		r.started = true
		r.session = row.SessionID
	case row.SessionID == r.session:
		if row.Ordinal < r.lastOrd {
			return fmt.Errorf(
				"db: scope ordinal out of order in session %q: %d after %d",
				row.SessionID, row.Ordinal, r.lastOrd,
			)
		}
	default:
		if _, done := r.seen[row.SessionID]; done {
			return fmt.Errorf(
				"db: scope session %q reappeared; candidate rows must be grouped by session",
				row.SessionID,
			)
		}
		r.seen[r.session] = struct{}{}
		r.session = row.SessionID
		r.timingGroup = 0
		r.toolTimes = nil
		r.pending = r.pending[:0]
	}
	r.lastOrd = row.Ordinal

	scoped := scopedFrom(row)
	// Mark gaps in ordinal order, before a buffered prompt can be
	// overtaken by a selected tool row.
	scoped.timingGroup = r.timingGroup
	// gptme stores tool output as model-less assistant rows. Keep their
	// timestamps for gap capping without counting them as selected messages.
	if row.Model == "" && (row.Role == "tool" || row.SourceSubtype == parser.SourceSubtypeToolResult) && row.HasLocalTime && r.filter.MatchesDayHour(row.LocalTime, true) {
		r.toolTimes = append(r.toolTimes, row.LocalTime)
	} else {
		scoped.toolTimes = r.toolTimes
		r.toolTimes = nil
	}
	if row.Role == "user" && !row.IsSystem && row.Model == "" {
		r.pending = append(r.pending, scoped)
		return nil
	}
	_, selected := r.filter.Models[row.Model]
	switch row.Role {
	case "assistant":
		if selected {
			r.flush()
			r.appendMatched(scoped)
			return nil
		}
		if row.Model != "" {
			r.timingGroup++
		}
		r.pending = r.pending[:0]
	default:
		if selected {
			r.appendMatched(scoped)
		}
	}
	return nil
}

func (r *ScopeReducer) flush() {
	for _, row := range r.pending {
		r.appendMatched(row)
	}
	r.pending = r.pending[:0]
}

func (r *ScopeReducer) appendMatched(row ScopedMessage) {
	if !r.filter.MatchesDayHour(row.LocalTime, row.HasLocalTime) {
		return
	}
	r.emit(row)
}

func scopedFrom(row MessageInput) ScopedMessage {
	return ScopedMessage{
		SessionID:       row.SessionID,
		Ordinal:         row.Ordinal,
		Role:            row.Role,
		SourceSubtype:   row.SourceSubtype,
		Model:           row.Model,
		Content:         row.Content,
		IsSystem:        row.IsSystem,
		HasThinking:     row.HasThinking,
		HasToolUse:      row.HasToolUse,
		Timestamp:       row.Timestamp,
		LocalTime:       row.LocalTime,
		HasLocalTime:    row.HasLocalTime,
		OutputTokens:    row.OutputTokens,
		HasOutputTokens: row.HasOutputTokens,
		ContentLength:   row.ContentLength,
	}
}
