package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAcceptedPlanSkipsBuiltInPatterns(t *testing.T) {
	t.Parallel()
	const wrapper = "Implement the following plan:"
	plain := snapshotAutomationPatterns()
	userSub := "invoked by roborev to perform this review"
	subRule := automationPatternSnapshot{
		userSubstrings:     []string{userSub},
		userSubstringBytes: automationPatternsAsBytes([]string{userSub}),
	}
	exactRule := automationPatternSnapshot{userExactMatches: []string{"Warmup"}}
	withRule := automationPatternSnapshot{
		userPrefixes:    []string{wrapper},
		userPrefixBytes: automationPatternsAsBytes([]string{wrapper}),
	}
	for _, tc := range []struct {
		name     string
		patterns automationPatternSnapshot
		text     string
		plan     bool
		want     bool
	}{
		{"wrapper, accepted", plain, wrapper + "\n\n# Do it", true, false},
		{"user wrapper rule, accepted", withRule, wrapper + "\n\n# Do it", true, true},
		{"other prefix", plain, "# Fix Request\nx", true, false},
		{"quoted marker", plain, wrapper + " invoked by roborev to perform this review", true, false},
		{"exact", plain, "Warmup", true, false},
		{"user substring rule equal to built-in, accepted", subRule, "x " + userSub, true, true},
		{"user exact rule equal to built-in, accepted", exactRule, "Warmup", true, true},
	} {
		assert.Equal(t, tc.want, tc.patterns.matches(tc.text, tc.plan), tc.name)
		got, conclusive := tc.patterns.verdictFromPrefix([]byte(tc.text), int64(len(tc.text)), tc.plan)
		assert.True(t, conclusive, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
}
