package searchdb

import (
	"context"
	"fmt"
	"math"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/search/textmatch"
)

// searchTierMatches is a package variable so serial unit tests can exercise
// tier boundaries on small fixtures. Tests overriding it must not call
// t.Parallel().
var searchTierMatches = 1 << 16

// searchTierFloor returns the lowest rowid of the newest searchTierMatches
// eligible matches when older ones exist. Smaller result sets keep one tier.
func searchTierFloor(ctx context.Context, q db.MessageRowsQuerier, table, matchSQL string, matchArg any, innerWhereSQL string, args []any, readAhead func()) (int64, error) {
	// The posting count bounds eligible matches before applying filters.
	postingQuery := strings.ReplaceAll(`SELECT rowid FROM messages_fts WHERE `+matchSQL+` LIMIT 1 OFFSET ?`, "messages_fts", table)
	more, err := func() (bool, error) {
		rows, err := q.QueryContext(ctx, postingQuery, matchArg, searchTierMatches)
		if err != nil {
			return false, fmt.Errorf("finding search postings: %w", err)
		}
		defer rows.Close()
		more := rows.Next()
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("reading search postings: %w", err)
		}
		return more, nil
	}()
	if err != nil {
		return 0, err
	}
	if !more {
		return math.MinInt64, nil
	}

	if readAhead != nil {
		readAhead()
	}
	query := strings.ReplaceAll(`SELECT messages_fts.rowid FROM messages_fts JOIN messages m2 ON messages_fts.rowid = m2.id JOIN sessions s2 ON m2.session_id = s2.id WHERE `+innerWhereSQL+` ORDER BY messages_fts.rowid DESC LIMIT 1 OFFSET ?`, "messages_fts", table)
	rows, err := q.QueryContext(ctx, query, append(append([]any{}, args...), searchTierMatches)...)
	if err != nil {
		return 0, fmt.Errorf("finding search tier: %w", err)
	}
	defer rows.Close()
	floor := int64(math.MinInt64)
	if rows.Next() {
		if err := rows.Scan(&floor); err != nil {
			return 0, fmt.Errorf("scanning search tier: %w", err)
		}
		floor++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("reading search tier: %w", err)
	}
	return floor, nil
}

// searchRankWalkMaxSessions bounds the sessions a walk binds into the page
// query, four parameters each, well under SQLite's 32,766-parameter limit.
// Deeper pages rank every match inside the query instead.
// Serial tests may override this variable; they must not call t.Parallel().
var searchRankWalkMaxSessions = 4096

// searchBestMatch is a session's best message match: the lowest rank, then
// an exact phrase, then the lowest ordinal and FTS rowid.
type searchBestMatch struct {
	sessionID string
	rowid     int64
	ordinal   int
	rank      float64
	exact     bool
}

func (m searchBestMatch) before(o searchBestMatch) bool {
	if m.rank != o.rank {
		return m.rank < o.rank
	}
	if m.exact != o.exact {
		return m.exact
	}
	if m.ordinal != o.ordinal {
		return m.ordinal < o.ordinal
	}
	return m.rowid < o.rowid
}

// searchRankWalk holds the best match of every session the walk reached.
// complete reports that the walk read every match.
type searchRankWalk struct {
	best     []searchBestMatch
	complete bool
}

// walkSearchRanks reads the eligible message matches in rank order and
// stops once it has seen need sessions and every match tied with the rank
// at which it saw the last of them. Every session whose best match ranks
// at or below that boundary then has its best match among the rows read,
// and every other session ranks after them, so the first need sessions of
// the full ordering are among the walk's sessions. FTS5 sorts all matches
// by rank before the first row, but joins each match to its message and
// session only as the walk pulls it. The walk returns nil when it reaches
// more sessions than the page query can bind.
// A floor limits the walk to the first tier; it returns nil if that tier
// cannot fill the page. The second return value reports overflow within a tier.
func walkSearchRanks(
	ctx context.Context, q db.MessageRowsQuerier, table, innerWhereSQL string, ftsArgs []any, plainQuery string, need int, floor int64,
) (*searchRankWalk, bool, error) {
	if need > searchRankWalkMaxSessions {
		return nil, false, nil
	}
	query := strings.ReplaceAll(`SELECT m2.session_id, messages_fts.rowid, m2.ordinal, rank, agentsview_text_contains(CASE WHEN m2.role = 'user' THEN COALESCE(m2.dialogue_text, m2.content) ELSE m2.content END, ?)
		FROM messages_fts
		JOIN messages m2 ON messages_fts.rowid = m2.id
		JOIN sessions s2 ON m2.session_id = s2.id
		WHERE `+innerWhereSQL+` AND messages_fts.rowid >= ?
		ORDER BY rank`, "messages_fts", table)
	rows, err := q.QueryContext(ctx, query, append(append([]any{textmatch.Fold(plainQuery)}, ftsArgs...), floor)...)
	if err != nil {
		return nil, false, fmt.Errorf("ranking search matches: %w", err)
	}
	defer rows.Close()
	walk := &searchRankWalk{complete: true}
	index := make(map[string]int, need)
	var boundary float64
	for rows.Next() {
		var m searchBestMatch
		if err := rows.Scan(&m.sessionID, &m.rowid, &m.ordinal, &m.rank, &m.exact); err != nil {
			return nil, false, fmt.Errorf("scanning ranked search match: %w", err)
		}
		if len(walk.best) >= need && m.rank > boundary {
			walk.complete = false
			break
		}
		i, ok := index[m.sessionID]
		if !ok {
			if len(walk.best) == searchRankWalkMaxSessions {
				return nil, floor != math.MinInt64, nil
			}
			index[m.sessionID] = len(walk.best)
			walk.best = append(walk.best, m)
			if len(walk.best) == need {
				boundary = m.rank
			}
			continue
		}
		if m.before(walk.best[i]) {
			walk.best[i] = m
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("reading ranked search matches: %w", err)
	}
	if floor != math.MinInt64 {
		if len(walk.best) < need {
			return nil, false, nil
		}
		walk.complete = false
	}
	return walk, false, nil
}

// bestRowsSQL renders the walk's best matches as the best_rows CTE, opening
// the query's WITH clause, with its bind arguments.
func (w *searchRankWalk) bestRowsSQL() (string, []any) {
	if len(w.best) == 0 {
		return `WITH best_rows(session_id, best_rowid, best_ordinal, best_rank) AS (
			SELECT '', 0, 0, 0.0 WHERE 0
		),
		`, nil
	}
	values := make([]string, len(w.best))
	args := make([]any, 0, 4*len(w.best))
	for i, m := range w.best {
		values[i] = "(?, ?, ?, ?)"
		args = append(args, m.sessionID, m.rowid, m.ordinal, m.rank)
	}
	return "WITH best_rows(session_id, best_rowid, best_ordinal, best_rank) AS (VALUES " +
		strings.Join(values, ", ") + "),\n\t\t", args
}
