package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPlanTermsPG(t *testing.T) {
	capped := int64(TermsRareHitsPG + 1)
	for _, tc := range []struct {
		name    string
		terms   []string
		hits    []int64
		scope   int64
		want    TermsPlanPG
		archive int64
	}{
		{"rarest term anchors", []string{"color", "correction"}, []int64{capped, 3004}, 600000, TermsPlanPG{Anchor: 1}, 720000},
		{"longest term breaks a tie", []string{"nelca", "mpiiffnj"}, []int64{capped, capped}, 600000, TermsPlanPG{Anchor: 1}, 720000},
		{"first term wins an even tie", []string{"alpha", "gamma"}, []int64{7, 7}, 600000, TermsPlanPG{Anchor: 0}, 720000},
		{"scope smaller than anchor hits", []string{"alpha", "beta"}, []int64{40, 90}, 12, TermsPlanPG{Anchor: 0, ScanScope: true}, 720000},
		{"anchor hits smaller than scope", []string{"alpha", "beta"}, []int64{40, 90}, 16787, TermsPlanPG{Anchor: 0}, 720000},
		{"capped anchor in a small scope", []string{"nelca", "nikl"}, []int64{capped, capped}, 16787, TermsPlanPG{Anchor: 0, ScanScope: true}, 720000},
		{"exact recount anchors archive-wide", []string{"color", "mpiiffnj"}, []int64{6000, 7000}, 100000, TermsPlanPG{Anchor: 0}, 1000000},
		{"capped anchor in a selective large scope", []string{"mpiiffnj", "clkpjj"}, []int64{50001, 50001}, 68896, TermsPlanPG{Anchor: 0, ScanScope: true}, 741911},
		{"capped anchor in a large scope", []string{"nelca", "nikl"}, []int64{capped, capped}, termsScopeScanMaxPG + 1, TermsPlanPG{Anchor: 0}, 300000},
		{"probed term outranks an unprobed one", []string{"xy", "nelca"}, []int64{-1, capped}, 600000, TermsPlanPG{Anchor: 1}, 720000},
		{"no indexable term reads a small scope", []string{"xy", "zq."}, []int64{-1, -1}, 20000, TermsPlanPG{Anchor: 1, ScanScope: true}, 720000},
		{"no indexable term reads a large scope in one scan", []string{"xy", "zq."}, []int64{-1, -1}, 600000, TermsPlanPG{Anchor: 1}, 720000},
		{"no trigram index reads a large scope in one scan", []string{"alpha", "gamma"}, nil, 600000, TermsPlanPG{Anchor: 0}, 720000},
		{"an unknown archive size reads a large scope in one scan", []string{"alpha", "gamma"}, nil, 600000, TermsPlanPG{Anchor: 0}, 0},
		{"no trigram index reads a large scope that is a small share of the archive", []string{"alpha", "gamma"}, nil, 60000, TermsPlanPG{Anchor: 0, ScanScope: true}, 3000000},
		{"no trigram index reads a large share of the archive in one scan", []string{"alpha", "gamma"}, nil, 60000, TermsPlanPG{Anchor: 0}, 400000},
		{"no probe reads the scope", []string{"alpha", "gamma"}, nil, 0, TermsPlanPG{Anchor: 0, ScanScope: true}, 720000},
		{"no probe anchors on the longest term", []string{"alpha", "correction"}, nil, 0, TermsPlanPG{Anchor: 1, ScanScope: true}, 720000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, PlanTermsPG(tc.terms, tc.hits, tc.scope, tc.archive))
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
