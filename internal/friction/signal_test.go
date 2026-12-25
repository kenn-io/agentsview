package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRulesVersionCurrent(t *testing.T) {
	for version, want := range map[string]bool{
		RulesVersion:          true,
		SkippedRulesVersion:   true,
		"friction-v100":       true,
		"friction-v2":         false,
		"friction-v3":         false,
		"friction-v9":         false,
		"":                    false,
		"friction-v2:skipped": false,
	} {
		assert.Equal(t, want, RulesVersionCurrent(version), version)
	}
}
