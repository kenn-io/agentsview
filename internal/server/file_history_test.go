package server

import (
	"encoding/json/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/secrets"
	"strings"
	"testing"
)

func TestEditDiffFileHistory(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: a\n+only a\n*** Update File: b\n+only b\n*** End Patch"
	assert.Equal(t, "*** Update File: b\n+only b", EditDiff("apply_patch", patch, "b", secrets.Redact))
	data, err := json.Marshal(map[string]string{"patch": patch})
	require.NoError(t, err)
	assert.Equal(t, "*** Update File: a\n+only a", EditDiff("Edit", string(data), "a", secrets.Redact))
	assert.Empty(t, EditDiff("apply_patch", patch, "missing", secrets.Redact))
	secret := "AKIA7QHWN2DKR4FYPLJM"
	input, err := json.Marshal(map[string]string{"old_string": strings.Repeat("line\n", 198) + secret, "new_string": "new"})
	require.NoError(t, err)
	rendered := EditDiff("Edit", string(input), "a", secrets.Redact)
	assert.NotContains(t, rendered, secret)
	assert.Contains(t, rendered, "AKIA…PLJM")
}
