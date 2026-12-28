package claude

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestClaudeTranscriptLaunchedRuns(t *testing.T) {
	t.Parallel()
	use := func(uuid, parent, id, command string) string {
		return `{"type":"assistant","uuid":"` + uuid + `","parentUuid":"` + parent + `","timestamp":"2026-10-01T10:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":` + strconv.Quote(command) + `}}]}}`
	}
	res := func(uuid, parent, id, output string) string {
		return `{"type":"user","uuid":"` + uuid + `","parentUuid":"` + parent + `","timestamp":"2026-10-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":` + strconv.Quote(output) + `}]}}`
	}
	content := strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Review"}}`,
		use("a1", "u1", "call-1", "codex exec review"),
		res("r1", "a1", "call-1", testkit.CodexBannerFor(testkit.LaunchedID)),
		use("a2", "r1", "call-2", "claude -p --session-id "+testkit.LaunchedOther+" review"),
		use("a3", "a2", "call-3", "cat run.log"),
		res("r3", "a3", "call-3", testkit.CodexBannerFor("99999999-9999-4999-8999-999999999999")),
	}, "\n") + "\n"
	sess, _ := runClaudeParserTest(t, "launcher.jsonl", content)
	assert.Equal(t, []string{testkit.LaunchedOther, "codex:" + testkit.LaunchedID}, sess.LaunchedRuns)
}
