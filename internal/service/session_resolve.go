package service

import (
	"context"
	"errors"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// ResolveLegacySessionID selects an exact ID, then an agent-prefixed ID in registry order.
func ResolveLegacySessionID(ctx context.Context, store db.Store, sessions SessionService, raw string) (string, error) {
	ids := []string{raw}
	for _, def := range parser.Registry {
		if def.IDPrefix != "" {
			ids = append(ids, def.IDPrefix+raw)
		}
	}
	// Exact filtering keeps host copies from crowding out candidates. If the
	// hosted alias layer reports ambiguity, ordered Get calls decide whether
	// that error comes before the first matching candidate.
	page, err := store.ListSessions(ctx, db.SessionFilter{IDs: ids, IDsExact: true, Limit: db.MaxSessionLimit})
	if err != nil {
		var identity *db.SessionIdentityError
		if !errors.As(err, &identity) || identity.State != "ambiguous" {
			return "", err
		}
	} else if page.NextCursor == "" && !sessionLookupNeedsAliasResolution(store, page.Sessions) {
		matches := make(map[string]bool, len(page.Sessions))
		for _, session := range page.Sessions {
			if !slices.Contains(ids, session.ID) {
				// Hosted aliases can map the requested ID to another ID.
				matches = nil
				break
			}
			matches[session.ID] = true
		}
		if matches != nil {
			for _, id := range ids {
				if matches[id] {
					return id, nil
				}
			}
			return "", nil
		}
	}
	for _, id := range ids {
		detail, err := sessions.Get(ctx, id)
		if err != nil {
			return "", err
		}
		if detail != nil {
			return id, nil
		}
	}
	return "", nil
}

func sessionLookupNeedsAliasResolution(store db.Store, sessions []db.Session) bool {
	aliases, ok := store.(interface{ SessionLookupIDsMayDiffer() bool })
	return len(sessions) > 0 && ok && aliases.SessionLookupIDsMayDiffer()
}
