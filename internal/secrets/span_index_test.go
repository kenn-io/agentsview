package secrets

import (
	"math/rand/v2"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSpanIndexFindsOverlapsAndLongerMatches(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		var raw []Match
		for range r.IntN(12) {
			start := r.IntN(20)
			raw = append(raw, Match{Start: start, End: start + 1 + r.IntN(8), Confidence: ConfidenceCandidate})
		}
		sort.Slice(raw, func(i, j int) bool {
			return raw[i].Start < raw[j].Start || raw[i].Start == raw[j].Start && raw[i].End > raw[j].End
		})
		index := newSpanIndex(raw, ConfidenceCandidate)
		for _, m := range raw {
			assert.Equal(t, slices.ContainsFunc(raw, func(o Match) bool {
				return o.Start <= m.Start && o.End >= m.End && o.End-o.Start > m.End-m.Start
			}), index.containsLonger(m), "%v in %v", m, raw)
		}
		start := r.IntN(25)
		probe := Match{Start: start, End: start + 1 + r.IntN(5)}
		assert.Equal(t, slices.ContainsFunc(raw, func(o Match) bool {
			return probe.Start < o.End && o.Start < probe.End
		}), index.overlaps(probe), "%v in %v", probe, raw)
	}
}
