package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlanTermsPG(t *testing.T) {
	capped := int64(TermsRareHitsPG + 1)
	// probed marks a count capped when it reached either count's limit.
	probed := func(hits []int64) []TermsCountPG {
		if hits == nil {
			return nil
		}
		counts := make([]TermsCountPG, len(hits))
		for i, n := range hits {
			counts[i] = TermsCountPG{Hits: n, Capped: n == capped || n > TermsRecountCapPG}
		}
		return counts
	}
	for _, tc := range []struct {
		name    string
		terms   []string
		hits    []int64
		scope   int64
		want    TermsPlanPG
		archive int64
		counts  []TermsCountPG
	}{
		{"rarest term anchors", []string{"color", "correction"}, []int64{capped, 3004}, 600000, TermsPlanPG{Anchor: 1}, 720000, nil},
		{"longest term breaks a tie", []string{"nelca", "mpiiffnj"}, []int64{capped, capped}, 600000, TermsPlanPG{Anchor: 1}, 720000, nil},
		{"first term wins an even tie", []string{"alpha", "gamma"}, []int64{7, 7}, 600000, TermsPlanPG{Anchor: 0}, 720000, nil},
		{"scope smaller than anchor hits", []string{"alpha", "beta"}, []int64{40, 90}, 12, TermsPlanPG{Anchor: 0, ScanScope: true}, 720000, nil},
		{"anchor hits smaller than scope", []string{"alpha", "beta"}, []int64{40, 90}, 16787, TermsPlanPG{Anchor: 0}, 720000, nil},
		{"capped anchor in a small scope", []string{"nelca", "nikl"}, []int64{capped, capped}, 16787, TermsPlanPG{Anchor: 0, ScanScope: true}, 720000, nil},
		{"exact recount anchors archive-wide", []string{"color", "mpiiffnj"}, []int64{6000, 7000}, 100000, TermsPlanPG{Anchor: 0}, 1000000, nil},
		{
			"exact recount at the first cap anchors archive-wide",
			[]string{"color", "mpiiffnj"},
			nil, 100000,
			TermsPlanPG{Anchor: 0},
			1000000,
			[]TermsCountPG{{Hits: capped}, {Hits: 7000}},
		},
		{"capped anchor in a selective large scope", []string{"mpiiffnj", "clkpjj"}, []int64{50001, 50001}, 68896, TermsPlanPG{Anchor: 0, ScanScope: true}, 741911, nil},
		{"capped anchor at least as large as the scope", []string{"nelca", "nikl"}, []int64{50001, 50001}, 50001, TermsPlanPG{Anchor: 0, ScanScope: true}, 300000, nil},
		{"capped anchor in a large scope", []string{"nelca", "nikl"}, []int64{capped, capped}, termsScopeScanMaxPG + 1, TermsPlanPG{Anchor: 0}, 300000, nil},
		{"probed term outranks an unprobed one", []string{"xy", "nelca"}, []int64{-1, capped}, 600000, TermsPlanPG{Anchor: 1}, 720000, nil},
		{"no indexable term reads a small scope", []string{"xy", "zq."}, []int64{-1, -1}, 20000, TermsPlanPG{Anchor: 1, ScanScope: true}, 720000, nil},
		{"no indexable term reads a large scope in one scan", []string{"xy", "zq."}, []int64{-1, -1}, 600000, TermsPlanPG{Anchor: 1}, 720000, nil},
		{"no trigram index reads a large scope in one scan", []string{"alpha", "gamma"}, nil, 600000, TermsPlanPG{Anchor: 0}, 720000, nil},
		{"an unknown archive size reads a large scope in one scan", []string{"alpha", "gamma"}, nil, 600000, TermsPlanPG{Anchor: 0}, 0, nil},
		{"no trigram index reads a large scope that is a small share of the archive", []string{"alpha", "gamma"}, nil, 60000, TermsPlanPG{Anchor: 0, ScanScope: true}, 3000000, nil},
		{"no trigram index reads a large share of the archive in one scan", []string{"alpha", "gamma"}, nil, 60000, TermsPlanPG{Anchor: 0}, 400000, nil},
		{"no probe reads the scope", []string{"alpha", "gamma"}, nil, 0, TermsPlanPG{Anchor: 0, ScanScope: true}, 720000, nil},
		{"no probe anchors on the longest term", []string{"alpha", "correction"}, nil, 0, TermsPlanPG{Anchor: 1, ScanScope: true}, 720000, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := tc.counts
			if counts == nil {
				counts = probed(tc.hits)
			}
			assert.Equal(t, tc.want, PlanTermsPG(tc.terms, counts, tc.scope, tc.archive))
		})
	}
}

func TestTermsIndexablePG(t *testing.T) {
	// Each case matches whether PostgreSQL 17 plans ILIKE '%term%' on the
	// trigram index in both an en_US.UTF-8 and a C locale database.
	for term, want := range map[string]bool{
		"abc": true, "xy": false, "x": false, ".js": true, "xy.": true,
		"a.b": false, "-a": false, ".c": false, "ab.c": true, "-zz-": true, "--": false, "x2y": true, "über": true,
		"üx": false, "日本語": false, "日本": false, "Ⅰa": false, "Ⅰabc": true,
	} {
		assert.Equal(t, want, TermsIndexablePG(term), term)
	}
}
