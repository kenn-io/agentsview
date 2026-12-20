package parser

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkTokenCountBoundary(t *testing.T) {
	for _, name := range []string{"bytes", "compressed", "later collision", "page bytes", "page after", "page ordinal unavailable", "original only", "own reply", "only the first count can be inherited", "no cumulative total", "no history base"} {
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
			boundary := map[string]any{"thread_id": base, "end_byte_offset": len(prefix)}
			if name == "page after" {
				boundary["end_byte_offset"] = len(prefix) - len(count) - 1
			}
			if name == "page ordinal unavailable" {
				delete(boundary, "end_byte_offset")
				boundary["end_ordinal_exclusive"] = 2
			}
			path := writeRevertRollout(t, root, key, meta)
			require.NoError(t, os.WriteFile(path, []byte(prefix+testjsonl.JoinJSONL(later)), 0o600))
			if name == "compressed" {
				require.NoError(t, os.WriteFile(path+".zst", zstdCompress(t, []byte(prefix)), 0o600))
				require.NoError(t, os.Remove(path))
			}

			fields := map[string]any{"forked_from_id": revertThread, "history_base": boundary}
			if name == "no history base" {
				delete(fields, "history_base")
			}
			lines := []string{testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarly, fields), testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS1)}
			want := 0
			switch name {
			case "later collision":
				count = later
				want = 5
			case "own reply":
				lines = append(lines, testjsonl.CodexMsgJSON("assistant", "answer", tsEarlyS1))
				want = 17
			case "only the first count can be inherited":
				lines = append(lines, later)
				want = 22
			case "page after", "page ordinal unavailable", "original only", "no cumulative total", "no history base":
				want = 17
			}
			writeRevertRollout(t, root, revertOther, append(lines, count)...)
			require.Equal(t, want, parseRevertSource(t, AgentCodex, root, revertOther).TotalOutputTokens)
		})
	}
}

func TestCodexForkAncestorTokenCount(t *testing.T) {
	for _, name := range []string{"original", "missing ancestor"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			count := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
			meta := testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly)
			writeRevertRollout(t, root, revertThread, meta, count)
			base := revertThread
			prefix := testjsonl.JoinJSONL(meta, count)
			parent := revertOther
			ancestor := revertThread
			if name == "missing ancestor" {
				ancestor = revertRollout
				base = ancestor
			}
			writeRevertRollout(t, root, parent, testjsonl.CodexSessionMetaWithFieldsJSON(parent, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": ancestor, "history_base": map[string]any{"thread_id": ancestor, "end_byte_offset": len(prefix)}}))
			offset := len(prefix)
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
			if name == "missing ancestor" {
				want = 17
			}
			require.Equal(t, want, out.Results[0].Result.Session.TotalOutputTokens)
			if name == "missing ancestor" {
				require.NotEmpty(t, out.Results[0].RetryReason)
			}
		})
	}
}

func TestCodexForkIncrementalRequiresFullParse(t *testing.T) {
	root := t.TempDir()
	count := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
	parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(revertThread, "/work/project", "user", tsEarly), count)
	writeRevertRollout(t, root, revertThread, strings.TrimSuffix(parent, "\n"))
	prefix := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaWithFieldsJSON(revertOther, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertThread, "end_byte_offset": len(parent)}}))
	path := writeRevertRollout(t, root, revertOther, strings.TrimSuffix(prefix, "\n"))
	p, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	provider := p.(*codexProvider)
	tail := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), testjsonl.CodexMsgJSON("user", "continue", tsEarlyS1), count)
	require.NoError(t, os.WriteFile(path, []byte(prefix+tail), 0o600))
	for _, offset := range []int64{int64(len(prefix)), int64(len(prefix + tail))} {
		// The boundary must force a full parse even after a genuine child
		// turn has opened the replay gate.
		_, err := provider.parseSessionFromDetailed(t.Context(), path, offset, 0, false)
		require.ErrorIs(t, err, errCodexIncrementalNeedsFullParse)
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

func TestCodexForkCyclicHistoryTerminates(t *testing.T) {
	root := t.TempDir()
	for id, parent := range map[string]string{revertThread: revertOther, revertOther: revertThread} {
		writeRevertRollout(t, root, id, testjsonl.CodexSessionMetaWithFieldsJSON(id, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": parent}))
	}
	count := codexTokenCountTotalsLine(t, tsEarly, 100, 17, 0, 100, 17, 0)
	path := writeRevertRollout(t, root, revertRollout1,
		testjsonl.CodexSessionMetaWithFieldsJSON(revertRollout1, "/work/project", "user", tsEarly, map[string]any{"forked_from_id": revertThread, "history_base": map[string]any{"thread_id": revertRollout, "end_byte_offset": 1000}}),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", tsEarlyS1), count)
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	source, found, err := provider.FindSource(t.Context(), FindSourceRequest{StoredFilePath: path})
	require.NoError(t, err)
	require.True(t, found)
	out, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Contains(t, out.Results[0].RetryReason, "cyclic Codex fork history")
	require.Equal(t, DataVersionNeedsRetry, out.Results[0].DataVersion)
	require.Equal(t, 17, out.Results[0].Result.Session.TotalOutputTokens)
}
