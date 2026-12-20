package parser

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkTokenCountBoundary(t *testing.T) {
	for _, name := range []string{"bytes", "compressed", "later collision", "CRLF before", "CRLF after", "page bytes", "page after", "page ordinal unavailable", "original only", "own reply", "own hidden", "second count", "no cumulative total", "no history base", "missing parent", "unmatched"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			count := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
			later := codexTokenCountTotalsLine(t, tsEarlyS1, 20, 5, 0, 120, 22, 0)
			if name == "no cumulative total" {
				count = `{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":100,"output_tokens":17}}}}`
			}
			meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
			prefix := testjsonl.JoinJSONL(meta, count)
			base := revertThread
			key := revertThread
			if strings.HasPrefix(name, "page") || name == "original only" {
				writeRevertRollout(t, root, revertThread, meta, count)
				base = revertRollout
				key += "_" + base
				prefix = testjsonl.JoinJSONL(revertPageMeta(revertThread, revertThread, nil), count)
				if name == "original only" {
					prefix = testjsonl.JoinJSONL(revertPageMeta(revertThread, revertThread, nil))
				}
			}
			if strings.HasPrefix(name, "CRLF") {
				prefix = strings.ReplaceAll(prefix, "\n", "\r\n\r\n")
			}
			boundary := map[string]any{"thread_id": base, "end_byte_offset": len(prefix)}
			if name == "CRLF after" || name == "page after" {
				boundary["end_byte_offset"] = len(prefix) - len(count) - 1
			}
			if name == "page ordinal unavailable" {
				delete(boundary, "end_byte_offset")
				boundary["end_ordinal_exclusive"] = 2
			}
			path := writeRevertRollout(t, root, key, meta)
			if name == "missing parent" {
				require.NoError(t, os.Remove(path))
			} else {
				require.NoError(t, os.WriteFile(path, []byte(prefix+testjsonl.JoinJSONL(later)), 0o600))
				if name == "compressed" {
					require.NoError(t, os.WriteFile(path+".zst", zstdCompress(t, []byte(prefix)), 0o600))
					require.NoError(t, os.Remove(path))
				}
			}
			fields := map[string]any{"forked_from_id": revertThread, "history_base": boundary}
			if name == "no history base" {
				delete(fields, "history_base")
			}
			lines := []string{testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarly, fields), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS1)}
			want := 0
			switch name {
			case "later collision", "own hidden", "unmatched":
				count = later
				want = 5
			case "own reply":
				lines = append(lines, testjsonl.CodexMsgJSON("assistant", "answer", tsEarlyS1))
				want = 17
			case "second count":
				lines = append(lines, later)
				want = 22
			case "CRLF after", "page after", "page ordinal unavailable", "original only", "no cumulative total", "no history base", "missing parent":
				want = 17
			}
			writeRevertRollout(t, root, revertOther, append(lines, count)...)
			require.Equal(t, want, parseRevertSource(t, AgentCodex, root, revertOther).TotalOutputTokens)
		})
	}
}

func TestCodexForkSiblingUsageSharesParentHistory(t *testing.T) {
	root := t.TempDir()
	first := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
	second := codexTokenCountTotalsLine(t, tsEarlyS1, 20, 5, 0, 120, 22, 0)
	prefix := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly), first)
	path := writeRevertRollout(t, root, revertThread, first)
	require.NoError(t, os.WriteFile(path, []byte(prefix+testjsonl.JoinJSONL(second)), 0o600))
	p, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	provider := p.(*codexProvider)
	for i, id := range []string{revertOther, revertSpawner} {
		offset := len(prefix)
		count := first
		if i == 1 {
			offset += len(testjsonl.JoinJSONL(second))
			count = second
		}
		child := writeRevertRollout(t, root, id,
			testjsonl.CodexSessionMetaWithFieldsJSON(id, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": offset}}),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), count)
		source, found, err := provider.FindSource(t.Context(), FindSourceRequest{StoredFilePath: child})
		require.NoError(t, err)
		require.True(t, found)
		out, err := provider.Parse(t.Context(), ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		require.Zero(t, out.Results[0].Result.Session.TotalOutputTokens)
	}
	require.Len(t, provider.parentTurnCache.entries, 1)
}

func TestCodexForkAncestorTokenCount(t *testing.T) {
	for _, name := range []string{"original", "page", "after cutoff", "missing ancestor", "cycle"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			count := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
			meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
			writeRevertRollout(t, root, revertThread, meta, count)
			base := revertThread
			prefix := testjsonl.JoinJSONL(meta, count)
			if name == "page" {
				base = revertRollout
				prefix = testjsonl.JoinJSONL(revertPageMeta(revertThread, revertThread, nil), count)
				writeRevertRollout(t, root, revertThread+"_"+base, strings.TrimSuffix(prefix, "\n"))
			}
			parent := revertOther
			ancestor := revertThread
			if name == "missing ancestor" {
				ancestor = revertRollout1
				base = ancestor
			}
			if name == "cycle" {
				ancestor = parent
				base = revertRollout1
			}
			writeRevertRollout(t, root, parent, testjsonl.CodexSessionMetaWithFieldsJSON(parent, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": ancestor, "history_base": map[string]any{"thread_id": ancestor, "end_byte_offset": len(prefix)}}))
			unrelated := writeRevertRollout(t, root, revertSpawner, testjsonl.CodexSessionMetaJSON(revertSpawner, "/work/project", "user", tsEarly), count)
			offset := len(prefix)
			if name == "after cutoff" {
				offset = len(testjsonl.JoinJSONL(meta))
			}
			child := writeRevertRollout(t, root, revertRollout1, testjsonl.CodexSessionMetaWithFieldsJSON(revertRollout1, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": parent, "history_base": map[string]any{"thread_id": base, "end_byte_offset": offset}}), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), count)
			p, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			provider := p.(*codexProvider)
			source, found, err := provider.FindSource(t.Context(), FindSourceRequest{StoredFilePath: child})
			require.NoError(t, err)
			require.True(t, found)
			out, err := provider.Parse(t.Context(), ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			want := 0
			if name == "after cutoff" || name == "missing ancestor" || name == "cycle" {
				want = 17
			}
			require.Equal(t, want, out.Results[0].Result.Session.TotalOutputTokens)
			if name == "missing ancestor" || name == "cycle" {
				require.NotEmpty(t, out.Results[0].RetryReason)
			}
			_, cached := provider.parentTurnCache.entries[unrelated]
			require.False(t, cached, "unrelated rollout must not be read into the parent cache")
		})
	}
}

func TestCodexForkIncrementalRequiresFullParse(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprint(warm), func(t *testing.T) {
			root := t.TempDir()
			count := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
			writeRevertRollout(t, root, revertThread, testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly), count)
			prefix := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_ordinal_exclusive": 2}}))
			path := writeRevertRollout(t, root, revertOther, strings.TrimSuffix(prefix, "\n"))
			p, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			provider := p.(*codexProvider)
			if warm {
				seed, err := seedCodexIncrementalStateFromReader(t.Context(), AgentCodex, strings.NewReader(prefix), provider.parentTurnResolver(t.Context(), path))
				require.NoError(t, err)
				info, err := os.Stat(path)
				require.NoError(t, err)
				inode, device := sourceFileIdentityForPath(path, info)
				provider.cursorCache.Put(path, int64(len(prefix)), inode, device, seed.codexCursorState)
			}
			tail := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS1), count)
			require.NoError(t, os.WriteFile(path, []byte(prefix+tail), 0600))
			_, err := provider.parseSessionFromDetailed(t.Context(), path, int64(len(prefix)), 0, false)
			require.ErrorIs(t, err, errCodexIncrementalNeedsFullParse)
		})
	}
}

func TestCodexForkDoesNotPublishCheckpoint(t *testing.T) {
	root := t.TempDir()
	writeRevertRollout(t, root, revertThread, testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly))
	path := writeRevertRollout(t, root, revertOther, testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": revertThread}), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS1))
	p, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := p.FindSource(t.Context(), FindSourceRequest{StoredFilePath: path})
	require.NoError(t, err)
	require.True(t, found)
	out, err := p.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Empty(t, out.Results[0].Result.Checkpoint)
}
