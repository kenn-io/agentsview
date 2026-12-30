package muse

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestMusePersonalFixture(t *testing.T) {
	t.Parallel()
	provider, ok := newTestProvider(parser.AgentType("muse-personal"), parser.ProviderConfig{Roots: []string{filepath.Join("..", "testdata", "muse_personal")}, Machine: "fixture"})
	require.True(t, ok, "Muse Personal must have a distinct registered provider")
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 3)
	checked := false
	for _, source := range sources {
		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.True(t, out.ForceReplace)
		result := out.Results[0].Result
		assert.Empty(t, result.Session.UsageEvents)
		assert.Empty(t, result.Session.ParentSessionID)
		assert.Empty(t, result.Session.SessionName)
		if result.Session.SourceSessionID == "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" {
			assert.Equal(t, parser.SessionKindMuseBackground, result.Session.SessionKind, "the fixture's run opens with a scheduler.cron user item")
		} else {
			assert.Empty(t, result.Session.SessionKind)
		}
		if result.Session.SourceSessionID != "11111111-2222-4333-8444-555555555555" {
			continue
		}
		checked = true
		assert.Equal(t, "muse-personal:11111111-2222-4333-8444-555555555555", result.Session.ID)
		require.Len(t, result.Messages, 11)
		assert.Equal(t, 2, result.Session.UserMessageCount)
		assert.Equal(t, parser.RoleUser, result.Messages[0].Role)
		assert.Contains(t, result.Messages[0].Content, "kite-chart.png")
		assert.Equal(t, parser.RoleSystem, result.Messages[1].Role)
		assert.Equal(t, "Synthetic reasoning text for the fixture.", result.Messages[2].ThinkingText)
		assert.Equal(t, "commentary", result.Messages[3].SourceSubtype)
		assert.Equal(t, "Checking the synthetic inventory now.", *result.Messages[3].DialogueText)
		require.Len(t, result.Messages[4].ToolCalls, 1)
		assert.Equal(t, "Read", result.Messages[4].ToolCalls[0].Category)
		require.Len(t, result.Messages[4].ToolCalls[0].ResultEvents, 1)
		assert.Equal(t, "synthetic widget inventory: 3 widgets", result.Messages[4].ToolCalls[0].ResultEvents[0].Content)
		assert.Equal(t, `{"ok":true,"items":1}`, result.Messages[5].ToolCalls[0].ResultEvents[0].Content)
		assert.True(t, result.Messages[8].IsCompactBoundary)
		assert.Equal(t, "2026-10-05T15:06:00Z", result.Messages[8].Timestamp.Format("2006-01-02T15:04:05Z07:00"))
		for _, msg := range result.Messages {
			assert.Empty(t, msg.ToolResults)
			assert.Empty(t, msg.Model)
		}
	}
	assert.True(t, checked, "the main fixture's content must be checked")
}

// TestMusePersonalSourceSessionKind checks the synthetic samples under
// testdata/muse_personal/sources. Each models one value of the top-level
// source that Muse Personal stamps on its first user-role item.
func TestMusePersonalSourceSessionKind(t *testing.T) {
	for _, tc := range []struct {
		fixture   string
		wantKind  string
		wantUsers int
	}{
		// Scheduled jobs and Muse's own upkeep are automated, like roborev.
		// The cron sample opens with a runtime.chats context item before its
		// first user item, and a later injected approval adds a second user
		// message.
		{"scheduler-cron", parser.SessionKindMuseBackground, 2},
		{"runtime-action", parser.SessionKindMuseBackground, 1},
		{"runtime-self-improvement", parser.SessionKindMuseBackground, 1},
		{"runtime-feed", parser.SessionKindMuseBackground, 1},
		{"runtime-proactivity", parser.SessionKindMuseBackground, 1},
		// Delegated browser work and subagent runs are headless workers.
		{"runtime-browser-input", parser.SessionKindNonInteractive, 1},
		{"runtime-subagent", parser.SessionKindNonInteractive, 1},
		{"runtime-carry-out", parser.SessionKindNonInteractive, 2},
		{"runtime-task-updates", parser.SessionKindNonInteractive, 1},
		// Conversations with the person. A context item can come before the
		// first user item and carry a different source.
		{"chat-after-context-stamp", "", 2},
		{"voice-call", "", 1},
		{"onboarding", "", 1},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("..", "testdata", "muse_personal", "sources", tc.fixture+".jsonl"))
			require.NoError(t, err)
			p, path := musePersonalTestProvider(t, "")
			testkit.WriteSourceFile(t, path, string(body))
			out := musePersonalTestParse(t, p)
			require.Len(t, out.Results, 1)
			sess := out.Results[0].Result.Session
			assert.Zero(t, sess.MalformedLines)
			assert.Equal(t, tc.wantKind, sess.SessionKind)
			assert.Equal(t, tc.wantUsers, sess.UserMessageCount)
		})
	}
}

func TestMusePersonalSessionKindUsesFirstUserItem(t *testing.T) {
	// item omits the source key when source is empty.
	item := func(seq int, source, role, text string) string {
		sourceField := ""
		if source != "" {
			sourceField = fmt.Sprintf(`"source":%q,`, source)
		}
		return fmt.Sprintf(`{"type":"item","seq":%d,%s"created_at":"2026-10-05T15:04:06Z","item":{"type":"message","role":%q,"text":%q}}`+"\n", seq, sourceField, role, text)
	}
	const (
		banner   = "[Subagent Context] You are running as a subagent (depth 1/2); your completed results are delivered to your parent agent automatically, so do not busy-poll for status."
		subagent = banner + "\n\nSummarize the notes."
		carryOut = "Carry out this assignment end to end, then report the result.\n\nRead the status page."
		task     = "## Task and updates\nRead the status page."
	)
	for _, tc := range []struct {
		name, body, wantKind, wantFirst string
	}{
		{"lowest sequence, not first line", item(1, "runtime", "user", "hello") + item(0, "scheduler.cron", "user", "run"), parser.SessionKindMuseBackground, "run"},
		{"delegated source", item(0, "runtime.browser_input", "user", "browse"), parser.SessionKindNonInteractive, "browse"},
		{"background source on a non-user item", item(0, "scheduler.cron", "developer", "context") + item(1, "runtime", "user", "hello"), "", "hello"},
		{"same sequence keeps file order", item(0, "runtime", "user", "hello") + item(0, "scheduler.cron", "user", "run"), "", "hello"},
		// Only the first user item counts, even when it carries a context source.
		{"context source on the first user item", item(0, "runtime.skill_invalidation", "user", "context") + item(1, "scheduler.cron", "user", "run"), "", "context"},
		{"background source on a later user item", item(0, "runtime", "user", "hello") + item(1, "runtime.feed", "user", "feed"), "", "hello"},
		{"no user item", item(0, "scheduler.cron", "assistant", "done"), "", ""},
		{"user item without a source", item(0, "", "user", "hello"), "", "hello"},
		{"source matching is exact", item(0, "Scheduler.Cron", "user", "run"), "", "run"},
		{"malformed line before the first user item", "{malformed\n" + item(1, "scheduler.cron", "user", "run"), parser.SessionKindMuseBackground, "run"},
		{"malformed first user line falls through to the next", "{malformed\n" + item(1, "runtime", "user", "hello"), "", "hello"},
		// The subagent envelope counts only on plain runtime, as the first user item.
		{"subagent envelope on plain runtime", item(0, "runtime", "user", subagent), parser.SessionKindNonInteractive, subagent},
		{"subagent envelope on another source", item(0, "runtime.voice_audio", "user", subagent), "", subagent},
		{"subagent envelope on a later user item", item(0, "runtime", "user", "hello") + item(1, "runtime", "user", subagent), "", "hello"},
		{"subagent envelope must open the message", item(0, "runtime", "user", "note: "+subagent), "", "note: " + subagent},
		// The banner must be the whole first line, with a numeric depth.
		{"truncated subagent banner", item(0, "runtime", "user", "[Subagent Context] You are running as a subagent (depth "), "", "[Subagent Context] You are running as a subagent (depth "},
		{"subagent banner without a numeric depth", item(0, "runtime", "user", strings.Replace(banner, "1/2", "x/y", 1)), "", strings.Replace(banner, "1/2", "x/y", 1)},
		{"subagent banner with text after it", item(0, "runtime", "user", banner+" Summarize."), "", banner + " Summarize."},
		{"subagent banner at depth 2/2", item(0, "runtime", "user", strings.Replace(banner, "1/2", "2/2", 1)), parser.SessionKindNonInteractive, strings.Replace(banner, "1/2", "2/2", 1)},
		// Delegated assignments on plain runtime are headless workers too.
		{"carry-out assignment on plain runtime", item(0, "runtime", "user", carryOut), parser.SessionKindNonInteractive, carryOut},
		{"task and updates on plain runtime", item(0, "runtime", "user", task), parser.SessionKindNonInteractive, task},
		{"carry-out assignment on a voice source", item(0, "runtime.voice_audio", "user", carryOut), "", carryOut},
		{"carry-out assignment on a later user item", item(0, "runtime", "user", "hello") + item(1, "runtime", "user", carryOut), "", "hello"},
		{"carry-out wording must open the message", item(0, "runtime", "user", "Please "+carryOut), "", "Please " + carryOut},
		// Each assignment opener must be the whole first line.
		{"longer task heading", item(0, "runtime", "user", "## Task and updates for the kitchen remodel\nPlan it."), "", "## Task and updates for the kitchen remodel\nPlan it."},
		{"carry-out line with text after it", item(0, "runtime", "user", "Carry out this assignment end to end, then report the result. Thanks!"), "", "Carry out this assignment end to end, then report the result. Thanks!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := musePersonalTestProvider(t, tc.body)
			out := musePersonalTestParse(t, p)
			require.Len(t, out.Results, 1)
			sess := out.Results[0].Result.Session
			assert.Equal(t, tc.wantKind, sess.SessionKind)
			assert.Equal(t, tc.wantFirst, sess.FirstMessage, "the preview comes from the same first user item")
		})
	}
}

func TestMusePersonalSubagentParentLink(t *testing.T) {
	const (
		parent   = "77777777-8888-4999-8aaa-bbbbbbbbbbbb"
		other    = "99999999-aaaa-4bbb-8ccc-dddddddddddd"
		envelope = "[Subagent Context] You are running as a subagent (depth 1/2); your completed results are delivered to your parent agent automatically, so do not busy-poll for status.\n"
	)
	t.Run("fixture", func(t *testing.T) {
		body, err := os.ReadFile(filepath.Join("..", "testdata", "muse_personal", "sources", "runtime-subagent.jsonl"))
		require.NoError(t, err)
		p, path := musePersonalTestProvider(t, "")
		testkit.WriteSourceFile(t, path, string(body))
		out := musePersonalTestParse(t, p)
		require.Len(t, out.Results, 1)
		sess := out.Results[0].Result.Session
		assert.Equal(t, parser.SessionKindNonInteractive, sess.SessionKind)
		assert.Equal(t, "muse-personal:"+parent, sess.ParentSessionID, "the requester agent id names the parent session; Your session is ignored")
		assert.Equal(t, parser.RelSubagent, sess.RelationshipType)
	})
	item := func(seq int, source, text string) string {
		return fmt.Sprintf(`{"type":"item","seq":%d,"source":%q,"created_at":"2026-10-05T15:04:06Z","item":{"type":"message","role":"user","text":%q}}`+"\n", seq, source, text)
	}
	requester := func(id string) string { return "- Requester agent id: " + id + ".\n" }
	for _, tc := range []struct {
		name, body, wantKind, wantParent string
	}{
		{"blank line before the fields", item(0, "runtime", envelope+"\n"+requester(parent)), parser.SessionKindNonInteractive, parent},
		{"requester without trailing period", item(0, "runtime", envelope+"- Requester agent id: "+parent+"\n\nDo the work."), parser.SessionKindNonInteractive, parent},
		{"no requester field", item(0, "runtime", envelope+"- Label: "+other+".\n"), parser.SessionKindNonInteractive, ""},
		{"only Your session", item(0, "runtime", envelope+"- Your session: "+parent+".\n"), parser.SessionKindNonInteractive, ""},
		{"two different requesters", item(0, "runtime", envelope+requester(parent)+requester(other)), parser.SessionKindNonInteractive, ""},
		{"repeated same requester", item(0, "runtime", envelope+requester(parent)+requester(parent)), parser.SessionKindNonInteractive, parent},
		{"requester is the session itself", item(0, "runtime", envelope+requester(musePersonalTestID)), parser.SessionKindNonInteractive, ""},
		{"requester not a field line", item(0, "runtime", envelope+"Requester agent id: "+parent+".\n"), parser.SessionKindNonInteractive, ""},
		{"label inside a longer word", item(0, "runtime", envelope+"- XRequester agent id: "+parent+".\n"), parser.SessionKindNonInteractive, ""},
		{"malformed id", item(0, "runtime", envelope+"- Requester agent id: "+parent+"0.\n"), parser.SessionKindNonInteractive, ""},
		// The fields end at the first line that is not a field; the
		// delegated task after them may quote other IDs.
		{"task body quotes another requester", item(0, "runtime", envelope+requester(parent)+"\nForward this:\n"+requester(other)), parser.SessionKindNonInteractive, parent},
		{"requester only in the task body", item(0, "runtime", envelope+"- Depth: 1/2.\n\n"+requester(other)), parser.SessionKindNonInteractive, ""},
		{"requester outside the subagent envelope", item(0, "runtime", requester(parent)), "", ""},
		{"requester on delegated browser work", item(0, "runtime.browser_input", envelope+requester(parent)), parser.SessionKindNonInteractive, ""},
		{"requester on a carry-out assignment", item(0, "runtime", "Carry out this assignment end to end, then report the result.\n"+requester(parent)), parser.SessionKindNonInteractive, ""},
		{"banner line with trailing text", item(0, "runtime", strings.TrimSuffix(envelope, "\n")+" Extra.\n"+requester(parent)), "", ""},
		{"requester on a later user item", item(0, "runtime", "hello") + item(1, "runtime", envelope+requester(parent)), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := musePersonalTestProvider(t, tc.body)
			out := musePersonalTestParse(t, p)
			require.Len(t, out.Results, 1)
			sess := out.Results[0].Result.Session
			assert.Equal(t, tc.wantKind, sess.SessionKind)
			if tc.wantParent == "" {
				assert.Empty(t, sess.ParentSessionID)
				assert.Equal(t, parser.RelNone, sess.RelationshipType)
				return
			}
			assert.Equal(t, "muse-personal:"+tc.wantParent, sess.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, sess.RelationshipType)
		})
	}
}

func TestMusePersonalSessionKindWaitsForCompleteTail(t *testing.T) {
	t.Parallel()
	run := `{"type":"item","seq":0,"source":"scheduler.cron","created_at":"2026-10-05T15:04:06Z","item":{"type":"message","role":"user","text":"run"}}`
	p, path := musePersonalTestProvider(t, run)
	out := musePersonalTestParse(t, p)
	assert.Empty(t, out.Results, "an unterminated first user item is not published")
	testkit.WriteSourceFile(t, path, musePersonalTestHeader+run+"\n")
	out = musePersonalTestParse(t, p)
	require.Len(t, out.Results, 1)
	assert.Equal(t, parser.SessionKindMuseBackground, out.Results[0].Result.Session.SessionKind)
}

func TestMusePersonalHeaderFieldsMatchExactJSONNames(t *testing.T) {
	t.Parallel()
	p, path := musePersonalTestProvider(t, "")
	header := strings.Replace(musePersonalTestHeader, `"type"`, `"Type"`, 1)
	require.NoError(t, os.WriteFile(path, []byte(header+musePersonalTestItem(0, `{"type":"message","role":"user","text":"hello"}`)), 0o600))

	sources, err := p.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, sources)
}

const (
	musePersonalTestID     = "11111111-2222-4333-8444-555555555555"
	musePersonalTestHeader = `{"type":"session_header","version":1,"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z"}` + "\n"
)

func musePersonalTestProvider(t *testing.T, body string) (parser.Provider, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "agent-66666666-7777-4888-8999-000000000000", "sessions", musePersonalTestID+".jsonl")
	testkit.WriteSourceFile(t, path, musePersonalTestHeader+body)
	p, ok := newTestProvider(parser.AgentType("muse-personal"), parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	return p, path
}

func musePersonalTestItem(seq int, item string) string {
	return fmt.Sprintf(`{"type":"item","seq":%d,"source":"runtime.future","created_at":"2026-10-05T15:04:06Z","item":%s}`+"\n", seq, item)
}

func musePersonalTestParse(t *testing.T, p parser.Provider) parser.ParseOutcome {
	t.Helper()
	sources, err := p.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	out, err := p.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	return out
}

func TestMusePersonalOccurrencePairing(t *testing.T) {
	t.Parallel()
	call := `{"type":"function_call","call_id":"same","name":"exec","arguments":"{\"x\":1}"}`
	output := func(text string) string {
		return fmt.Sprintf(`{"type":"function_call_output","call_id":"same","output":%q,"success":false}`, text)
	}
	p, _ := musePersonalTestProvider(t,
		musePersonalTestItem(0, output("before"))+
			musePersonalTestItem(1, call)+musePersonalTestItem(2, output("first"))+
			musePersonalTestItem(3, call)+musePersonalTestItem(4, output("second"))+
			musePersonalTestItem(5, call)+musePersonalTestItem(6, call)+musePersonalTestItem(7, output("ambiguous")))
	out := musePersonalTestParse(t, p)
	require.Len(t, out.Results, 1)
	msgs := out.Results[0].Result.Messages
	require.Len(t, msgs, 6)
	assert.Equal(t, parser.RoleTool, msgs[0].Role)
	assert.Equal(t, "before", msgs[0].Content)
	assert.Equal(t, "first", msgs[1].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "error", msgs[1].ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, "second", msgs[2].ToolCalls[0].ResultEvents[0].Content)
	assert.Empty(t, msgs[3].ToolCalls[0].ResultEvents)
	assert.Empty(t, msgs[4].ToolCalls[0].ResultEvents)
	assert.Equal(t, parser.RoleTool, msgs[5].Role)
	assert.Equal(t, "ambiguous", msgs[5].Content)
	assert.Equal(t, "tool_result", msgs[5].SourceSubtype)
	for _, m := range msgs {
		assert.Empty(t, m.ToolResults)
	}
}

func TestMusePersonalReplayAndSequenceOrder(t *testing.T) {
	t.Parallel()
	one := musePersonalTestItem(9, `{"type":"message","role":"user","text":"first"}`)
	different := musePersonalTestItem(9, `{"type":"message","role":"assistant","text":"different"}`)
	checkpoint := `{"type":"compaction_checkpoint","checkpoint_seq":0,"created_at":1791212760,"summary":"summary","details_json":"hidden replacement"}` + "\n"
	p, _ := musePersonalTestProvider(t, one+one+checkpoint+different+musePersonalTestItem(1, `{"type":"future","text":"SECRET","output":"SECRET"}`)+"{malformed\n")
	out := musePersonalTestParse(t, p)
	assert.Equal(t, 1, out.Results[0].Result.Session.MalformedLines)
	msgs := out.Results[0].Result.Messages
	require.Len(t, msgs, 4)
	assert.Equal(t, "first", msgs[1].Content)
	assert.True(t, msgs[2].IsCompactBoundary)
	assert.Equal(t, "summary", msgs[2].Content)
	assert.Equal(t, "different", msgs[3].Content)
	assert.NotEqual(t, msgs[1].SourceUUID, msgs[3].SourceUUID)
	assert.Contains(t, msgs[1].SourceUUID, "item:9:")
	assert.Equal(t, "runtime.future", msgs[0].SourceType)
	assert.Equal(t, "unsupported:item:future", msgs[0].SourceSubtype)
	assert.Equal(t, musePersonalUnsupportedContent, msgs[0].Content)
	assert.NotContains(t, msgs[0].Content, "SECRET")
	assert.NotContains(t, msgs[2].Content, "hidden replacement")
}

func TestMusePersonalDefersUnterminatedTail(t *testing.T) {
	t.Parallel()
	for _, tail := range []string{`{"type":"item"`, strings.TrimSuffix(musePersonalTestItem(1, `{"type":"message","role":"assistant","text":"complete JSON but no newline"}`), "\n")} {
		p, path := musePersonalTestProvider(t, musePersonalTestItem(0, `{"type":"message","role":"user","text":"prefix"}`)+tail)
		out := musePersonalTestParse(t, p)
		assert.Empty(t, out.Results)
		assert.False(t, out.ResultSetComplete)
		assert.False(t, out.ForceReplace)
		testkit.WriteSourceFile(t, path, musePersonalTestHeader+musePersonalTestItem(0, `{"type":"message","role":"user","text":"replacement"}`))
		out = musePersonalTestParse(t, p)
		require.Len(t, out.Results, 1)
		require.Len(t, out.Results[0].Result.Messages, 1)
		assert.Equal(t, "replacement", out.Results[0].Result.Messages[0].Content)
	}
}

func TestMusePersonalAdvisoryIndex(t *testing.T) {
	for _, tc := range []struct{ name, index, want string }{
		{"missing", "", "2026-10-05T15:04:06Z"},
		{"trailing JSON", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T16:00:00Z"}]} {}`, "2026-10-05T15:04:06Z"},
		{"oversized", `{"version":1,"padding":"` + strings.Repeat("x", musePersonalIndexLimit) + `"}`, "2026-10-05T15:04:06Z"},
		{"wrong creation", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:04Z","updated_at":"2026-10-05T16:00:00Z"}]}`, "2026-10-05T15:04:06Z"},
		{"ordered duplicate", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T15:04:05Z"},{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T16:00:00Z"},{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T18:00:00Z"}]}`, "2026-10-05T16:00:00Z"},
		{"same creation instant", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T17:04:05+02:00","updated_at":"2026-10-05T16:00:00Z"}]}`, "2026-10-05T16:00:00Z"},

		{"invalid", "{", "2026-10-05T15:04:06Z"},
		{"unknown version", `{"version":2,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T16:00:00Z"}]}`, "2026-10-05T15:04:06Z"},
		{"matched", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T16:00:00Z","item_count":1,"transcript_path":"11111111-2222-4333-8444-555555555555.jsonl"}]}`, "2026-10-05T16:00:00Z"},
		{"stale", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"66666666-7777-4888-8999-000000000000","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T15:04:05Z"}]}`, "2026-10-05T15:04:06Z"},
		{"wrong agent", `{"version":1,"sessions":[{"session_id":"11111111-2222-4333-8444-555555555555","agent_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","created_at":"2026-10-05T15:04:05Z","updated_at":"2026-10-05T16:00:00Z"}]}`, "2026-10-05T15:04:06Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, path := musePersonalTestProvider(t, musePersonalTestItem(0, `{"type":"message","role":"user","text":"hello"}`))
			if tc.index != "" {
				testkit.WriteSourceFile(t, filepath.Join(filepath.Dir(path), "sessions.json"), tc.index)
			}
			out := musePersonalTestParse(t, p)
			require.Len(t, out.Results, 1)
			sess := out.Results[0].Result.Session
			assert.Equal(t, tc.want, sess.EndedAt.Format(time.RFC3339))
			assert.Equal(t, 1, sess.MessageCount)
		})
	}
}

func TestMusePersonalLateSignedThinkingFixture(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(filepath.Join("..", "testdata", "muse_personal", "seq-inversion.jsonl"))
	require.NoError(t, err)
	p, path := musePersonalTestProvider(t, "")
	testkit.WriteSourceFile(t, path, string(body))
	out := musePersonalTestParse(t, p)
	require.Len(t, out.Results, 1)
	r := out.Results[0].Result
	assert.Zero(t, r.Session.MalformedLines)
	assert.False(t, r.Session.IsTruncated)
	require.Len(t, r.Messages, 4)
	assert.Equal(t, "start", r.Messages[0].Content)
	assert.Equal(t, "consider", r.Messages[1].ThinkingText)
	assert.Equal(t, "2026-10-05T15:04:07.074Z", r.Messages[1].Timestamp.Format(time.RFC3339Nano))
	assert.Equal(t, "2026-10-05T15:04:07Z", r.Messages[2].Timestamp.Format(time.RFC3339Nano))
	assert.Equal(t, "commentary", r.Messages[2].SourceSubtype)
	assert.Equal(t, "working", r.Messages[2].Content)
	assert.Equal(t, "done", r.Messages[3].Content)
	for i, m := range r.Messages {
		assert.Contains(t, m.SourceUUID, fmt.Sprintf(":item:%d:1", i))
	}
}

func TestMusePersonalUnknownDiscriminators(t *testing.T) {
	for _, tc := range []struct{ name, record, want string }{
		{"record", `{"type":"future_record","source":"runtime.future","created_at":"2026-10-05T15:04:06Z","text":"opaque-sentinel-body"}` + "\n", "unsupported:record:future_record"},
		{"role", musePersonalTestItem(0, `{"type":"message","role":"future_role","text":"opaque-sentinel-body"}`), "unsupported:role:future_role"},
		{"part", musePersonalTestItem(0, `{"type":"message_parts","role":"user","parts":[{"type":"future_part","text":"opaque-sentinel-body"}]}`), "unsupported:part:future_part"},
		{"delimiter", musePersonalTestItem(0, `{"type":"future_\n]body","text":"opaque-sentinel-body"}`), "unsupported:item:future___body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := musePersonalTestProvider(t, tc.record)
			out := musePersonalTestParse(t, p)
			require.Len(t, out.Results, 1)
			require.Len(t, out.Results[0].Result.Messages, 1)
			msg := out.Results[0].Result.Messages[0]
			assert.Equal(t, musePersonalUnsupportedContent, msg.Content)
			assert.Equal(t, tc.want, msg.SourceSubtype)
			assert.Equal(t, "runtime.future", msg.SourceType)
		})
	}
}

func TestMusePersonalFutureRecordTimestampShapes(t *testing.T) {
	for _, timestamp := range []string{`"2026-10-05T15:04:06Z"`, `1791212646`} {
		t.Run(timestamp, func(t *testing.T) {
			p, _ := musePersonalTestProvider(t, `{"type":"future_record","created_at":`+timestamp+`,"opaque":"private-body"}`+"\n")
			result := musePersonalTestParse(t, p).Results[0].Result
			assert.Zero(t, result.Session.MalformedLines)
			require.Len(t, result.Messages, 1)
			assert.Equal(t, musePersonalUnsupportedContent, result.Messages[0].Content)
			assert.Contains(t, result.Messages[0].SourceSubtype, "future_record")
			assert.NotContains(t, result.Messages[0].Content, "private-body")
		})
	}
}
