package kimi

import (
	"testing"

	"go.kenn.io/agentsview/internal/parsertest"
)

func TestKimiCompaction(t *testing.T) {
	const root = "../testdata/data-version-corpus/"
	sess, msgs, err := parseKimiSessionForTest(t, root+"kimi/abc123/compact/wire.jsonl", "project", "local")
	parsertest.CheckCompaction(t, sess, msgs, err, "kimi:abc123:compact", "")
}
