package sourcefile

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIssue1476SourceProofWithheldCoversDeferredAndHardFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  Result
		hard bool
	}{
		{name: "hard failure", hard: true},
		{name: "provider failure", job: Result{ProviderFailureCount: 1}},
		{name: "deferred count", job: Result{DeferredCount: 1}},
		{name: "retry session", job: Result{
			RetrySessionIDs: map[string]bool{"forked-child": true},
		}},
		{name: "legacy retry", job: Result{needsRetry: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.True(t, tc.job.SourceProofWithheld(tc.hard))
		})
	}
	assert.False(t, (&Result{}).SourceProofWithheld(false))
	t.Log("proof gate: hard failure, deferred count, retry session IDs, and legacy retry all withhold")
}
