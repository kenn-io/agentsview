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
		want  TermsPlanPG
	}{
		{"rarest term anchors", []string{"color", "correction"}, []int64{capped, 3004, 600000}, TermsPlanPG{Anchor: 1}},
		{"longest term breaks a tie", []string{"nelca", "mpiiffnj"}, []int64{capped, capped, 600000}, TermsPlanPG{Anchor: 1}},
		{"first term wins an even tie", []string{"alpha", "gamma"}, []int64{7, 7, 600000}, TermsPlanPG{Anchor: 0}},
		{"scope smaller than anchor hits", []string{"alpha", "beta"}, []int64{40, 90, 12}, TermsPlanPG{Anchor: 0, ScanScope: true}},
		{"anchor hits smaller than scope", []string{"alpha", "beta"}, []int64{40, 90, 16787}, TermsPlanPG{Anchor: 0}},
		{"capped anchor in a small scope", []string{"nelca", "nikl"}, []int64{capped, capped, 16787}, TermsPlanPG{Anchor: 0, ScanScope: true}},
		{"capped anchor in a large scope", []string{"nelca", "nikl"}, []int64{capped, capped, termsScopeScanMaxPG + 1}, TermsPlanPG{Anchor: 0}},
		{"no probe scans the scope", []string{"alpha", "gamma"}, nil, TermsPlanPG{Anchor: 0, ScanScope: true}},
		{"no probe anchors on the longest term", []string{"alpha", "correction"}, nil, TermsPlanPG{Anchor: 1, ScanScope: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, PlanTermsPG(tc.terms, tc.hits))
		})
	}
}
