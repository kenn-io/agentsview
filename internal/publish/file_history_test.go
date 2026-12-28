package publish

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/secrets"
)

func TestEditDiffFileHistory(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Update File: a\n+only a\n*** Update File: b\n+only b\n*** End Patch"
	assert.Equal(t, "*** Update File: b\n+only b", EditDiff("apply_patch", patch, "b", secrets.Redact, 200))
	data, err := json.Marshal(map[string]string{"patch": patch})
	require.NoError(t, err)
	assert.Equal(t, "*** Update File: a\n+only a", EditDiff("Edit", string(data), "a", secrets.Redact, 200))
	data, err = json.Marshal(map[string]string{"input": patch})
	require.NoError(t, err)
	assert.Equal(t, "*** Update File: b\n+only b", EditDiff("apply_patch", string(data), "b", secrets.Redact, 200))
	secret := "AKIA7QHWN2DKR4FYPLJM"
	input, err := json.Marshal(map[string]string{"old_string": secret, "new_string": "new"})
	require.NoError(t, err)
	rendered := EditDiff("Edit", string(input), "a", secrets.Redact, 200)
	assert.NotContains(t, rendered, secret)
	assert.Contains(t, rendered, "AKIA…PLJM")
}
