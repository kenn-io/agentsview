package parser

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestCodexPostReadUsageAccumulationStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	// Ordinal normalization now lives in the sink's Finalize; the post-read
	// work the parser still owns is the per-message usage accumulation.
	messages := make([]ParsedMessage, 1024)
	for i := range messages {
		messages[i] = ParsedMessage{Ordinal: i, HasOutputTokens: true, OutputTokens: 1}
	}
	ctx := testkit.NewCancelOnErrCheckContext(t, 3)

	err := AccumulateMessageTokenUsageContext(ctx, &ParsedSession{}, messages)

	require.ErrorIs(t, err, context.Canceled)
}

func TestUsageEventTokenAggregateStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	events := make([]ParsedUsageEvent, 1024)

	_, _, _, _, err := UsageEventTokenAggregateContext(
		testkit.NewCancelOnErrCheckContext(t, 2), events,
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestTokenCoverageStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	messages := make([]ParsedMessage, 1024)

	_, _, err := (&ParsedSession{}).TokenCoverageContext(
		testkit.NewCancelOnErrCheckContext(t, 2), messages,
	)

	require.ErrorIs(t, err, context.Canceled)
}
