package sessionwrite

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

const maxPlausibleTokens = db.MaxPlausibleTokens

type ValidationStats = db.ValidationStats

func validateAndSanitizeContext(
	ctx context.Context,
	s *db.Session, msgs []db.Message, events []db.UsageEvent,
) (ValidationStats, error) {
	return db.ValidateAndSanitizeContext(ctx, s, msgs, events)
}

func ClampedTokens(v int) int {
	return db.ClampParsedTokens(v)
}

func blankImplausibleTimestampPtr(p *string) (*string, bool) {
	return db.BlankImplausibleTimestampPtr(p)
}

func parseStoredTimestamp(s string) (time.Time, bool) {
	return db.ParseStoredTimestamp(s)
}
