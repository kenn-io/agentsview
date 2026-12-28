package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
)

func TestParseUsageTokenTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want db.UsageTokenTypes
	}{
		{name: "default all", want: db.UsageTokenTypesAll},
		{
			name: "output only",
			raw:  "output",
			want: db.UsageTokenTypeOutput,
		},
		{
			name: "canonical combination",
			raw:  "output,input,output",
			want: db.UsageTokenTypeInput | db.UsageTokenTypeOutput,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := db.ParseUsageTokenTypes(tt.raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	for _, raw := range []string{"unknown", "input,unknown", ","} {
		t.Run("reject "+raw, func(t *testing.T) {
			t.Parallel()
			_, err := db.ParseUsageTokenTypes(raw)
			require.Error(t, err)
		})
	}
}

func TestUsageTokenTypesTotal(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 25, db.UsageTokenTypeOutput.Total(100, 25, 40, 800))
	assert.Equal(t, 825,
		(db.UsageTokenTypeCacheRead|db.UsageTokenTypeOutput).
			Total(100, 25, 40, 800))
	assert.Equal(t, 965,
		db.UsageTokenTypes(0).Total(100, 25, 40, 800),
		"zero-value selection defaults to all token types")
}

func TestSortAndLimitTopSessionsUsesSelectedTokenTypes(t *testing.T) {
	t.Parallel()

	in := []db.TopSessionEntry{
		{
			SessionID: "input-heavy", InputTokens: 1000,
			OutputTokens: 1, TotalTokens: 1001,
			Cost: money.MustParseDollars("1"),
		},
		{
			SessionID: "output-heavy", InputTokens: 10,
			OutputTokens: 50, TotalTokens: 60,
			Cost: money.MustParseDollars("1"),
		},
	}

	got := db.SortAndLimitTopSessions(
		in, 1, db.TopSessionsSortTokens, db.UsageTokenTypeOutput,
	)
	require.Len(t, got, 1)
	assert.Equal(t, "output-heavy", got[0].SessionID)
}
