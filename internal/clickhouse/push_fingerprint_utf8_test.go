package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFingerprintAcceptsBrokenToolName(t *testing.T) {
	t.Parallel()
	broken, err := hashJSON("s1", []string{"Ba\xffsh"})
	require.NoError(t, err)
	plain, err := hashJSON("s1", []string{"Bash"})
	require.NoError(t, err)
	assert.NotEqual(t, plain, broken)
}
