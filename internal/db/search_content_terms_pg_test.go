package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlanTermsPG(t *testing.T) {
	capped := int64(TermsRareHitsPG + 1)
	for _, tc := range []struct {
		name  string
		terms []string
		hits  []int64
		scope int64
		want  TermsPlanPG
	}{
		{"rarest term anchors", []string{"color", "correction"}, []int64{capped, 3004}, 600000, TermsPlanPG{Anchor: 1}},
		{"longest term breaks a tie", []string{"nelca", "mpiiffnj"}, []int64{capped, capped}, 600000, TermsPlanPG{Anchor: 1}},
		{"first term wins an even tie", []string{"alpha", "gamma"}, []int64{7, 7}, 600000, TermsPlanPG{Anchor: 0}},
		{"scope smaller than anchor hits", []string{"alpha", "beta"}, []int64{40, 90}, 12, TermsPlanPG{Anchor: 0, ScanScope: true}},
		{"anchor hits smaller than scope", []string{"alpha", "beta"}, []int64{40, 90}, 16787, TermsPlanPG{Anchor: 0}},
		{"capped anchor in a small scope", []string{"nelca", "nikl"}, []int64{capped, capped}, 16787, TermsPlanPG{Anchor: 0, ScanScope: true}},
		{"capped anchor in a large scope", []string{"nelca", "nikl"}, []int64{capped, capped}, termsScopeScanMaxPG + 1, TermsPlanPG{Anchor: 0}},
		{"probed term outranks an unprobed one", []string{"xy", "nelca"}, []int64{-1, capped}, 600000, TermsPlanPG{Anchor: 1}},
		{"no indexable term reads a small scope", []string{"xy", "zq."}, []int64{-1, -1}, 20000, TermsPlanPG{Anchor: 1, ScanScope: true}},
		{"no indexable term reads a large scope in one scan", []string{"xy", "zq."}, []int64{-1, -1}, 600000, TermsPlanPG{Anchor: 1}},
		{"no trigram index reads a large scope in one scan", []string{"alpha", "gamma"}, nil, 600000, TermsPlanPG{Anchor: 0}},
		{"no probe reads the scope", []string{"alpha", "gamma"}, nil, 0, TermsPlanPG{Anchor: 0, ScanScope: true}},
		{"no probe anchors on the longest term", []string{"alpha", "correction"}, nil, 0, TermsPlanPG{Anchor: 1, ScanScope: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, PlanTermsPG(tc.terms, tc.hits, tc.scope))
		})
	}
}

func TestTermsIndexablePG(t *testing.T) {
	// Each case matches whether PostgreSQL 17 plans ILIKE '%term%' on the
	// trigram index.
	for term, want := range map[string]bool{
		"abc": true, "xy": false, "x": false, ".js": true, "xy.": true,
		"a.b": true, "-zz-": true, "--": false, "x2y": true, "über": true,
		"日本語": true, "日本": false,
	} {
		assert.Equal(t, want, TermsIndexablePG(term), term)
	}
}
