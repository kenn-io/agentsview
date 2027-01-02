package codebuff

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestCodebuffRejectsDamagedToolCallID(t *testing.T) {
	t.Parallel()

	raw := `[{"id":"m1","variant":"ai","blocks":[{"type":"tool","toolName":"read","toolCallId":"call-\ud83d","input":{}}]}]`
	_, err := decodeCodebuffMessages(strings.NewReader(raw), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "codebuff:root")
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
