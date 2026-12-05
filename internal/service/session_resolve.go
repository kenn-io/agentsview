package service

import (
	"context"
	"errors"
	"slices"

	"go.kenn.io/agentsview/internal/db"
)

// CandidateOrderAPIVersion is the first API that resolves candidates in order.
const CandidateOrderAPIVersion = 46

// ResolveLegacySessionID selects the first existing ID from the given candidates.
func ResolveLegacySessionID(ctx context.Context, store db.Store, sessions SessionService, ids []string) (string, error) {
	// Exact filtering keeps host copies from crowding out candidates. Hosted
	// aliases can map a requested ID to another ID or report ambiguity, so
	// ordered Get calls decide those cases as the per-prefix lookup did.
	page, err := store.ListSessions(ctx, db.SessionFilter{IDs: ids, IDsExact: true, Limit: db.MaxSessionLimit})
	if err != nil {
		identity, ok := errors.AsType[*db.SessionIdentityError](err)
		if !ok || identity.State != "ambiguous" {
			return "", err
		}
	} else if aliases, ok := store.(interface{ SessionLookupIDsMayDiffer() bool }); len(page.Sessions) == 0 || !ok || !aliases.SessionLookupIDsMayDiffer() {
		for _, id := range ids {
			if slices.ContainsFunc(page.Sessions, func(s db.Session) bool { return s.ID == id }) {
				return id, nil
			}
		}
		return "", nil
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
