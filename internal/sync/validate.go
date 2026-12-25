package sync

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

const maxPlausibleTokens = db.MaxPlausibleTokens

type validationStats = db.ValidationStats

func validateAndSanitizeContext(
	ctx context.Context,
	s *db.Session, msgs []db.Message, events []db.UsageEvent,
) (validationStats, error) {
	return db.ValidateAndSanitizeContext(ctx, s, msgs, events)
}

func clampedTokens(v int) int {
	return db.ClampParsedTokens(v)
}

func blankImplausibleTimestampPtr(p *string) (*string, bool) {
	return db.BlankImplausibleTimestampPtr(p)
}

func parseStoredTimestamp(s string) (time.Time, bool) {
	return db.ParseStoredTimestamp(s)
}
