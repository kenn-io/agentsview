package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAnomalyStats_RecordMalformedLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		records []struct {
			agent string
			n     int
		}
		wantByAgent map[string]int
		wantTotal   int
	}{
		{
			name:        "clean run records nothing",
			wantByAgent: nil,
			wantTotal:   0,
		},
		{
			name: "zero and negative counts are ignored",
			records: []struct {
				agent string
				n     int
			}{
				{"claude", 0},
				{"codex", -3},
			},
			wantByAgent: nil,
			wantTotal:   0,
		},
		{
			name: "per-agent breakdown plus grand total",
			records: []struct {
				agent string
				n     int
			}{
				{"claude", 2},
				{"codex", 5},
				{"claude", 3},
			},
			wantByAgent: map[string]int{"claude": 5, "codex": 5},
			wantTotal:   10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var a AnomalyStats
			for _, r := range tt.records {
				a.RecordMalformedLines(r.agent, r.n)
			}
			assert.Equal(t, tt.wantByAgent, a.MalformedLinesByAgent)
			assert.Equal(t, tt.wantTotal, a.MalformedLinesTotal)
		})
	}
}

func TestAnomalyStats_RecordUnknownSchemaSessions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		records []struct {
			agent string
			n     int
		}
		wantByAgent map[string]int
		wantTotal   int
	}{
		{
			name:        "clean run records nothing",
			wantByAgent: nil,
			wantTotal:   0,
		},
		{
			name: "zero and negative counts are ignored",
			records: []struct {
				agent string
				n     int
			}{
				{"antigravity", 0},
				{"antigravity-cli", -2},
			},
			wantByAgent: nil,
			wantTotal:   0,
		},
		{
			name: "per-agent breakdown plus grand total",
			records: []struct {
				agent string
				n     int
			}{
				{"antigravity", 1},
				{"antigravity-cli", 2},
				{"antigravity", 1},
			},
			wantByAgent: map[string]int{"antigravity": 2, "antigravity-cli": 2},
			wantTotal:   4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var a AnomalyStats
			for _, r := range tt.records {
				a.RecordUnknownSchemaSessions(r.agent, r.n)
			}
			assert.Equal(t, tt.wantByAgent, a.UnknownSchemaSessionsByAgent)
			assert.Equal(t, tt.wantTotal, a.UnknownSchemaSessionsTotal)
		})
	}
}

func TestAnomalyStats_RecordGenMetadataWithoutUsage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		records []struct {
			agent string
			n     int
		}
		wantByAgent map[string]int
		wantTotal   int
	}{
		{
			name:        "clean run records nothing",
			wantByAgent: nil,
			wantTotal:   0,
		},
		{
			name: "zero and negative counts are ignored",
			records: []struct {
				agent string
				n     int
			}{
				{"antigravity", 0},
				{"antigravity-cli", -2},
			},
			wantByAgent: nil,
			wantTotal:   0,
		},
		{
			name: "per-agent breakdown plus grand total",
			records: []struct {
				agent string
				n     int
			}{
				{"antigravity", 1},
				{"antigravity-cli", 2},
				{"antigravity", 1},
			},
			wantByAgent: map[string]int{"antigravity": 2, "antigravity-cli": 2},
			wantTotal:   4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var a AnomalyStats
			for _, r := range tt.records {
				a.RecordGenMetadataWithoutUsage(r.agent, r.n)
			}
			assert.Equal(t, tt.wantByAgent, a.GenMetadataWithoutUsageByAgent)
			assert.Equal(t, tt.wantTotal, a.GenMetadataWithoutUsageTotal)
		})
	}
}

func TestAnomalyStats_IsZero(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		a    AnomalyStats
		want bool
	}{
		{"empty", AnomalyStats{}, true},
		{
			name: "malformed only",
			a:    AnomalyStats{MalformedLinesTotal: 1},
			want: false,
		},
		{
			name: "unknown schema only",
			a:    AnomalyStats{UnknownSchemaSessionsTotal: 1},
			want: false,
		},
		{
			name: "gen_metadata without usage only",
			a:    AnomalyStats{GenMetadataWithoutUsageTotal: 1},
			want: false,
		},
		{
			name: "sanitize only",
			a:    AnomalyStats{Sanitize: SanitizeStats{ModelClamped: 1}},
			want: false,
		},
		{
			name: "unsupported source layout only",
			a:    AnomalyStats{UnsupportedSourceLayoutsTotal: 1},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.a.IsZero())
		})
	}
}

func TestAnomalyStats_RecordUnsupportedSourceLayouts(t *testing.T) {
	t.Parallel()
	var a AnomalyStats
	a.RecordUnsupportedSourceLayouts("trae", 2)
	a.RecordUnsupportedSourceLayouts("trae", 1)
	a.RecordUnsupportedSourceLayouts("trae", 0)
	assert.Equal(t, 3, a.UnsupportedSourceLayoutsTotal)
	assert.Equal(t, 3, a.UnsupportedSourceLayoutsByAgent["trae"])
}
