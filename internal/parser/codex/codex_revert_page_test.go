package codex

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	revertThread   = "11111111-1111-4111-8111-111111111111"
	revertRollout  = "22222222-2222-4222-8222-222222222222"
	revertRollout1 = "33333333-3333-4333-8333-333333333333"
	revertOther    = "44444444-4444-4444-8444-444444444444"
	revertSpawner  = "55555555-5555-4555-8555-555555555555"
)

// writeRevertRollout writes one rollout into root's 2026/09/01 dated folder.
func writeRevertRollout(t *testing.T, root, key string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(root, "2026", "09", "01")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "rollout-2026-09-01T10-00-00-"+key+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o600))
	return path
}

// revertPageMeta returns a page session_meta; an empty base omits history_base.
func revertPageMeta(id, base string, extra map[string]any) string {
	fields := map[string]any{"history_mode": "paginated"}
	if base != "" {
		fields["history_base"] = map[string]any{
			"thread_id":             base,
			"end_ordinal_exclusive": 3,
		}
	}
	maps.Copy(fields, extra)
	return testjsonl.CodexSessionMetaWithFieldsJSON(
		id, "/work/project", "codex_cli_rs", "2026-09-01T11:00:00Z", fields,
	)
}

func parseRevertSource(t *testing.T, agent parser.AgentType, root, rawID string) *parser.ParsedSession {
	t.Helper()
	provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rawID})
	require.NoError(t, err)
	require.True(t, found, "source for %s", rawID)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	return &outcome.Results[0].Result.Session
}

func sessionIDField(sessionID string) map[string]any {
	if sessionID == "" {
		return nil
	}
	return map[string]any{"session_id": sessionID}
}

func TestCodexRevertPageParentFollowsHistoryBase(t *testing.T) {
	pageKey := revertThread + "_" + revertRollout
	tests := []struct {
		name       string
		agent      parser.AgentType
		headerID   string
		base       string
		wantID     string
		wantParent string
		wantRel    parser.RelationshipType
		sessionID  string // session_meta.session_id; the older header puts the thread here
	}{
		{"base_is_thread", parser.AgentCodex, revertThread, revertThread, "codex:" + pageKey, "codex:" + revertThread, parser.RelContinuation, ""},
		{"base_is_rollout", parser.AgentCodex, revertThread, revertRollout1, "codex:" + pageKey, "codex:" + revertThread + "_" + revertRollout1, parser.RelContinuation, ""},
		{"no_base", parser.AgentCodex, revertThread, "", "codex:" + pageKey, "codex:" + revertThread, parser.RelContinuation, ""},
		{"header_disagrees", parser.AgentCodex, revertOther, revertThread, "codex:" + revertOther, "", "", ""},
		{"traex", parser.AgentTraeX, revertThread, revertThread, "traex:" + pageKey, "traex:" + revertThread, parser.RelContinuation, ""},
		{"older_header_base_is_thread", parser.AgentCodex, revertRollout, revertThread, "codex:" + pageKey, "codex:" + revertThread, parser.RelContinuation, revertThread},
		{"older_header_base_is_rollout", parser.AgentCodex, revertRollout, revertRollout1, "codex:" + pageKey, "codex:" + revertThread + "_" + revertRollout1, parser.RelContinuation, revertThread},
		{"older_header_no_base", parser.AgentCodex, revertRollout, "", "codex:" + pageKey, "codex:" + revertThread, parser.RelContinuation, revertThread},
		{"older_header_traex", parser.AgentTraeX, revertRollout, revertThread, "traex:" + pageKey, "traex:" + revertThread, parser.RelContinuation, revertThread},
		{"older_header_augure_code", parser.AgentAugureCode, revertRollout, revertThread, "augure-code:" + pageKey, "augure-code:" + revertThread, parser.RelContinuation, revertThread},
		// A header id or session_id that disagrees with the file name is no page.
		{"older_header_session_id_disagrees", parser.AgentCodex, revertRollout, revertThread, "codex:" + revertRollout, "", "", revertOther},
		{"older_header_id_disagrees", parser.AgentCodex, revertOther, revertThread, "codex:" + revertOther, "", "", revertThread},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeRevertRollout(t, root, pageKey,
				revertPageMeta(tt.headerID, tt.base, sessionIDField(tt.sessionID)),
				testjsonl.CodexMsgJSON("user", "page prompt", "2026-09-01T11:00:01Z"),
			)
			sess := parseRevertSource(t, tt.agent, root, pageKey)
			assert.Equal(t, tt.wantID, sess.ID)
			assert.Equal(t, tt.wantParent, sess.ParentSessionID)
			assert.Equal(t, tt.wantRel, sess.RelationshipType)
			assert.Equal(t, 1, sess.MessageCount)
		})
	}
}

// A forked thread's revert page carries the fork cutoff Codex copies from the
// thread (forked_from_ordinal_exclusive). A base ending at that cutoff lies in
// history the thread inherited, so the page continues the thread it was forked
// from; a base ending past it is one of the thread's own rollouts.
func TestCodexRevertPageOfForkedThreadFollowsInheritedBase(t *testing.T) {
	pageKey := revertThread + "_" + revertRollout
	tests := []struct {
		name       string
		base       string
		baseEnd    int
		cutoff     any
		wantParent string
	}{
		{"base_is_fork_source", revertOther, 5, 5, "codex:" + revertOther},
		{"inherited_source_page", revertRollout1, 5, 5, "codex:" + revertOther},
		{"own_rollout", revertRollout1, 9, 5, "codex:" + revertThread + "_" + revertRollout1},
		{"no_base", "", 0, 0, "codex:" + revertThread},
		{"no_recorded_cutoff", revertRollout1, 5, nil, "codex:" + revertThread + "_" + revertRollout1},
		{"no_recorded_cutoff_base_is_fork_source", revertOther, 5, nil, "codex:" + revertOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fields := map[string]any{
				"history_mode":   "paginated",
				"forked_from_id": revertOther,
			}
			if tt.base != "" {
				fields["history_base"] = map[string]any{
					"thread_id":             tt.base,
					"end_ordinal_exclusive": tt.baseEnd,
				}
			}
			if tt.cutoff != nil {
				fields["forked_from_ordinal_exclusive"] = tt.cutoff
			}
			root := t.TempDir()
			writeRevertRollout(t, root, pageKey,
				testjsonl.CodexSessionMetaWithFieldsJSON(
					revertThread, "/work/project", "codex_cli_rs", "2026-09-01T11:00:00Z", fields,
				),
				testjsonl.CodexMsgJSON("user", "page prompt", "2026-09-01T11:00:01Z"),
			)
			sess := parseRevertSource(t, parser.AgentCodex, root, pageKey)
			assert.Equal(t, "codex:"+pageKey, sess.ID)
			assert.Equal(t, tt.wantParent, sess.ParentSessionID)
			assert.Equal(t, parser.RelContinuation, sess.RelationshipType)
			assert.Equal(t, 1, sess.MessageCount)
		})
	}
}

func TestCodexRevertPageHelperRejectsNonPages(t *testing.T) {
	plain := "rollout-2026-09-01T10-00-00-" + revertThread + ".jsonl"
	page := "rollout-2026-09-01T10-00-00-" + revertThread + "_" + revertRollout + ".jsonl"
	for _, tc := range []struct {
		name, path, threadID string
	}{
		{"plain_rollout", plain, revertThread},
		{"empty_header_id", page, ""},
		{"not_a_rollout", "notes.jsonl", revertThread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, ok := codexRevertPage(tc.path, tc.threadID, revertThread, "", false)
			assert.False(t, ok)
		})
	}
}

func TestCodexSubagentRevertPageLinksToItsBase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pageKey := revertThread + "_" + revertRollout
	subagentFields := map[string]any{
		"agent_nickname":   "worker",
		"agent_path":       "/root/worker",
		"parent_thread_id": revertSpawner,
		"session_id":       revertSpawner,
		"thread_source":    "subagent",
		"source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{
			"parent_thread_id": revertSpawner,
			"depth":            1,
			"agent_nickname":   "worker",
			"agent_path":       "/root/worker",
		}}},
	}
	writeRevertRollout(t, root, revertThread,
		testjsonl.CodexSubagentSessionMetaJSON(
			revertThread, revertSpawner, "/work/project", "codex_cli_rs", "2026-09-01T10:00:00Z"),
		testjsonl.CodexMsgJSON("assistant", "head work", "2026-09-01T10:00:01Z"),
	)
	writeRevertRollout(t, root, pageKey,
		revertPageMeta(revertThread, revertThread, subagentFields),
		testjsonl.CodexMsgJSON("assistant", "page work", "2026-09-01T11:00:01Z"),
	)

	head := parseRevertSource(t, parser.AgentCodex, root, revertThread)
	assert.Equal(t, "codex:"+revertThread, head.ID)
	assert.Equal(t, "codex:"+revertSpawner, head.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, head.RelationshipType)

	page := parseRevertSource(t, parser.AgentCodex, root, pageKey)
	assert.Equal(t, "codex:"+pageKey, page.ID)
	assert.Equal(t, "codex:"+revertThread, page.ParentSessionID)
	assert.Equal(t, parser.RelContinuation, page.RelationshipType)
	assert.Equal(t, "worker", head.SessionName)
	assert.Equal(t, head.SessionName, page.SessionName, "the page keeps the head's agent-path title")
}

func TestCodexFindSourceResolvesRevertPageID(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dated := filepath.Join(base, "sessions")
	archived := filepath.Join(base, "archived_sessions")
	pageKey := revertThread + "_" + revertRollout
	datedPath := writeRevertRollout(t, dated, pageKey,
		revertPageMeta(revertThread, revertThread, nil),
		testjsonl.CodexMsgJSON("user", "page prompt", "2026-09-01T11:00:01Z"),
	)
	content, err := os.ReadFile(datedPath)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(archived, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(archived, filepath.Base(datedPath)), content, 0o600))

	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{dated, archived}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{FullSessionID: "codex:" + pageKey})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, datedPath, source.DisplayPath, "the dated copy wins over the archived one")

	// The head's id must not resolve to the page.
	_, found, err = provider.FindSource(t.Context(), parser.FindSourceRequest{FullSessionID: "codex:" + revertThread})
	require.NoError(t, err)
	assert.False(t, found)
}

// An older-header page takes its thread's index title, and a subagent page's
// session_id (its spawner) is ignored because it does not match the file name.
func TestCodexOlderHeaderRevertPageTitleAndSubagent(t *testing.T) {
	t.Parallel()
	pageKey := revertThread + "_" + revertRollout
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	writeIndex(t, home, `{"id":"`+revertThread+`","thread_name":"Thread title"}`+"\n", time.Now())
	writeRevertRollout(t, root, pageKey,
		revertPageMeta(revertRollout, revertThread, sessionIDField(revertThread)),
		testjsonl.CodexMsgJSON("user", "page prompt", "2026-09-01T11:00:01Z"),
	)
	page := parseRevertSource(t, parser.AgentCodex, root, pageKey)
	assert.Equal(t, "codex:"+pageKey, page.ID)
	assert.Equal(t, "Thread title", page.SessionName)
	assert.True(t, page.SessionNamePresent)

	subRoot := t.TempDir()
	writeRevertRollout(t, subRoot, pageKey,
		revertPageMeta(revertRollout, revertThread, map[string]any{
			"session_id":    revertSpawner,
			"thread_source": "subagent",
			"source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{
				"parent_thread_id": revertSpawner,
				"depth":            1,
			}}},
		}),
		testjsonl.CodexMsgJSON("assistant", "page work", "2026-09-01T11:00:01Z"),
	)
	sub := parseRevertSource(t, parser.AgentCodex, subRoot, pageKey)
	assert.Equal(t, "codex:"+revertRollout, sub.ID, "a spawner session_id is not the page's thread")
	assert.Equal(t, parser.RelSubagent, sub.RelationshipType)
}

func TestCodexReadThreadNameMapsRevertPageKeyToThread(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	pageKey := revertThread + "_" + revertRollout
	session := filepath.Join(home, "sessions", "2026", "09", "01",
		"rollout-2026-09-01T10-00-00-"+pageKey+".jsonl")
	writeIndex(t, home, `{"id":"`+revertThread+`","thread_name":"Thread title"}`+"\n", time.Now())

	name, ok, err := CodexMetadata{}.ReadThreadName(session, pageKey)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "Thread title", name, "a page takes its thread's index title")
}

// A fork copies the thread's live history, which spans the head rollout and
// its revert pages, so turns replayed from a page must be recognized too.
func TestCodexForkOfRevertedThreadDropsReplayedPageTurns(t *testing.T) {
	const (
		forkID      = "66666666-6666-4666-8666-666666666666"
		headTurn    = "head-turn"
		pageTurn    = "page-turn"
		genuineTurn = "fork-turn"
	)
	root := t.TempDir()
	writeRevertRollout(t, root, revertThread,
		revertPageMeta(revertThread, "", nil),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", headTurn, "2026-09-01T10:00:01Z"),
	)
	pageDir := filepath.Join(root, "2026", "09", "02")
	require.NoError(t, os.MkdirAll(pageDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(pageDir, "rollout-2026-09-02T10-00-00-"+revertThread+"_"+revertRollout+".jsonl"),
		[]byte(testjsonl.JoinJSONL(
			revertPageMeta(revertThread, revertThread, nil),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", pageTurn, "2026-09-02T10:00:01Z"),
		)), 0o600))
	writeRevertRollout(t, root, forkID,
		testjsonl.CodexForkedSessionMetaJSON(forkID, revertThread, "/work/project", "user",
			"2026-09-03T10:00:00Z"),
		testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", "2026-09-03T10:00:00Z"),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", headTurn, "2026-09-03T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "replayed head question", "2026-09-03T10:00:00Z"),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", pageTurn, "2026-09-03T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", "replayed page question", "2026-09-03T10:00:00Z"),
		testjsonl.CodexMsgJSON("assistant", "replayed page answer", "2026-09-03T10:00:00Z"),
		testjsonl.CodexTokenCountJSON("2026-09-03T10:00:00Z", 50_000, 9_000, 0),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", genuineTurn, "2026-09-03T10:00:01Z"),
		testjsonl.CodexMsgJSON("user", "fork question", "2026-09-03T10:00:01Z"),
		testjsonl.CodexMsgJSON("assistant", "fork answer", "2026-09-03T10:00:02Z"),
		testjsonl.CodexTokenCountJSON("2026-09-03T10:00:02Z", 10_000, 500, 0),
	)

	sess := parseRevertSource(t, parser.AgentCodex, root, forkID)

	assert.Equal(t, 2, sess.MessageCount, "only the fork's own turn is kept")
	assert.Equal(t, 500, sess.TotalOutputTokens, "replayed page usage is not billed to the fork")

	for _, warm := range []bool{false, true} {
		name := "cold_inventory"
		if warm {
			name = "warm_inventory"
		}
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("chmod does not remove directory read access on Windows")
			}
			registered, ok := testFactoryFor(parser.AgentCodex)
			require.True(t, ok)
			factory := NewProviderFactory(registered.Definition())
			cfg := parser.ProviderConfig{Roots: []string{root, filepath.Join(root, "missing_archive")}}
			provider := factory.NewProvider(cfg)
			source := requireCodexProviderSource(t, provider, forkID)
			if warm {
				outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
				require.NoError(t, err)
				require.Len(t, outcome.Results, 1)
				require.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
				require.Equal(t, 500, outcome.Results[0].Result.Session.TotalOutputTokens)
			}
			t.Cleanup(func() { assert.NoError(t, os.Chmod(pageDir, 0o755)) })
			require.NoError(t, os.Chmod(pageDir, 0o000))
			_, err := os.ReadDir(pageDir)
			if err == nil {
				t.Skip("the current user bypasses directory permissions")
			}
			require.ErrorIs(t, err, os.ErrPermission)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, parser.DataVersionNeedsRetry, outcome.Results[0].DataVersion)
			assert.Contains(t, outcome.Results[0].RetryReason, "forked from")
			assert.Len(t, outcome.Results[0].Result.Messages, 5, "keep copied history until every parent directory is readable")
			_, _, err = parser.ResolveRawCapturePlan(t.Context(), provider, source)
			require.ErrorIs(t, err, parser.ErrInvalidRawCapturePlan, "raw capture must not silently omit parent pages")

			require.NoError(t, os.Chmod(pageDir, 0o755))
			// Sync constructs providers per parse; the shared inventory must
			// recover without changes to the fork's source file.
			provider = factory.NewProvider(cfg)
			outcome, err = provider.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			result := outcome.Results[0]
			assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
			assert.Empty(t, result.RetryReason)
			require.Len(t, result.Result.Messages, 2)
			assert.Equal(t, "fork question", result.Result.Messages[0].Content)
			assert.Equal(t, "fork answer", result.Result.Messages[1].Content)
			assert.Equal(t, 500, result.Result.Session.TotalOutputTokens)
			plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
			require.NoError(t, err)
			assert.True(t, supported)
			assert.Len(t, plan.Entries, 3, "capture the fork, parent head, and parent page")
		})
	}
}

func TestCodexForkWithOnlyParentPageNeedsRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeRevertRollout(t, root, revertThread+"_"+revertRollout,
		revertPageMeta(revertThread, revertThread, nil),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", testkit.TimeEarly),
	)
	writeRevertRollout(t, root, revertOther,
		testjsonl.CodexForkedSessionMetaJSON(revertOther, revertThread, "/work/project", "user", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "copied head question", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "page-turn", testkit.TimeEarly),
		testjsonl.CodexMsgJSON("user", "copied page question", testkit.TimeEarly),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "child question", testkit.TimeEarlyS1),
	)
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source := requireCodexProviderSource(t, provider, revertOther)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionNeedsRetry, outcome.Results[0].DataVersion)
	assert.Contains(t, outcome.Results[0].RetryReason, "forked from")
	assert.Len(t, outcome.Results[0].Result.Messages, 3, "keep the history until its parent can be resolved")

	writeRevertRollout(t, root, revertThread,
		revertPageMeta(revertThread, "", nil),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "head-turn", testkit.TimeEarly),
	)
	outcome, err = provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
	assert.Empty(t, outcome.Results[0].RetryReason)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	assert.Equal(t, "child question", outcome.Results[0].Result.Messages[0].Content)
}

func TestCodexForkDoesNotRepeatParentTokenCount(t *testing.T) {
	root := t.TempDir()
	parent := revertThread
	fork := revertOther
	writeRevertRollout(t, root, parent,
		testjsonl.CodexSessionMetaJSON(parent, "/work/project", "codex_cli_rs", "2026-09-01T10:01:00Z"),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "turn-1", "2026-09-01T10:01:00Z"),
		testjsonl.CodexMsgJSON("user", "test", "2026-09-01T10:01:01Z"),
		testjsonl.CodexMsgJSON("assistant", "ok", "2026-09-01T10:01:02Z"),
		codexTokenCountTotalsLine(t, "2026-09-01T10:01:03Z", 100, 17, 0, 100, 17, 0),
	)
	writeRevertRollout(t, root, fork,
		testjsonl.CodexSessionMetaWithFieldsJSON(fork, "/work/project", "codex_cli_rs", "2026-09-01T10:02:00Z",
			map[string]any{
				"forked_from_id": parent,
				"history_mode":   "paginated",
				"history_base":   map[string]any{"thread_id": parent, "end_ordinal_exclusive": 5},
			}),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "turn-2", "2026-09-01T10:02:00Z"),
		testjsonl.CodexMsgJSON("user", "test", "2026-09-01T10:02:01Z"),
		codexTokenCountTotalsLine(t, "2026-09-01T10:02:03Z", 100, 17, 0, 100, 17, 0),
	)
	p := parseRevertSource(t, parser.AgentCodex, root, parent)
	f := parseRevertSource(t, parser.AgentCodex, root, fork)
	require.Equal(t, 17, p.TotalOutputTokens)
	require.Equal(t, 0, f.TotalOutputTokens, "fork must not repeat the parent's output")
}
