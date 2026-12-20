package parser

import (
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
