package ingest_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/secrets"
)

// A session with over 1 MiB of content scans its fields on several
// goroutines. Each finding must still name the field it came from, in the
// order the fields appear, with offsets inside that field.
func TestScanSecretsFromMessagesParallelKeepsFieldPositions(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		prev := runtime.GOMAXPROCS(2)
		t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	}
	pad := strings.Repeat("plain log line\n", 40000) // 600,000 bytes
	messages := []db.Message{
		{
			SessionID: "s", Ordinal: 0,
			Content: pad + " AKIA7QHWN2DKR4FYPLJM",
			ToolCalls: []db.ToolCall{
				{
					InputJSON: `{"token":"ghp_8Hk3Wn7Dz4Rp2Vx9Mb6Tj0Qc5Lm1Yp8Bv4Hg"}`,
					ResultEvents: []db.ToolResultEvent{
						{Content: "nothing here"},
						{Content: pad + " sk-ant-api03-Xa9Kd03Lm5Qp7Rt2Vw8Zb4"},
					},
				},
				{ResultContent: "xoxb-549271836401-fHk7Bm3Pz9Wt5Vx2Yq8Nc"},
			},
		},
		{SessionID: "s", Ordinal: 1, Content: "no secrets"},
	}

	findings, definite := ingest.ScanSecretsFromMessages(db.Session{}, messages, secrets.ScanDefinite)

	type position struct {
		location    string
		ordinal     int
		call, event int
		rule        string
		start       int
	}
	index := func(p *int) int {
		if p == nil {
			return -1
		}
		return *p
	}
	got := make([]position, 0, len(findings))
	for _, f := range findings {
		got = append(got, position{f.LocationKind, f.MessageOrdinal, index(f.CallIndex), index(f.EventIndex), f.RuleName, f.MatchStart})
	}
	require.Equal(t, []position{
		{"message", 0, -1, -1, "aws-access-key", 600001},
		{"tool_input", 0, 0, -1, "github-pat", 10},
		{"tool_result_event", 0, 0, 1, "anthropic-key", 600001},
		{"tool_result", 0, 1, -1, "slack-token", 0},
	}, got)
	assert.Equal(t, 4, definite)
}

func TestScanSecretsFromMessagesSplitPatch(t *testing.T) {
	for _, field := range []string{"patchText", "input"} {
		t.Run(field, func(t *testing.T) {
			input := `{"` + field + `":"*** Begin Patch\n*** Add File: a\n+AKIA7QHWN2DKR4FYPLJM\n*** Delete File: b\n*** Delete File: c\n*** End Patch"}`
			var calls []db.ToolCall
			for _, path := range []string{"a", "b", "c"} {
				calls = append(calls, db.ToolCall{ToolName: "apply_patch", ToolUseID: "same", FilePath: path, InputJSON: input})
			}
			calls = append(calls, db.ToolCall{ToolName: "apply_patch", ToolUseID: "same", FilePath: "d", InputJSON: strings.Replace(input, "File: a", "File: d", 1)})
			findings, count := ingest.ScanSecretsFromMessages(db.Session{}, []db.Message{{ToolCalls: calls}}, secrets.ScanDefinite)
			require.Equal(t, 2, count)
			require.Len(t, findings, 2)
			assert.Equal(t, 0, *findings[0].CallIndex)
			assert.Equal(t, 3, *findings[1].CallIndex)
		})
	}
}
