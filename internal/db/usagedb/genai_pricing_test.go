package usagedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestGenAIPricingPreservesUpstreamJSON(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	want := db.GenAIPricingDocument{
		Version:   "genai-prices-test",
		SourceRef: "upstream-ref",
		Source:    GenAIPricingSourceFetched,
		Data: []byte(`[
  {"id":"provider","unknown_future_field":{"nested":[1,2,3]}}
]`),
	}

	require.NoError(t, database.UpsertGenAIPricing(t.Context(), want))
	got, err := database.GetGenAIPricing(t.Context())
	require.NoError(t, err)
	require.NotNil(t, got)

	assert.Equal(t, want.Version, got.Version)
	assert.Equal(t, want.SourceRef, got.SourceRef)
	assert.Equal(t, want.Source, got.Source)
	assert.Equal(t, want.Data, got.Data,
		"unknown fields and upstream formatting must survive storage")
	assert.NotEmpty(t, got.UpdatedAt)
}

func TestInsertMissingGenAIPricingRefreshesEmbeddedDocument(t *testing.T) {
	initial := db.GenAIPricingDocument{
		Version:   "old-version",
		SourceRef: "old-ref",
		Source:    db.GenAIPricingSourceEmbedded,
		Data:      []byte(`[{"id":"old"}]`),
	}
	tests := []struct {
		name string
		next db.GenAIPricingDocument
	}{
		{
			name: "version changed",
			next: db.GenAIPricingDocument{
				Version: "new-version", SourceRef: "old-ref",
				Source: db.GenAIPricingSourceEmbedded, Data: []byte(`[{"id":"old"}]`),
			},
		},
		{
			name: "source ref changed",
			next: db.GenAIPricingDocument{
				Version: "old-version", SourceRef: "new-ref",
				Source: db.GenAIPricingSourceEmbedded, Data: []byte(`[{"id":"old"}]`),
			},
		},
		{
			name: "data changed",
			next: db.GenAIPricingDocument{
				Version: "old-version", SourceRef: "old-ref",
				Source: db.GenAIPricingSourceEmbedded, Data: []byte(`[{"id":"new"}]`),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := testDB(t)
			require.NoError(t, database.InsertMissingGenAIPricing(
				t.Context(), initial,
			))
			require.NoError(t, database.InsertMissingGenAIPricing(
				t.Context(), tt.next,
			))

			got, err := database.GetGenAIPricing(t.Context())
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.next.Version, got.Version)
			assert.Equal(t, tt.next.SourceRef, got.SourceRef)
			assert.Equal(t, tt.next.Source, got.Source)
			assert.Equal(t, tt.next.Data, got.Data)
		})
	}
}

func TestInsertMissingGenAIPricingPreservesFetchedDocument(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	fetched := db.GenAIPricingDocument{
		Version:   "fetched-version",
		SourceRef: "fetched-ref",
		Source:    GenAIPricingSourceFetched,
		Data:      []byte(`[{"id":"fetched"}]`),
	}
	require.NoError(t, database.UpsertGenAIPricing(
		t.Context(), fetched,
	))
	require.NoError(t, database.InsertMissingGenAIPricing(
		t.Context(), db.GenAIPricingDocument{
			Version:   "embedded-version",
			SourceRef: "embedded-ref",
			Source:    db.GenAIPricingSourceEmbedded,
			Data:      []byte(`[{"id":"embedded"}]`),
		},
	))

	got, err := database.GetGenAIPricing(t.Context())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, fetched.Version, got.Version)
	assert.Equal(t, fetched.SourceRef, got.SourceRef)
	assert.Equal(t, fetched.Source, got.Source)
	assert.Equal(t, fetched.Data, got.Data)
}
