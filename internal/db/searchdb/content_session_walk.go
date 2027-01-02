package searchdb

import (
	"context"
	"database/sql"

	"go.kenn.io/agentsview/internal/db"
)

// substringWalkFirstBatch is how many messages the sessions of a substring
// walk's first batch hold, including whole sessions. Each later batch holds
// twice as many, so a search whose matches sit in recent sessions reads little,
// and one that must read every session runs only a few more statements than a
// single scan.
var substringWalkFirstBatch = 2048

// Resolving 10,000 candidates costs about five batches (63,488 messages).
// Narrowing after three slowed project searches and page three in measurements.
var substringWalkNarrowBatches = 5

// walkContentSessions calls visit with batches of the sessions in f's
// lexical scope, newest first in substringOrder, until visit reports that it
// has every row it needs. Each batch is a "session_id IN (...)" condition and
// its argument, in the form sessionScopeSubquery returns, and its message
// count for budgeting (at least one per session).
//
// substringOrder sorts by session recency, then session ID, then position in
// the session, so the rows of one session are contiguous and every row of an
// earlier batch sorts before every row of a later one. Reading the batches in
// order therefore yields the rows in the same order as one statement over the
// whole scope. Substring search checks candidate text in each batch and
// fetches full bodies only for page rows. Stopping when a batch fills the page
// avoids checking older sessions. Otherwise retry common tool matches within
// a project or date filter. When candidate sets are bounded, the walk
// narrows the remaining sessions once after five batches.
func walkContentSessions(
	ctx context.Context, tx *sql.Tx, candidates *db.SubstringCandidateFilters,
	visit func(scope string, args []any) (bool, error),
) error {
	sessions := candidates.Sessions
	budget, pos, batches := substringWalkFirstBatch, 0, 0
	var visited []string
	for {
		var ids []string
		held := 0
		for len(ids) == 0 || held < budget {
			session, ok, err := sessions.At(ctx, pos)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			ids = append(ids, session.ID)
			held += max(session.Messages, 1)
			pos++
		}
		if len(ids) == 0 {
			break
		}
		if batches < substringWalkNarrowBatches && candidates.Narrow != nil {
			visited = append(visited, ids...)
		}
		scope, args, err := db.ContentSessionScope(ids)
		if err != nil {
			return err
		}
		done, err := visit(scope, args)
		if err != nil || done {
			return err
		}
		batches++
		remainingSessions := !sessions.Done || pos < len(sessions.Items)
		if batches == 1 && remainingSessions {
			if err := candidates.RetryInScope(ctx, tx); err != nil {
				return err
			}
		}
		if batches == substringWalkNarrowBatches && candidates.Narrow != nil && remainingSessions {
			remaining, narrowed, err := candidates.Narrow(ctx, tx, visited)
			if err != nil {
				return err
			}
			if narrowed {
				sessions = &db.ContentSessions{Items: remaining, Done: true}
				pos = 0
			}
		}
		budget *= 2
	}
	return nil
}
