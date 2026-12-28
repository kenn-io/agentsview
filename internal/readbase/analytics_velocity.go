package readbase

import (
	"context"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

func (s *Analytics) GetAnalyticsVelocity(
	ctx context.Context, f db.AnalyticsFilter,
) (analyticsdb.VelocityResponse, error) {
	sessions, err := s.analyticsSessions(ctx, f)
	if err != nil {
		return analyticsdb.VelocityResponse{}, err
	}
	if len(sessions) == 0 {
		return analyticsdb.VelocityResponse{
			ByAgent:      []analyticsdb.VelocityBreakdown{},
			ByComplexity: []analyticsdb.VelocityBreakdown{},
		}, nil
	}

	sessionIDs := make([]string, 0, len(sessions))
	sessionInfo := make(map[string]analyticsdb.VelocitySession, len(sessions))
	for _, sess := range sessions {
		sessionIDs = append(sessionIDs, sess.ID)
		sessionInfo[sess.ID] = analyticsdb.VelocitySession{
			Agent:        sess.Agent,
			MessageCount: sess.MessageCount,
		}
	}
	if strings.TrimSpace(f.Model) != "" {
		stats, err := s.getAnalyticsFilteredMessageStats(
			ctx, sessionIDs, f,
		)
		if err != nil {
			return analyticsdb.VelocityResponse{}, err
		}
		for _, sid := range sessionIDs {
			info := sessionInfo[sid]
			info.MessageCount = stats[sid].Messages
			sessionInfo[sid] = info
		}
	}

	var velocities map[string]analyticsdb.SessionVelocity
	if strings.TrimSpace(f.Model) != "" {
		scope, err := s.readMessageScope(ctx, sessionIDs, f, false, ClickHouseVelocityCharsSQL)
		if err != nil {
			return analyticsdb.VelocityResponse{}, err
		}
		velocities = analyticsdb.SessionVelocities(scope.TimingBySession())
	} else {
		velocities, err = s.backend.VelocitySessions(
			ctx, sessionIDs, f, analyticsLocation(f.Timezone),
		)
	}
	if err != nil {
		return analyticsdb.VelocityResponse{}, err
	}
	var toolCounts map[string]int
	if strings.TrimSpace(f.Model) != "" {
		toolCounts, err = s.filteredToolCounts(
			ctx, sessionIDs, f,
		)
	} else {
		toolCounts, err = s.backend.VelocityToolCounts(ctx, sessionIDs, f)
	}
	if err != nil {
		return analyticsdb.VelocityResponse{}, err
	}

	return analyticsdb.BuildVelocityResponseFromSessions(sessionIDs, sessionInfo, velocities, toolCounts), nil
}
