package hermes_test

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/hermes"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
)

func parseHermesArchiveAndMember(
	t *testing.T, root, stateDB, sessionID string,
) (parser.ParseResult, parser.ParseResult) {
	t.Helper()
	p, ok := parsertest.NewProvider(hermes.NewProviderFactory, parser.AgentHermes, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "local",
	})
	require.True(t, ok)

	archiveOut, err := p.Parse(t.Context(), parser.ParseRequest{
		Source: parser.SourceRef{
			Provider:       parser.AgentHermes,
			ConfiguredRoot: root,
			Key:            stateDB,
			DisplayPath:    stateDB,
			FingerprintKey: stateDB,
		},
		Machine: "local",
	})
	require.NoError(t, err)
	require.Len(t, archiveOut.Results, 1)

	memberPath := parser.VirtualSourcePath(stateDB, sessionID)
	memberOut, err := p.Parse(t.Context(), parser.ParseRequest{
		Source: parser.SourceRef{
			Provider:       parser.AgentHermes,
			ConfiguredRoot: root,
			Key:            memberPath,
			DisplayPath:    memberPath,
			FingerprintKey: memberPath,
		},
		Machine: "local",
	})
	require.NoError(t, err)
	require.Len(t, memberOut.Results, 1)

	return archiveOut.Results[0].Result, memberOut.Results[0].Result
}

func unixTimeUTC(v float64) time.Time {
	sec, frac := math.Modf(v)
	return time.Unix(int64(sec), int64(frac*1_000_000_000)).UTC()
}

func TestHermesCompactedStateDBKeepsCompactedHidesRolledBackAndFiltersRestatement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

	stateDB := filepath.Join(root, "state.db")
	hermesfixture.CreateStateDB(t, stateDB, hermesfixture.CompactionMessageCols, `
		INSERT INTO sessions (
			id, source, model, started_at, ended_at, message_count,
			input_tokens, output_tokens, cache_read_tokens,
			cache_write_tokens, reasoning_tokens, estimated_cost_usd,
			cost_status, cost_source, title, api_call_count
		) VALUES (
			'compacted', 'cli', 'gpt-5.4', 1778767200.0, NULL, 3,
			500, 120, 40, 10, 5, 0.25, 'estimated', 'catalog', 'Compacted Session', 6
		);

		INSERT INTO messages (session_id, role, content, tool_call_id, tool_calls, timestamp, active, compacted, display_order, display_metadata) VALUES
			('compacted', 'user', 'initial pre-compaction prompt', NULL, NULL, 1778767201.0, 0, 1, 1, NULL),
			('compacted', 'assistant', 'pre-compaction reply', NULL, '[{"id":"tc1","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]', 1778767202.0, 0, 1, 2, NULL),
			('compacted', 'tool', 'package a', 'tc1', NULL, 1778767202.5, 0, 1, 3, NULL),
			('compacted', 'user', 'rolled back prompt', NULL, NULL, 1778767203.0, 0, 0, 4, NULL),
			('compacted', 'assistant', 'superseded duplicate copy', NULL, NULL, 1778767203.5, 0, 0, 5, NULL),
			('compacted', 'user', '[STILL IN PROGRESS — compacted scaffold]', NULL, NULL, 1778767204.0, 0, 1, 6, '{"display_kind":"compaction_inflight_task_restatement"}'),
			('compacted', 'user', '[CONTEXT COMPACTION — REFERENCE ONLY] Summary of prior turns', NULL, NULL, 1778767205.0, 1, 0, 7, NULL),
			('compacted', 'user', '[STILL IN PROGRESS — active scaffold]', NULL, NULL, 1778767206.0, 1, 0, 8, '{"compaction_inflight_task_restatement":true}'),
			('compacted', 'assistant', 'final assistant reply', NULL, NULL, 1778767210.003, 1, 0, 10, NULL),
			('compacted', 'user', 'post-compaction steer', NULL, NULL, 1778767210.005, 1, 0, 9, NULL);
	`)

	verifyResult := func(t *testing.T, res parser.ParseResult) {
		t.Helper()
		sess := res.Session
		msgs := res.Messages
		require.Len(t, msgs, 6)

		assert.Equal(t, parser.RoleUser, msgs[0].Role)
		assert.Equal(t, "initial pre-compaction prompt", msgs[0].Content)

		assert.Equal(t, parser.RoleAssistant, msgs[1].Role)
		assert.Equal(t, "pre-compaction reply", msgs[1].Content)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "read_file", msgs[1].ToolCalls[0].ToolName)

		assert.Equal(t, parser.RoleUser, msgs[2].Role)
		require.Len(t, msgs[2].ToolResults, 1)
		assert.Equal(t, "tc1", msgs[2].ToolResults[0].ToolUseID)

		assert.True(t, msgs[3].IsCompactBoundary)
		assert.True(t, msgs[3].IsSystem)
		assert.Equal(t, "compact_boundary", msgs[3].SourceSubtype)

		assert.Equal(t, parser.RoleUser, msgs[4].Role)
		assert.Equal(t, "post-compaction steer", msgs[4].Content)

		assert.Equal(t, parser.RoleAssistant, msgs[5].Role)
		assert.Equal(t, "final assistant reply", msgs[5].Content)

		assert.Equal(t, 2, sess.UserMessageCount)
		assert.Equal(t, "initial pre-compaction prompt", sess.FirstMessage)
		assert.Equal(t, unixTimeUTC(1778767210.003), sess.EndedAt)
		assert.Equal(t, 120, sess.TotalOutputTokens)
		assert.Equal(t, 540, sess.PeakContextTokens)

		require.Len(t, res.UsageEvents, 1)
		assert.Equal(t, 500, res.UsageEvents[0].InputTokens)
		assert.Equal(t, 120, res.UsageEvents[0].OutputTokens)
		assert.Equal(t, 40, res.UsageEvents[0].CacheReadInputTokens)
		assert.Equal(t, 10, res.UsageEvents[0].CacheCreationInputTokens)
		assert.Equal(t, 5, res.UsageEvents[0].ReasoningTokens)
	}

	archiveRes, memberRes := parseHermesArchiveAndMember(t, root, stateDB, "compacted")
	verifyResult(t, archiveRes)
	verifyResult(t, memberRes)

	var exported strings.Builder
	require.NoError(t, hermes.WriteHermesSessionJSONL(t.Context(), &exported, stateDB, []string{sessionsDir}, "compacted"))
	out := exported.String()
	assert.Contains(t, out, "initial pre-compaction prompt")
	assert.Contains(t, out, "post-compaction steer")
	assert.NotContains(t, out, "rolled back prompt")
	assert.NotContains(t, out, "superseded duplicate copy")
	assert.NotContains(t, out, "compacted scaffold")
	assert.NotContains(t, out, "active scaffold")
}

func TestHermesCompactedStateDBWithCompactedColumnCompanionSuppression(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		insertSQL    string
		wantContents []string
	}{
		{
			name: "compacted kept and rolled-back stays hidden despite fuller companion",
			insertSQL: `
				('compacted', 'user', 'compacted turn', 1778767201.0, 0, 1, 1),
				('compacted', 'user', 'rolled back turn', 1778767202.0, 0, 0, 2),
				('compacted', 'user', 'null compacted hidden', 1778767202.5, 0, NULL, 3),
				('compacted', 'user', 'active turn', 1778767203.0, 1, 0, 4)
			`,
			wantContents: []string{"compacted turn", "active turn"},
		},
		{
			name: "all rows rolled back does not fall back to companion",
			insertSQL: `
				('compacted', 'user', 'rolled back turn', 1778767201.0, 0, 0, NULL),
				('compacted', 'assistant', 'rolled back reply', 1778767202.0, 0, 0, NULL)
			`,
			wantContents: nil,
		},
		{
			name: "compacted rows without display_order still suppress stale companion",
			insertSQL: `
				('compacted', 'user', 'compacted turn', 1778767201.0, 0, 1, NULL),
				('compacted', 'user', 'active turn', 1778767203.0, 1, 0, NULL)
			`,
			wantContents: []string{"compacted turn", "active turn"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

			companionJSONL := strings.Join([]string{
				`{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00Z"}`,
				`{"role":"user","content":"compacted turn","timestamp":"2026-05-14T10:00:01Z"}`,
				`{"role":"user","content":"rolled back turn","timestamp":"2026-05-14T10:00:02Z"}`,
				`{"role":"assistant","content":"stale companion extra","timestamp":"2026-05-14T10:00:04Z"}`,
				`{"role":"user","content":"active turn","timestamp":"2026-05-14T10:00:05Z"}`,
			}, "\n")
			require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, "compacted.jsonl"), []byte(companionJSONL), 0o644))

			stateDB := filepath.Join(root, "state.db")
			hermesfixture.CreateStateDB(t, stateDB, hermesfixture.CompactionMessageCols, `
				INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
				VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, 1778767205.0, 2);
				INSERT INTO messages (session_id, role, content, timestamp, active, compacted, display_order) VALUES `+tc.insertSQL)

			checkMsgs := func(t *testing.T, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, len(tc.wantContents))
				for i, want := range tc.wantContents {
					assert.Equal(t, want, msgs[i].Content)
				}
			}

			archiveRes, memberRes := parseHermesArchiveAndMember(t, root, stateDB, "compacted")
			checkMsgs(t, archiveRes.Messages)
			checkMsgs(t, memberRes.Messages)
		})
	}
}

func TestHermesDisplayProjectionByMessageUID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		insertSQL      string
		wantContents   []string
		wantTimestamps []float64
		wantNotExport  []string
	}{
		{
			name: "carried prompt collapses by message_uid while distinct repeated prompt stays",
			insertSQL: `
				('compacted', 'user', 'check' || char(10), NULL, 1778767201.0, 0, 1, 1, NULL, NULL, 0, 'uid-a', NULL),
				('compacted', 'assistant', 'working', NULL, 1778767202.0, 0, 1, 2, NULL, NULL, 0, 'uid-b', NULL),
				('compacted', 'user', 'check', NULL, 1778767201.0, 1, 0, 3, NULL, NULL, 0, 'uid-a', NULL),
				('compacted', 'assistant', 'done', NULL, 1778767203.0, 1, 0, 4, NULL, NULL, 0, 'uid-c', NULL),
				('compacted', 'user', 'check', NULL, 1778767204.0, 1, 0, 5, NULL, NULL, 0, 'uid-d', NULL)
			`,
			wantContents:   []string{"check", "working", "done", "check"},
			wantTimestamps: []float64{1778767201.0, 1778767202.0, 1778767203.0, 1778767204.0},
		},
		{
			name: "edited live copy replaces compacted original in original slot with earliest timestamp",
			insertSQL: `
				('compacted', 'user', 'check' || char(10), NULL, 1778767201.0, 0, 1, 1, NULL, NULL, 0, 'uid-a', NULL),
				('compacted', 'assistant', 'working', NULL, 1778767202.0, 0, 1, 2, NULL, NULL, 0, 'uid-b', NULL),
				('compacted', 'user', 'check', NULL, 1778767201.0, 0, 1, 3, NULL, NULL, 0, 'uid-a', NULL),
				('compacted', 'assistant', 'done', NULL, 1778767203.0, 0, 1, 4, NULL, NULL, 0, 'uid-c', NULL),
				('compacted', 'user', 'check', NULL, 1778767204.0, 0, 1, 5, NULL, NULL, 0, 'uid-d', NULL),
				('compacted', 'user', 'edited', NULL, 1778767209.0, 1, 0, 6, NULL, NULL, 0, 'uid-a', NULL)
			`,
			wantContents:   []string{"edited", "working", "done", "check"},
			wantTimestamps: []float64{1778767201.0, 1778767202.0, 1778767203.0, 1778767204.0},
		},
		{
			name: "inflight restatement sharing uid does not overwrite original prompt and model_only is hidden",
			insertSQL: `
				('compacted', 'user', 'original task', NULL, 1778767201.0, 0, 1, 1, NULL, NULL, 0, 'uid-a', NULL),
				('compacted', 'user', '[CONTEXT COMPACTION — REFERENCE ONLY] summary', NULL, 1778767202.0, 1, 0, 2, NULL, NULL, 1, 'uid-sum', NULL),
				('compacted', 'user', '[STILL IN PROGRESS] original task', NULL, 1778767203.0, 1, 0, 3, '{"compaction_inflight_task_restatement":true}', NULL, 0, 'uid-a', NULL),
				('compacted', 'user', 'synthetic merge', NULL, 1778767204.0, 1, 0, 4, '{"model_only":true}', NULL, 0, 'uid-m', NULL),
				('compacted', 'assistant', 'continuing', NULL, 1778767205.0, 1, 0, 5, NULL, NULL, 0, 'uid-b', NULL)
			`,
			wantContents: []string{
				"original task",
				"[CONTEXT COMPACTION — REFERENCE ONLY] summary",
				"continuing",
			},
			wantTimestamps: []float64{1778767201.0, 1778767202.0, 1778767205.0},
			wantNotExport:  []string{"STILL IN PROGRESS", "synthetic merge"},
		},
		{
			name: "multiple live rows with same uid stay visible while compacted copy drops",
			insertSQL: `
				('compacted', 'user', 'archived copy', NULL, 1778767201.0, 0, 1, 1, NULL, NULL, 0, 'uid-dup', NULL),
				('compacted', 'user', 'live first', NULL, 1778767202.0, 1, 0, 2, NULL, NULL, 0, 'uid-dup', NULL),
				('compacted', 'user', 'live second', NULL, 1778767203.0, 1, 0, 3, NULL, NULL, 0, 'uid-dup', NULL)
			`,
			wantContents:   []string{"live first", "live second"},
			wantTimestamps: []float64{1778767202.0, 1778767203.0},
			wantNotExport:  []string{"archived copy"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
			stateDB := filepath.Join(root, "state.db")
			hermesfixture.CreateStateDB(t, stateDB, hermesfixture.IdentityMessageCols, `
				INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
				VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, 1778767210.0, 2);
				INSERT INTO messages (
					session_id, role, content, tool_call_id, timestamp,
					active, compacted, display_order, display_metadata,
					display_kind, _compressed_summary, message_uid, absorbed_message_uids
				) VALUES `+tc.insertSQL)

			check := func(t *testing.T, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, len(tc.wantContents))
				for i, want := range tc.wantContents {
					assert.Equal(t, want, msgs[i].Content)
					assert.Equal(t, unixTimeUTC(tc.wantTimestamps[i]), msgs[i].Timestamp)
				}
			}

			archiveRes, memberRes := parseHermesArchiveAndMember(t, root, stateDB, "compacted")
			check(t, archiveRes.Messages)
			check(t, memberRes.Messages)

			var exported strings.Builder
			require.NoError(t, hermes.WriteHermesSessionJSONL(t.Context(), &exported, stateDB, []string{sessionsDir}, "compacted"))
			for _, forbidden := range tc.wantNotExport {
				assert.NotContains(t, exported.String(), forbidden)
			}
		})
	}
}

func TestHermesPrunedToolResultKeepsArchivedOriginal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	stateDB := filepath.Join(root, "state.db")

	hermesfixture.CreateStateDB(t, stateDB, hermesfixture.IdentityMessageCols, `
		INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
		VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, 1778767210.0, 2);
		INSERT INTO messages (
			session_id, role, content, tool_call_id, timestamp,
			active, compacted, display_order, message_uid
		) VALUES
			('compacted', 'user', 'run check', NULL, 1778767201.0, 0, 1, 1, 'uid-u1'),
			('compacted', 'tool', 'full detailed tool output', 'tc1', 1778767202.0, 0, 1, 2, 'uid-t1'),
			('compacted', 'tool', '[pruned tool output]', 'tc1', 1778767202.0, 1, 0, 3, 'uid-t1');
	`)

	archiveRes, memberRes := parseHermesArchiveAndMember(t, root, stateDB, "compacted")
	for _, res := range []parser.ParseResult{archiveRes, memberRes} {
		require.Len(t, res.Messages, 2)
		require.Len(t, res.Messages[1].ToolResults, 1)
		assert.Equal(t, `"full detailed tool output"`, res.Messages[1].ToolResults[0].ContentRaw)
	}
}

func TestHermesRemovedMergedRowSuppressesAbsorbedCompactedOriginals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		insertSQL     string
		wantContents  []string
		wantNotExport []string
	}{
		{
			name: "retrying merged exchange hides both archived parts while keeping distinct equal prompt",
			insertSQL: `
				('compacted', 'user', 'part two', 1778767201.0, 0, 1, 1, 'uid-1', NULL),
				('compacted', 'assistant', 'first', 1778767202.0, 0, 1, 2, 'uid-2', NULL),
				('compacted', 'user', 'part one', 1778767203.0, 0, 1, 3, 'uid-3', NULL),
				('compacted', 'user', 'part two', 1778767204.0, 0, 1, 4, 'uid-4', NULL),
				('compacted', 'assistant', 'old answer', 1778767205.0, 0, 1, 5, 'uid-5', NULL),
				('compacted', 'user', '[CONTEXT COMPACTION — REFERENCE ONLY] earlier work', 1778767206.0, 1, 0, 6, 'uid-sum', NULL),
				('compacted', 'user', 'part one' || char(10) || 'part two', 1778767207.0, 0, 0, 7, 'uid-3', '["uid-4"]'),
				('compacted', 'assistant', 'old answer', 1778767208.0, 0, 0, 8, 'uid-5', NULL)
			`,
			wantContents: []string{
				"part two",
				"first",
				"[CONTEXT COMPACTION — REFERENCE ONLY] earlier work",
			},
			wantNotExport: []string{"part one", "old answer"},
		},
		{
			name: "malformed timestamp on removed merged row still suppresses originals",
			insertSQL: `
				('compacted', 'user', 'kept prompt', 1778767201.0, 0, 1, 1, 'uid-1', NULL),
				('compacted', 'user', 'withdrawn one', 1778767202.0, 0, 1, 2, 'uid-2', NULL),
				('compacted', 'user', 'withdrawn two', 1778767203.0, 0, 1, 3, 'uid-3', NULL),
				('compacted', 'user', 'merged removed', 'not-a-timestamp', 0, 0, 'bad-order', 'uid-2', '["uid-3"]'),
				('compacted', 'assistant', 'after retry', 1778767205.0, 1, 0, 5, 'uid-4', NULL)
			`,
			wantContents:  []string{"kept prompt", "after retry"},
			wantNotExport: []string{"withdrawn one", "withdrawn two", "merged removed"},
		},
		{
			name: "later visible row naming a previously removed uid keeps that message",
			insertSQL: `
				('compacted', 'user', 'original one', 1778767201.0, 0, 1, 1, 'uid-1', NULL),
				('compacted', 'user', 'original two', 1778767202.0, 0, 1, 2, 'uid-2', NULL),
				('compacted', 'user', 'removed merge', 1778767203.0, 0, 0, 3, 'uid-1', '["uid-2"]'),
				('compacted', 'user', 'restored one', 1778767204.0, 1, 0, 4, 'uid-1', NULL)
			`,
			wantContents:  []string{"restored one"},
			wantNotExport: []string{"original two", "removed merge"},
		},
		{
			name: "all compacted originals taken back clears transcript without companion fallback",
			insertSQL: `
				('compacted', 'user', 'part one', 1778767201.0, 0, 1, 1, 'uid-1', NULL),
				('compacted', 'user', 'part two', 1778767202.0, 0, 1, 2, 'uid-2', NULL),
				('compacted', 'user', 'removed merge', 1778767203.0, 0, 0, 3, 'uid-1', '["uid-2"]')
			`,
			wantContents:  nil,
			wantNotExport: []string{"part one", "part two", "removed merge"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sessionsDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

			companionJSONL := strings.Join([]string{
				`{"role":"session_meta","platform":"cli","timestamp":"2026-05-14T10:00:00Z"}`,
				`{"role":"user","content":"stale companion prompt","timestamp":"2026-05-14T10:00:01Z"}`,
			}, "\n")
			require.NoError(t, os.WriteFile(filepath.Join(sessionsDir, "compacted.jsonl"), []byte(companionJSONL), 0o644))

			stateDB := filepath.Join(root, "state.db")
			hermesfixture.CreateStateDB(t, stateDB, hermesfixture.IdentityMessageCols, `
				INSERT INTO sessions (id, source, model, started_at, ended_at, message_count)
				VALUES ('compacted', 'cli', 'gpt-5.4', 1778767200.0, 1778767210.0, 2);
				INSERT INTO messages (
					session_id, role, content, timestamp,
					active, compacted, display_order, message_uid, absorbed_message_uids
				) VALUES `+tc.insertSQL)

			check := func(t *testing.T, msgs []parser.ParsedMessage) {
				t.Helper()
				require.Len(t, msgs, len(tc.wantContents))
				for i, want := range tc.wantContents {
					assert.Equal(t, want, msgs[i].Content)
				}
			}

			archiveRes, memberRes := parseHermesArchiveAndMember(t, root, stateDB, "compacted")
			check(t, archiveRes.Messages)
			check(t, memberRes.Messages)

			var exported strings.Builder
			require.NoError(t, hermes.WriteHermesSessionJSONL(t.Context(), &exported, stateDB, []string{sessionsDir}, "compacted"))
			for _, forbidden := range tc.wantNotExport {
				assert.NotContains(t, exported.String(), forbidden)
			}
			assert.NotContains(t, exported.String(), "stale companion prompt")
		})
	}
}
