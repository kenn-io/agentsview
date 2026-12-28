package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkParentCacheDefersCountsUntilHistoryBase(t *testing.T) {
	root := t.TempDir()
	count := codexTokenCountTotalsLine(t, testkit.TimeEarly, 100, 17, 0, 100, 17, 0)
	meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly)
	turn := testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", testkit.TimeEarly)
	parent := testjsonl.JoinJSONL(meta, turn, count)
	parentPath := writeRevertRollout(t, root, revertThread, meta, turn, count)
	writeFork := func(id string, base bool) string {
		fields := map[string]any{"forked_from_id": revertThread}
		if base {
			fields["history_base"] = map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)}
		}
		return writeRevertRollout(t, root, id,
			testjsonl.CodexSessionMetaWithFieldsJSON(id, "/work/project", "user", testkit.TimeEarly, fields),
			turn,
			testjsonl.CodexMsgJSON("assistant", "copied answer", testkit.TimeEarly),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", testkit.TimeEarlyS1),
			testjsonl.CodexMsgJSON("user", "continue", testkit.TimeEarlyS1), count)
	}
	noBasePath := writeFork(revertOther, false)
	basedPath := writeFork(revertSpawner, true)
	factory, ok := testFactoryFor(parser.AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).(*codexProvider)
	noBase, messages, err := p.parseSessionContext(t.Context(), noBasePath, "", false)
	require.NoError(t, err)
	assert.Equal(t, 17, noBase.TotalOutputTokens)
	require.Len(t, messages, 2) // The second row carries the fork's usage.
	assert.Equal(t, "continue", messages[0].Content)

	info, err := os.Stat(parentPath)
	require.NoError(t, err)
	keys := []codexParentTurnCacheKey{codexParentTurnCacheKeyFor(parentPath, info)}
	history, cached := p.parentTurnCache.Get(keys)
	require.True(t, cached, "the copied fork must cache its parent's turns")
	assert.Contains(t, history.turnIDs, "parent-turn")
	// A fork without a history base cannot use these digests. Inspect the
	// existing cache instead of measuring time or adding instrumentation.
	assert.Empty(t, history.tokenCounts, "a turn-only lookup must not retain parent token-count digests")

	// Reuse the same provider and cache: the turn-only entry must not prevent
	// a later fork with a base from recognizing its inherited count.
	based, messages, err := p.parseSessionContext(t.Context(), basedPath, "", false)
	require.NoError(t, err)
	assert.Zero(t, based.TotalOutputTokens)
	require.Len(t, messages, 1)
	assert.Equal(t, "continue", messages[0].Content)
	history, cached = p.parentTurnCache.Get(keys)
	require.True(t, cached)
	assert.Contains(t, history.turnIDs, "parent-turn")
	assert.Len(t, history.tokenCounts, 1)
}

func TestCodexForkTokenCountBoundary(t *testing.T) {
	for _, tc := range []struct {
		name                                                           string
		page, compressed, laterCollision, after, ordinal, originalOnly bool
		ownReply, precedingCount, noTotal, noBase                      bool
		want                                                           int
	}{
		{name: "bytes"},
		{name: "compressed", compressed: true},
		{name: "later collision", laterCollision: true, want: 5},
		{name: "page bytes", page: true},
		{name: "page after", page: true, after: true, want: 17},
		{name: "page ordinal unavailable", page: true, ordinal: true, want: 17},
		{name: "original only", page: true, originalOnly: true, want: 17},
		{name: "own reply", ownReply: true, want: 17},
		{name: "only the first count can be inherited", precedingCount: true, want: 22},
		{name: "no cumulative total", noTotal: true, want: 17},
		{name: "no history base", noBase: true, want: 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			count := codexTokenCountTotalsLine(t, testkit.TimeEarly, 100, 17, 0, 100, 17, 0)
			later := codexTokenCountTotalsLine(t, testkit.TimeEarlyS1, 20, 5, 0, 120, 22, 0)
			if tc.noTotal {
				count = `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":17}}}}`
			}
			meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly)
			prefix := testjsonl.JoinJSONL(meta, count)
			base := revertThread
			key := revertThread
			if tc.page {
				writeRevertRollout(t, root, revertThread, meta, count)
				base = revertRollout
				key += "_" + base
				prefix = testjsonl.JoinJSONL(revertPageMeta(revertThread, revertThread, nil), count)
				if tc.originalOnly {
					prefix = testjsonl.JoinJSONL(revertPageMeta(revertThread, revertThread, nil))
				}
			}
			boundary := map[string]any{"thread_id": base, "end_byte_offset": len(prefix)}
			if tc.after {
				boundary["end_byte_offset"] = len(prefix) - len(count) - 1
			}
			if tc.ordinal {
				delete(boundary, "end_byte_offset")
				boundary["end_ordinal_exclusive"] = 2
			}
			path := writeRevertRollout(t, root, key, meta)
			require.NoError(t, os.WriteFile(path, []byte(prefix+testjsonl.JoinJSONL(later)), 0o600))
			if tc.compressed {
				require.NoError(t, os.WriteFile(path+".zst", zstdCompress(t, []byte(prefix)), 0o600))
				require.NoError(t, os.Remove(path))
			}

			fields := map[string]any{"forked_from_id": revertThread, "history_base": boundary}
			if tc.noBase {
				delete(fields, "history_base")
			}
			lines := []string{testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarly, fields), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", testkit.TimeEarlyS1), testjsonl.CodexMsgJSON("user", "continue", testkit.TimeEarlyS1)}
			if tc.laterCollision {
				count = later
			}
			if tc.ownReply {
				lines = append(lines, testjsonl.CodexMsgJSON("assistant", "answer", testkit.TimeEarlyS1))
			}
			if tc.precedingCount {
				lines = append(lines, later)
			}
			writeRevertRollout(t, root, revertOther, append(lines, count)...)
			require.Equal(t, tc.want, parseRevertSource(t, parser.AgentCodex, root, revertOther).TotalOutputTokens)
		})
	}
}

// A lower cumulative total can make a fork's own count collide with an
// earlier parent count in both totals, while the usage breakdown differs.
func TestCodexForkEarlierTotalsCollision(t *testing.T) {
	root := t.TempDir()
	earlier := codexTokenCountTotalsLine(t, testkit.TimeEarly, 80, 20, 0, 1080, 20, 0)
	lowered := codexTokenCountTotalsLine(t, testkit.TimeEarlyS1, 0, 0, 0, 1000, 0, 0)
	parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly), earlier, codexTokenCountTotalsLine(t, testkit.TimeEarly, 100, 100, 0, 4800, 200, 0), lowered)
	writeRevertRollout(t, root, revertThread, strings.TrimSuffix(parent, "\n"))
	own := codexTokenCountTotalsLine(t, testkit.TimeEarlyS5, 60, 40, 0, 1060, 40, 0)
	writeRevertRollout(t, root, revertOther,
		testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarlyS5, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)}}),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", testkit.TimeEarlyS5),
		testjsonl.CodexMsgJSON("user", "continue", testkit.TimeEarlyS5), own)
	require.Equal(t, 40, parseRevertSource(t, parser.AgentCodex, root, revertOther).TotalOutputTokens)
}

func TestCodexForkInheritedCountReorderedInfo(t *testing.T) {
	root := t.TempDir()
	count := codexTokenCountTotalsLine(t, testkit.TimeEarly, 100, 17, 0, 100, 17, 0)
	info := gjson.Get(count, "payload.info")
	// Marshal fields separately to control key order while preserving all values.
	reordered := fmt.Sprintf(`{ "total_token_usage" : %s, "model_context_window" : %s, "last_token_usage" : %s }`, info.Get("total_token_usage").Raw, info.Get("model_context_window").Raw, info.Get("last_token_usage").Raw)
	require.True(t, json.Valid([]byte(reordered)))
	parentCount := strings.Replace(count, info.Raw, reordered, 1)
	parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly), parentCount)
	writeRevertRollout(t, root, revertThread, strings.TrimSuffix(parent, "\n"))
	writeRevertRollout(t, root, revertOther,
		testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarlyS1, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)}}),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", testkit.TimeEarlyS1),
		testjsonl.CodexMsgJSON("user", "continue", testkit.TimeEarlyS1), count)
	require.Zero(t, parseRevertSource(t, parser.AgentCodex, root, revertOther).TotalOutputTokens)
}

// A fork can inherit history from an ancestor above its direct parent, so
// its recorded base may name that ancestor's rollout.
func TestCodexForkAncestorTokenCount(t *testing.T) {
	for _, name := range []string{"grandparent", "missing ancestor", "cycle", "own page base"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			count := codexTokenCountTotalsLine(t, testkit.TimeEarly, 100, 17, 0, 100, 17, 0)
			meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly)
			prefix := testjsonl.JoinJSONL(meta, count)
			fork := func(id, parent string, base map[string]any, extra ...string) string {
				fields := map[string]any{"forked_from_id": parent, "history_base": base}
				return writeRevertRollout(t, root, id, append([]string{testjsonl.CodexSessionMetaWithFieldsJSON(id, "/work/project", "user", testkit.TimeEarly, fields)}, extra...)...)
			}
			grandparent := map[string]any{"thread_id": revertThread, "end_byte_offset": len(prefix)}
			child := []string{testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", testkit.TimeEarlyS1), count}
			key := revertRollout1
			want := 0
			switch name {
			case "grandparent":
				writeRevertRollout(t, root, revertThread, meta, count)
				fork(revertOther, revertThread, grandparent)
				fork(revertRollout1, revertOther, grandparent, child...)
			case "missing ancestor":
				fork(revertOther, revertThread, grandparent)
				fork(revertRollout1, revertOther, grandparent, child...)
				want = 17
			case "cycle":
				// The chain loops without the base; retrying can't change that.
				fork(revertThread, revertOther, grandparent)
				fork(revertOther, revertThread, grandparent)
				fork(revertRollout1, revertOther, map[string]any{"thread_id": revertRollout, "end_byte_offset": len(prefix)}, child...)
				want = 17
			case "own page base":
				// A revert page whose base is its thread's own rollout ends past
				// the fork cutoff and never looks up the unreadable ancestor.
				fork(revertThread, revertSpawner, grandparent)
				fork(revertOther, revertThread, grandparent)
				key = revertOther + "_" + revertRollout
				writeRevertRollout(t, root, key, append([]string{testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarly, map[string]any{"forked_from_id": revertThread, "forked_from_ordinal_exclusive": 1, "history_mode": "paginated", "history_base": map[string]any{"thread_id": revertOther, "end_ordinal_exclusive": 3, "end_byte_offset": len(prefix)}})}, child...)...)
				want = 17
			}
			p, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, found, err := p.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: filepath.Join(root, "2026", "09", "01", "rollout-2026-09-01T10-00-00-"+key+".jsonl")})
			require.NoError(t, err)
			require.True(t, found)
			out, err := p.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			require.Equal(t, want, out.Results[0].Result.Session.TotalOutputTokens)
			require.Empty(t, out.Results[0].RetryReason)
		})
	}
}

func TestCodexForkIncrementalRequiresFullParse(t *testing.T) {
	root := t.TempDir()
	count := codexTokenCountTotalsLine(t, testkit.TimeEarly, 100, 17, 0, 100, 17, 0)
	parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly), count)
	writeRevertRollout(t, root, revertThread, strings.TrimSuffix(parent, "\n"))
	prefix := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarly, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)}}))
	path := writeRevertRollout(t, root, revertOther, strings.TrimSuffix(prefix, "\n"))
	p, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	provider := p.(*codexProvider)
	// A count observed in the replay prefix hasn't classified the child's
	// first count; opening the gate clears that dedup state.
	replay := testjsonl.JoinJSONL(prefix, testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", testkit.TimeEarly), count)
	_, err := seedCodexIncrementalStateFromReader(t.Context(), parser.AgentCodex, strings.NewReader(replay), func(string, bool) (codexParentHistory, bool) {
		return codexParentHistory{turnIDs: map[string]struct{}{"parent-turn": {}}}, true
	})
	require.ErrorIs(t, err, parser.ErrCodexIncrementalNeedsFullParse)
	tail := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", testkit.TimeEarlyS1), testjsonl.CodexMsgJSON("user", "continue", testkit.TimeEarlyS1), count)
	require.NoError(t, os.WriteFile(path, []byte(prefix+tail), 0o600))
	_, err = provider.parseSessionFromDetailed(t.Context(), path, int64(len(prefix)), 0, false)
	require.ErrorIs(t, err, parser.ErrCodexIncrementalNeedsFullParse)
	// A cold prefix rescan can resume once the inherited count is classified.
	offset := int64(len(prefix + tail))
	appendCodexProviderContent(t, path, testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "next-child", testkit.TimeEarlyS5), testjsonl.CodexMsgJSON("assistant", "next answer", testkit.TimeEarlyS5), codexTokenCountTotalsLine(t, testkit.TimeEarlyS5, 20, 5, 0, 120, 22, 0)))
	resumed, err := provider.parseSessionFromDetailed(t.Context(), path, offset, 0, false)
	require.NoError(t, err)
	require.Len(t, resumed.messages, 1)
	require.Equal(t, 5, resumed.messages[0].OutputTokens)
}

func TestCodexForkCheckpointBoundary(t *testing.T) {
	for _, tc := range []struct{ recordedBoundary, countSeen bool }{{false, false}, {true, false}, {true, true}} {
		t.Run(fmt.Sprintf("recorded_boundary=%t/count_seen=%t", tc.recordedBoundary, tc.countSeen), func(t *testing.T) {
			root := t.TempDir()
			writeRevertRollout(t, root, revertThread, testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", testkit.TimeEarly))
			fields := map[string]any{"forked_from_id": revertThread}
			if tc.recordedBoundary {
				fields["history_base"] = map[string]any{"thread_id": revertThread, "end_byte_offset": 1000}
			}
			path := writeRevertRollout(t, root, revertOther, testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", testkit.TimeEarly, fields), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", testkit.TimeEarlyS1), testjsonl.CodexMsgJSON("user", "continue", testkit.TimeEarlyS1))
			if tc.countSeen {
				appendCodexProviderContent(t, path, testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "child answer", testkit.TimeEarlyS1), codexTokenCountTotalsLine(t, testkit.TimeEarlyS1, 100, 17, 0, 100, 17, 0)))
			}
			p, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, found, err := p.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: path})
			require.NoError(t, err)
			require.True(t, found)
			out, err := p.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			if tc.recordedBoundary && !tc.countSeen {
				require.Empty(t, out.Results[0].Result.Checkpoint)
			} else {
				require.NotEmpty(t, out.Results[0].Result.Checkpoint)
			}
		})
	}
}
