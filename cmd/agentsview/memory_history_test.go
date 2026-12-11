package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	histA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	histB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	histC = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

var (
	hintSessionRe  = regexp.MustCompile(`session_id "([^"]+)"`)
	hintRelationRe = regexp.MustCompile(`parent_session_id whose relationship is ([a-z]+(?: or [a-z]+)*)`)
)

func writeHistoryRollout(t *testing.T, root, stamp, key string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(root, "2026", "09", "01")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "rollout-2026-09-01T"+stamp+"-"+key+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o600))
	return path
}

func historyTurn(turnID, text, ts string) []string {
	return []string{
		testjsonl.CodexTurnContextWithIDJSON("m", turnID, ts),
		testjsonl.CodexMsgJSON("user", text, ts),
		testjsonl.CodexMsgJSON("assistant", "ok", ts),
	}
}

func historyMeta(id, ts string, extra map[string]any) string {
	return testjsonl.CodexSessionMetaWithFieldsJSON(id, "/tmp", "codex_cli_rs", ts, extra)
}

// followHint does what the compaction hint tells an agent to do. It returns
// the messages of the sessions the hint names and, separately, those it
// finds only by walking up parent_session_id, which the hint says to confirm.
func followHint(t *testing.T, agent parser.AgentType, root, sessionID, transcript string) (named, ancestors string) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	var hint bytes.Buffer
	require.NoError(t, printCompactionHistoryHint(&hint, &agenthook.SessionStartInput{
		CommonInput: agenthook.CommonInput{SessionID: sessionID, TranscriptPath: transcript},
		Source:      agenthook.SessionSourceCompact,
	}))
	var follow []string
	if m := hintRelationRe.FindStringSubmatch(hint.String()); m != nil {
		follow = strings.Split(m[1], " or ")
	}
	read := func(id string, into *strings.Builder) *db.Session {
		s, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, s, "hint names %s", id)
		msgs, err := database.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		for _, msg := range msgs {
			into.WriteString(msg.Content + "\n")
		}
		return s
	}
	var own, walked strings.Builder
	for _, m := range hintSessionRe.FindAllStringSubmatch(hint.String(), -1) {
		id := m[1]
		if agent == parser.AgentCodex {
			id = "codex:" + id
		}
		s := read(id, &own)
		for s.ParentSessionID != nil && slices.Contains(follow, s.RelationshipType) {
			s = read(*s.ParentSessionID, &walked)
		}
	}
	return own.String(), walked.String()
}

func TestCompactionHintReachesHistoryInheritedThroughForks(t *testing.T) {
	root := t.TempDir()
	decide := historyTurn("t1", "retry limit is five", "2026-09-01T10:00:01Z")
	middle := historyTurn("t2", "bravo", "2026-09-01T10:10:01Z")
	writeHistoryRollout(t, root, "10-00-00", histA,
		append([]string{historyMeta(histA, "2026-09-01T10:00:00Z", nil)}, decide...)...)
	b := []string{historyMeta(histB, "2026-09-01T10:10:00Z", map[string]any{"forked_from_id": histA})}
	writeHistoryRollout(t, root, "10-10-00", histB, slices.Concat(b, decide, middle)...)
	c := []string{historyMeta(histC, "2026-09-01T10:20:00Z", map[string]any{"forked_from_id": histB})}
	path := writeHistoryRollout(t, root, "10-20-00", histC,
		slices.Concat(c, decide, middle, historyTurn("t3", "charlie", "2026-09-01T10:20:01Z"))...)

	own, ancestors := followHint(t, parser.AgentCodex, root, histC, path)
	assert.Contains(t, own, "charlie")
	assert.Contains(t, ancestors, "bravo", "turn inherited from the fork's parent")
	assert.Contains(t, ancestors, "retry limit is five", "turn inherited through two forks")
}

func TestCompactionHintKeepsTurnsAForkDroppedUnconfirmed(t *testing.T) {
	root := t.TempDir()
	first := historyTurn("t1", "retry limit is three", "2026-09-01T10:00:01Z")
	writeHistoryRollout(t, root, "10-00-00", histA, slices.Concat(
		[]string{historyMeta(histA, "2026-09-01T10:00:00Z", nil)}, first,
		historyTurn("t2", "retry limit is nine", "2026-09-01T10:30:01Z"))...)
	b := []string{historyMeta(histB, "2026-09-01T11:00:00Z", map[string]any{"forked_from_id": histA})}
	path := writeHistoryRollout(t, root, "11-00-00", histB,
		slices.Concat(b, first, historyTurn("t3", "charlie", "2026-09-01T11:00:01Z"))...)

	own, ancestors := followHint(t, parser.AgentCodex, root, histB, path)
	assert.NotContains(t, own, "retry limit is nine", "turn the fork dropped")
	assert.Contains(t, ancestors, "retry limit is three", "turn from before the fork")
}

func TestCompactionHintReachesEveryRevertPage(t *testing.T) {
	root := t.TempDir()
	const page1 = "11111111-1111-4111-8111-111111111111"
	const page2 = "22222222-2222-4222-8222-222222222222"
	writeHistoryRollout(t, root, "10-00-00", histA, append(
		[]string{historyMeta(histA, "2026-09-01T10:00:00Z", nil)},
		historyTurn("t1", "alpha", "2026-09-01T10:00:01Z")...)...)
	writeHistoryRollout(t, root, "10-10-00", histA+"_"+page1, append(
		[]string{historyMeta(histA, "2026-09-01T10:10:00Z", map[string]any{"history_base": map[string]any{"thread_id": histA}})},
		historyTurn("t2", "retry limit is five", "2026-09-01T10:10:01Z")...)...)
	path := writeHistoryRollout(t, root, "10-20-00", histA+"_"+page2, append(
		[]string{historyMeta(histA, "2026-09-01T10:20:00Z", map[string]any{"history_base": map[string]any{"thread_id": page1}})},
		historyTurn("t3", "charlie", "2026-09-01T10:20:01Z")...)...)

	own, ancestors := followHint(t, parser.AgentCodex, root, histA, path)
	assert.Contains(t, own, "charlie")
	assert.Contains(t, own+ancestors, "retry limit is five", "turn from the first revert page")
	assert.Contains(t, own+ancestors, "alpha")
}

func TestCompactionHintReachesHistoryBeforeAClaudeFork(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "proj")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	row := func(sid, typ, uuid, parent, ts, text, extra string) string {
		p := "null"
		if parent != "" {
			p = `"` + parent + `"`
		}
		return `{"type":"` + typ + `","uuid":"` + uuid + `","parentUuid":` + p + `,"timestamp":"` + ts + `","sessionId":"` + sid + `"` + extra +
			`,"cwd":"/tmp","message":{"role":"` + typ + `","content":"` + text + `"}}`
	}
	forked := `,"forkedFrom":{"sessionId":"` + histA + `"}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, histA+".jsonl"), []byte(testjsonl.JoinJSONL(
		row(histA, "user", "u1", "", "2026-09-01T10:00:00Z", "retry limit is five", ""),
		row(histA, "assistant", "a1", "u1", "2026-09-01T10:00:01Z", "noted", ""),
	)), 0o600))
	path := filepath.Join(dir, histB+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		row(histB, "user", "u1", "", "2026-09-01T10:00:00Z", "retry limit is five", forked),
		row(histB, "assistant", "a1", "u1", "2026-09-01T10:00:01Z", "noted", forked),
		row(histB, "user", "u2", "a1", "2026-09-01T11:00:00Z", "carry on", ""),
		row(histB, "assistant", "a2", "u2", "2026-09-01T11:00:01Z", "carrying on", ""),
	)), 0o600))

	own, ancestors := followHint(t, parser.AgentClaude, root, histB, path)
	assert.Contains(t, own, "carry on")
	assert.Contains(t, ancestors, "retry limit is five", "turn from before the fork")
}
