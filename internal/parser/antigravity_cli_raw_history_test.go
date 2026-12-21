package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAntigravityCaptureKeepsCaseDifferingLegacyPrompt(t *testing.T) {
	scope := antigravityCaptureScope{prompt: "fix the login bug"}
	assert.True(t, scope.keeps([]byte(`{"display":"Fix the login bug","timestamp":1779000000000,"workspace":"/workspace/project"}`)))
}
