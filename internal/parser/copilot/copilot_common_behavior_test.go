package copilot

import (
	"testing"

	"go.kenn.io/agentsview/internal/parsertest"
)

func TestCopilotCompaction(t *testing.T) {
	const root = "../testdata/data-version-corpus/"
	sess, msgs, _, err := parseCopilotTestSession(t, root+"copilot/session-state/compact.jsonl", "local")
	parsertest.CheckCompaction(t, sess, msgs, err, "copilot:compact", "Read files")
}
