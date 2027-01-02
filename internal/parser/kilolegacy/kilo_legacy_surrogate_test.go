package kilolegacy

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBuildKiloLegacyMCPInputJSONSanitizesStringArguments(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		`{"query":"a\ud83db"}`,
		`{"\ud83d":1,"\ud83e":2}`,
	} {
		out := buildKiloLegacyMCPInputJSON(map[string]any{
			"type":      "use_mcp_tool",
			"arguments": raw,
		})
		assert.True(t, jsontext.Value(out).IsValid(), "expected valid JSON for %s, got %s", raw, out)
		assert.Contains(t, out, "\ufffd")
	}
}
