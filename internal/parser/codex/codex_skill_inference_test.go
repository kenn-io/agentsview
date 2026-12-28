package codex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestParseCodexSessionInfersSkillName(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "index", "data-analytics:index")
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("skill-read", "/tmp", "user", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "use the dashboard skill", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{
			"cmd": "sed -n '1,220p' '" + path + "'",
		}, testkit.TimeEarlyS5),
	)

	_, msgs := runCodexParserTest(t, "skill-read.jsonl", content, false)

	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "data-analytics:index", msgs[1].ToolCalls[0].SkillName)
}

func TestParseCodexSessionInfersSkillNameFromSessionCwd(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "index", "data-analytics:index")
	cwd := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("skill-read", cwd, "user", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "use the dashboard skill", testkit.TimeEarlyS1),
		testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{
			"cmd": "sed -n '1,220p' skills/index/SKILL.md",
		}, testkit.TimeEarlyS5),
	)

	_, msgs := runCodexParserTest(t, "skill-read.jsonl", content, false)

	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "data-analytics:index", msgs[1].ToolCalls[0].SkillName)
}

func TestParseCodexSessionFromInfersSkillNameFromSeededCwd(t *testing.T) {
	t.Parallel()
	path := testkit.WriteTestSkill(t, "index", "data-analytics:index")
	cwd := filepath.Dir(filepath.Dir(filepath.Dir(path)))

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("inc-skill", cwd, "codex_cli_rs", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "use the dashboard skill", testkit.TimeEarlyS1),
	)
	file := testkit.CreateFile(t, "incremental-skill.jsonl", initial)
	_, msgs, err := parseCodexTestSession(t, file, "local", false)
	require.NoError(t, err)

	info, err := os.Stat(file)
	require.NoError(t, err)
	offset := info.Size()

	appended := testjsonl.CodexFunctionCallArgsJSON(
		"exec_command", map[string]any{
			"cmd": "sed -n '1,220p' skills/index/SKILL.md",
		}, testkit.TimeLateS5)
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	newMsgs, _, _, err := parseCodexTestSessionFrom(t, file, offset, len(msgs), false)
	require.NoError(t, err)
	require.Len(t, newMsgs, 1)
	require.Len(t, newMsgs[0].ToolCalls, 1)
	assert.Equal(t, "data-analytics:index", newMsgs[0].ToolCalls[0].SkillName)
}
