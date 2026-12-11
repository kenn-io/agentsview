package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRulesVersionCurrent(t *testing.T) {
	for version, want := range map[string]bool{
		RulesVersion:          true,
		SkippedRulesVersion:   true,
		"friction-v10":        true,
		"friction-v2":         false,
		"":                    false,
		"friction-v2:skipped": false,
		"friction-vX":         true,
		"friction-v+2":        true,
		"friction-v10:future": true,
	} {
		assert.Equal(t, want, RulesVersionCurrent(version), version)
	}
}
