package sshremote

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportServeErrorKeepsMessageWithInvalidUTF8Path(t *testing.T) {
	t.Parallel()
	var stderr strings.Builder
	code := reportServeError(&stderr, &ServeError{Code: CodeInternal, Message: "open /data/\xff: denied"})
	assert.Equal(t, ServeExitCode, code)

	var got ServeError
	require.NoError(t, json.Unmarshal([]byte(stderr.String()), &got))
	assert.Equal(t, ServeError{Code: CodeInternal, Message: "open /data/\ufffd: denied"}, got)
}
