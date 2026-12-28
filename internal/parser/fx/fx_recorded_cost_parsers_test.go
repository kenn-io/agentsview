package fx

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestFxKeepsGatewayCostOnlyWhenBillingIsComplete(t *testing.T) {
	tests := []struct {
		billing  string
		wantCost *int64
	}{
		{"complete", new(int64(1_500_000))},
		{"pending", nil},
		{"incomplete", nil},
		{"", nil},
	}
	for _, tt := range tests {
		t.Run("billing="+tt.billing, func(t *testing.T) {
			dir := t.TempDir()
			usage := `{"schema_version":1,"session_id":"sess","snapshot":{"schema_version":3,"billing":"` +
				tt.billing + `","total_cost":1.5,"models":[{"model":"openai/gpt-5","total_cost":1.5,` +
				`"input_tokens":1000,"output_tokens":100,"cache_read_tokens":200,"cache_write_tokens":0}]}}`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "usage-v2.json"), []byte(usage), 0o644))

			events := fxUsageEvents(dir, "sess", "fx:sess", time.Time{}, time.Time{})
			require.Len(t, events, 1)
			event := events[0]
			assert.Equal(t, 800, event.InputTokens, "fresh input excludes cache reads")
			if tt.wantCost == nil {
				assert.Nil(t, event.Cost)
				assert.Empty(t, event.CostStatus)
				return
			}
			require.NotNil(t, event.Cost)
			assert.Equal(t, *tt.wantCost, event.Cost.Microdollars)
			assert.Equal(t, usagefacts.CostStatusRecorded, event.CostStatus)
		})
	}
}
