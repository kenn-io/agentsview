package copilot

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func writeCopilotFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestCopilotJournalLinkReplaysRotatedSegmentsAndDedupsCheckpoints(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessDir := filepath.Join(root, copilotStateDir, "sess-rot-1")
	eventsPath := filepath.Join(sessDir, "events.jsonl")

	writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), ""+
		`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-rot-1","context":{"cwd":"/workspace/demo"}}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"First question"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-01T10:00:02Z","data":{"content":"First answer","model":"gpt-5","outputTokens":100}}`+"\n")

	writeCopilotFile(t, filepath.Join(sessDir, "events.2.jsonl"), ""+
		`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-rot-1","version":1}}`+"\n"+
		`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-rot-1","context":{"cwd":"/workspace/demo"}}}`+"\n"+
		`{"type":"assistant.message","checkpoint":true,"timestamp":"2026-09-01T10:00:02Z","data":{"content":"First answer","model":"gpt-5","outputTokens":100}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-01T10:05:01Z","data":{"content":"Second question"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-01T10:05:02Z","data":{"content":"Second answer","model":"gpt-5","outputTokens":200}}`+"\n")

	writeCopilotFile(t, eventsPath, ""+
		`{"type":"session.journal_link","timestamp":"2026-09-01T10:10:00Z","data":{"previousFile":"events.2.jsonl","sessionId":"sess-rot-1","version":1}}`+"\n"+
		`{"type":"user.message","checkpoint":true,"timestamp":"2026-09-01T10:05:01Z","data":{"content":"Second question"}}`+"\n"+
		`{"type":"assistant.message","checkpoint":true,"timestamp":"2026-09-01T10:05:02Z","data":{"content":"Second answer","model":"gpt-5","outputTokens":200}}`+"\n"+
		`{"type":"user.message","timestamp":"2026-09-01T10:10:01Z","data":{"content":"Third question"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-01T10:10:02Z","data":{"content":"Third answer","model":"gpt-5","outputTokens":300}}`+"\n")

	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1, "only events.jsonl is discovered; rotated segments are not separate sessions")
	assert.Equal(t, eventsPath, sources[0].Key)

	fp, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: fp, Machine: "local"})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)

	res := out.Results[0].Result
	assert.Equal(t, "copilot:sess-rot-1", res.Session.ID)
	assert.Equal(t, "/workspace/demo", res.Session.Cwd)
	assert.Equal(t, "First question", res.Session.FirstMessage)
	assert.Equal(t, "2026-09-01T10:00:00Z", res.Session.StartedAt.Format("2006-01-02T15:04:05Z"))
	assert.Equal(t, "2026-09-01T10:10:02Z", res.Session.EndedAt.Format("2006-01-02T15:04:05Z"))
	assert.Equal(t, 600, res.Session.TotalOutputTokens, "checkpoint replay copies must not double-count tokens")

	got := make([]string, len(res.Messages))
	for i, m := range res.Messages {
		got[i] = m.Content
		assert.Equal(t, i, m.Ordinal)
	}
	assert.Equal(t, []string{
		"First question", "First answer",
		"Second question", "Second answer",
		"Third question", "Third answer",
	}, got)

	// Cold restart with stored fingerprint reads zero transcript bytes across the whole chain.
	cold := newCopilotTestProvider(t, root)
	coldFP, err := cold.FingerprintWithStored(t.Context(), sources[0], func(path string) (string, bool) {
		if path == eventsPath {
			return fp.Hash, true
		}
		return "", false
	})
	require.NoError(t, err)
	assert.Equal(t, fp, coldFP)
	assert.Zero(t, cold.sources.cache.transcriptBytes)

	// Watcher routes edits to rotated predecessor files back to events.jsonl, and fingerprint detects them.
	seg1 := filepath.Join(sessDir, "events.1.jsonl")
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: seg1, EventKind: "write"})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, eventsPath, changed[0].Key)

	f, err := os.OpenFile(seg1, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"user.message","timestamp":"2026-09-01T10:00:03Z","data":{"content":"Extra line"}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	fpAfter, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fp.Hash, fpAfter.Hash)
}

func TestCopilotJournalLinkKeepsCheckpointsWhenPredecessorMissing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessDir := filepath.Join(root, copilotStateDir, "sess-missing-pred")
	eventsPath := filepath.Join(sessDir, "events.jsonl")

	writeCopilotFile(t, eventsPath, ""+
		`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-missing-pred","version":1}}`+"\n"+
		`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-missing-pred","context":{"cwd":"/workspace/demo"}}}`+"\n"+
		`{"type":"user.message","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"Checkpointed prompt"}}`+"\n"+
		`{"type":"assistant.message","timestamp":"2026-09-01T10:05:02Z","data":{"content":"Post-rotation reply","model":"gpt-5","outputTokens":50}}`+"\n")

	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fpBefore, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Fingerprint: fpBefore, Machine: "local"})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	msgs := out.Results[0].Result.Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "Checkpointed prompt", msgs[0].Content)
	assert.Equal(t, "Post-rotation reply", msgs[1].Content)

	// If the predecessor file later arrives on disk, the fingerprint changes.
	writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), ""+
		`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Original prompt"}}`+"\n")
	fpAfter, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fpBefore.Hash, fpAfter.Hash)
}

func TestCopilotJournalLinkRejectsTraversalSymlinkAndCycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	otherFile := filepath.Join(root, "secret.jsonl")
	writeCopilotFile(t, otherFile, `{"type":"user.message","timestamp":"2026-09-01T09:00:00Z","data":{"content":"DO NOT READ"}}`+"\n")

	t.Run("path traversal ignored", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-trav")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:00:00Z","data":{"previousFile":"../../secret.jsonl","sessionId":"sess-trav","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Safe prompt"}}`+"\n")
		chain, incomplete, err := resolveCopilotJournalChain(t.Context(), eventsPath)
		require.NoError(t, err)
		assert.Equal(t, []string{eventsPath}, chain)
		assert.True(t, incomplete, "an invalid journal_link marks the chain incomplete so archived history is preserved")
	})

	t.Run("symlinked predecessor ignored", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-sym")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:00:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-sym","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Safe prompt"}}`+"\n")
		if err := os.Symlink(otherFile, filepath.Join(sessDir, "events.1.jsonl")); err != nil {
			if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) {
				t.Skipf("symlink creation unavailable on Windows without developer/admin privilege: %v", err)
			}
			require.NoError(t, err)
		}
		chain, incomplete, err := resolveCopilotJournalChain(t.Context(), eventsPath)
		require.NoError(t, err)
		assert.Equal(t, []string{eventsPath}, chain)
		assert.True(t, incomplete)
	})

	t.Run("cycle stops cleanly", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-cycle")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-cycle","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:05:01Z","data":{"content":"Later"}}`+"\n")
		writeCopilotFile(t, seg1, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:00:00Z","data":{"previousFile":"events.jsonl","sessionId":"sess-cycle","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Earlier"}}`+"\n")
		chain, incomplete, err := resolveCopilotJournalChain(t.Context(), eventsPath)
		require.NoError(t, err)
		assert.Equal(t, []string{seg1, eventsPath}, chain)
		assert.True(t, incomplete)
	})

	t.Run("conflicting session ID predecessor rejected", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-owner")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), ""+
			`{"type":"session.start","timestamp":"2026-09-01T09:00:00Z","data":{"sessionId":"different-session"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T09:00:01Z","data":{"content":"Foreign prompt"}}`+"\n")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:00:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-owner","version":1}}`+"\n"+
			`{"type":"user.message","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"Owned prompt"}}`+"\n")
		provider := newCopilotTestProvider(t, root)
		src, ok := provider.sources.sourceRef(root, eventsPath)
		require.True(t, ok)
		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.Equal(t, "copilot:sess-owner", out.Results[0].Result.Session.ID)
		require.Len(t, out.Results[0].Result.Messages, 1)
		assert.Equal(t, "Owned prompt", out.Results[0].Result.Messages[0].Content)
	})

	t.Run("empty predecessor keeps checkpoints", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-empty-pred")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), "")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-empty-pred","version":1}}`+"\n"+
			`{"type":"user.message","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"Checkpointed prompt"}}`+"\n"+
			`{"type":"assistant.message","checkpoint":true,"timestamp":"2026-09-01T10:00:02Z","data":{"content":"Checkpointed reply","model":"gpt-5","outputTokens":10}}`+"\n")
		provider := newCopilotTestProvider(t, root)
		src, ok := provider.sources.sourceRef(root, eventsPath)
		require.True(t, ok)
		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.True(t, out.Results[0].Result.Session.IsTruncated, "empty predecessor marks the parse incomplete")
		require.Len(t, out.Results[0].Result.Messages, 2)
		assert.Equal(t, "Checkpointed prompt", out.Results[0].Result.Messages[0].Content)
		assert.Equal(t, 10, out.Results[0].Result.Session.TotalOutputTokens)
	})

	t.Run("partial predecessor keeps uncovered checkpoints", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-partial-pred")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		// Predecessor has Prompt 1 only (Reply 1 was truncated from it).
		writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), ""+
			`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-partial-pred"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Before rotation"}}`+"\n")
		// Successor holds checkpoint copies of both Prompt 1 (covered) and Reply 1 (uncovered).
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-partial-pred","version":1}}`+"\n"+
			`{"type":"user.message","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"Before rotation"}}`+"\n"+
			`{"type":"assistant.message","checkpoint":true,"timestamp":"2026-09-01T10:00:02Z","data":{"content":"First reply","model":"gpt-5","outputTokens":40}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:05:01Z","data":{"content":"After rotation"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-01T10:05:02Z","data":{"content":"Second reply","model":"gpt-5","outputTokens":60}}`+"\n")
		provider := newCopilotTestProvider(t, root)
		src, ok := provider.sources.sourceRef(root, eventsPath)
		require.True(t, ok)
		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		msgs := out.Results[0].Result.Messages
		got := make([]string, len(msgs))
		for i, m := range msgs {
			got[i] = m.Content
		}
		assert.Equal(t, []string{"Before rotation", "First reply", "After rotation", "Second reply"}, got)
		assert.Equal(t, 100, out.Results[0].Result.Session.TotalOutputTokens)
	})

	t.Run("missing predecessor does not shift session start across pricing cutoff", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-cutoff")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-06-01T10:00:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-cutoff","version":1}}`+"\n"+
			`{"type":"session.start","checkpoint":true,"timestamp":"2026-05-31T23:55:00Z","data":{"sessionId":"sess-cutoff"}}`+"\n"+
			`{"type":"user.message","checkpoint":true,"timestamp":"2026-05-31T23:56:00Z","data":{"content":"Before cutoff"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-05-31T23:57:00Z","data":{"content":"Reply","model":"gpt-5","outputTokens":15}}`+"\n")
		provider := newCopilotTestProvider(t, root)
		src, ok := provider.sources.sourceRef(root, eventsPath)
		require.True(t, ok)
		info, err := os.Stat(eventsPath)
		require.NoError(t, err)
		tf, err := provider.sources.cache.transcript(t.Context(), eventsPath, info, nil)
		require.NoError(t, err)
		assert.False(t, tf.UsesStore, "journal link timestamp must not push pre-June-1 session past the store cutoff")

		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.Equal(t, "2026-05-31T23:55:00Z", out.Results[0].Result.Session.StartedAt.Format("2006-01-02T15:04:05Z"))
	})

	t.Run("torn predecessor with valid events still marks parse incomplete", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-torn-pred")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), ""+
			`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-torn-pred"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Valid prompt"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-01T10:00:02Z","data":{"content":"Truncated`+"\n")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-torn-pred","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:05:01Z","data":{"content":"Later prompt"}}`+"\n")

		provider := newCopilotTestProvider(t, root)
		src, ok := provider.sources.sourceRef(root, eventsPath)
		require.True(t, ok)
		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.True(t, out.Results[0].Result.Session.IsTruncated, "predecessor with malformed line must mark parse incomplete")
	})

	t.Run("torn subagent launch does not reassign missing child store usage to parent", func(t *testing.T) {
		t.Parallel()
		localRoot := t.TempDir()
		store := createCopilotUsageStore(t, localRoot)
		_, err := store.ExecContext(t.Context(), `
			ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
			INSERT INTO sessions VALUES ('sess-torn-sub');
			INSERT INTO assistant_usage_events (session_id, model, output_tokens, created_at, agent_id)
			VALUES
				('sess-torn-sub', 'gpt-5', 10, '2026-09-01T10:00:02Z', ''),
				('sess-torn-sub', 'gpt-5', 50, '2026-09-01T10:01:02Z', 'sub-1');`)
		require.NoError(t, err)

		sessDir := filepath.Join(localRoot, copilotStateDir, "sess-torn-sub")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		// Predecessor has torn subagent.started AND missing child messages.
		writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), ""+
			`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-torn-sub"}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"Parent prompt"}}`+"\n"+
			`{"type":"assistant.message","timestamp":"2026-09-01T10:00:02Z","data":{"content":"Parent reply","model":"gpt-5","outputTokens":10}}`+"\n"+
			`{"type":"subagent.started","agentId":"sub-1","timestamp":"2026-09-01T10:01:00Z","data":{"toolCallId":`+"\n")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-torn-sub","version":1}}`+"\n"+
			`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-torn-sub"}}`+"\n")

		provider := newCopilotTestProvider(t, localRoot)
		results, err := provider.parseSessions(t.Context(), eventsPath, "local", filepath.Join(localRoot, "session-store.db"))
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.True(t, results[0].Session.IsTruncated)
		assert.Equal(t, 10, results[0].Session.TotalOutputTokens, "missing subagent store usage must not be reassigned onto parent")
		assert.Equal(t, "copilot:sess-torn-sub:subagent:sub-1", results[1].Session.ID)
		assert.Equal(t, 50, results[1].Session.TotalOutputTokens, "child-attributed store usage must stay on an on-demand child session")
	})

	t.Run("mid-read failure in predecessor discards partial segment without doubling checkpoint usage", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-midread")
		seg1Path := filepath.Join(sessDir, "events.1.jsonl")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, seg1Path, ""+
			`{"type":"session.start","id":"e0","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-midread"}}`+"\n"+
			`{"type":"session.usage_record","id":"u1","timestamp":"2026-09-01T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":40}}}`+"\n")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-midread","version":1}}`+"\n"+
			`{"type":"session.start","id":"e0","checkpoint":true,"timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-midread"}}`+"\n"+
			`{"type":"user.message","id":"e1","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"Prompt"}}`+"\n"+
			`{"type":"assistant.message","id":"e2","checkpoint":true,"timestamp":"2026-09-01T10:00:02Z","data":{"content":"Reply","model":"gpt-5","outputTokens":40}}`+"\n"+
			`{"type":"session.usage_record","id":"u1","checkpoint":true,"timestamp":"2026-09-01T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":40}}}`+"\n")

		segments, incomplete, err := readCopilotJournalChainWithReader(t.Context(), eventsPath, func(ctx context.Context, p string) (copilotJournalSegment, error) {
			if filepath.Base(p) == "events.1.jsonl" {
				info, statErr := os.Stat(p)
				require.NoError(t, statErr)
				failAfter := &errAfterReader{
					r: strings.NewReader("" +
						`{"type":"session.start","id":"e0","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-midread"}}` + "\n" +
						`{"type":"session.usage_record","id":"u1","timestamp":"2026-09-01T10:00:02Z","data":{"usage":{"model":"gpt-5","inputTokens":100,"outputTokens":40}}}` + "\n"),
					err: errors.New("injected read error"),
				}
				return readCopilotJournalSegmentFromReader(ctx, p, info, failAfter)
			}
			return readCopilotJournalSegment(ctx, p)
		})
		require.NoError(t, err)
		assert.True(t, incomplete, "mid-read predecessor failure must mark chain incomplete")
		require.Len(t, segments, 1, "partial predecessor segment must be discarded")

		provider := newCopilotTestProvider(t, root)
		results, err := provider.parseJournalSegments(t.Context(), eventsPath, "local", "", segments, incomplete)
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, 40, results[0].Session.TotalOutputTokens, "checkpoint receipt must be counted once, not doubled")
		require.Len(t, results[0].UsageEvents, 1)
		assert.Equal(t, "usage-record", results[0].UsageEvents[0].Source)
		assert.Equal(t, 100, results[0].UsageEvents[0].InputTokens)
		assert.Equal(t, 40, results[0].UsageEvents[0].OutputTokens)
	})

	t.Run("meaningless predecessor marks chain incomplete", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-meaningless-pred")
		writeCopilotFile(t, filepath.Join(sessDir, "events.1.jsonl"), `{"type":"assistant.message"}`+"\n")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-meaningless-pred","version":1}}`+"\n"+
			`{"type":"user.message","timestamp":"2026-09-01T10:05:01Z","data":{"content":"After rotation"}}`+"\n")

		_, incomplete, err := readCopilotJournalChain(t.Context(), eventsPath)
		require.NoError(t, err)
		assert.True(t, incomplete, "predecessor with only empty assistant.message shell must be treated as incomplete")
	})

	t.Run("truncated head emits child-only usage_record and late tool.execution_start", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-child-usage-start")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-child-usage-start","version":1}}`+"\n"+
			`{"type":"tool.execution_start","id":"ts-1","timestamp":"2026-09-01T10:05:01Z","data":{"toolCallId":"call-prev"}}`+"\n"+
			`{"type":"session.usage_record","id":"u-sub","agentId":"sub-only","timestamp":"2026-09-01T10:05:02Z","data":{"usage":{"model":"gpt-5","inputTokens":50,"outputTokens":25}}}`+"\n")

		provider := newCopilotTestProvider(t, root)
		results, err := provider.parseSessions(t.Context(), eventsPath, "local", "")
		require.NoError(t, err)
		require.Len(t, results, 2)
		var rootRes, childRes *parser.ParseResult
		for i := range results {
			switch results[i].Session.ID {
			case "copilot:sess-child-usage-start":
				rootRes = &results[i]
			case "copilot:sess-child-usage-start:subagent:sub-only":
				childRes = &results[i]
			}
		}
		require.NotNil(t, rootRes)
		require.Len(t, rootRes.Messages, 1)
		require.Len(t, rootRes.Messages[0].ToolResults, 1)
		assert.Equal(t, "call-prev", rootRes.Messages[0].ToolResults[0].ToolUseID)
		assert.Equal(t, "started", rootRes.Messages[0].ToolResults[0].Status)

		require.NotNil(t, childRes)
		assert.Empty(t, childRes.Messages)
		require.Len(t, childRes.UsageEvents, 1)
		assert.Equal(t, 25, childRes.UsageEvents[0].OutputTokens)
	})

	t.Run("metadata-only incomplete replay head emits truncated placeholder", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-meta-only")
		eventsPath := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, eventsPath, ""+
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-meta-only","version":1}}`+"\n"+
			`{"type":"session.start","checkpoint":true,"timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-meta-only","context":{"cwd":"/workspace/demo"}}}`+"\n")

		provider := newCopilotTestProvider(t, root)
		src, ok := provider.sources.sourceRef(root, eventsPath)
		require.True(t, ok)
		out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: src, Machine: "local"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.Equal(t, "copilot:sess-meta-only", out.Results[0].Result.Session.ID)
		assert.True(t, out.Results[0].Result.Session.IsTruncated)
		assert.Empty(t, out.Results[0].Result.Messages)
	})

	t.Run("spooled checkpoint replay preserves equal-timestamp parentId order", func(t *testing.T) {
		t.Parallel()
		sessDir := filepath.Join(root, copilotStateDir, "sess-spooled-order")
		seg1 := filepath.Join(sessDir, "events.1.jsonl")
		head := filepath.Join(sessDir, "events.jsonl")
		writeCopilotFile(t, seg1, ""+
			`{"type":"session.start","id":"s0","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"sess-spooled-order"}}`+"\n"+
			`{"type":"user.message","id":"u1","parentId":"s0","timestamp":"2026-09-01T10:00:01Z","data":{"content":"P1"}}`+"\n")
		// Build a spooled successor with reversed equal-timestamp parentId order.
		spoolPath := filepath.Join(sessDir, "spool.jsonl")
		spoolContent := "" +
			`{"type":"session.journal_link","timestamp":"2026-09-01T10:05:00Z","data":{"previousFile":"events.1.jsonl","sessionId":"sess-spooled-order","version":1}}` + "\n" +
			`{"type":"assistant.message","id":"a2","parentId":"a1","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"A2","model":"gpt-5","outputTokens":20}}` + "\n" +
			`{"type":"assistant.message","id":"a1","parentId":"u1","checkpoint":true,"timestamp":"2026-09-01T10:00:01Z","data":{"content":"A1","model":"gpt-5","outputTokens":10}}` + "\n" +
			`{"type":"user.message","id":"u2","parentId":"a2","timestamp":"2026-09-01T10:00:01Z","data":{"content":"P2"}}` + "\n"
		writeCopilotFile(t, head, spoolContent)
		writeCopilotFile(t, spoolPath, spoolContent)

		seg1Info, err := os.Stat(seg1)
		require.NoError(t, err)
		seg1Data, err := readCopilotJournalSegment(t.Context(), seg1)
		require.NoError(t, err)
		headInfo, err := os.Stat(head)
		require.NoError(t, err)
		segments := []copilotJournalSegment{
			seg1Data,
			{path: head, info: headInfo, spoolPath: spoolPath},
		}
		_ = seg1Info

		provider := newCopilotTestProvider(t, root)
		results, err := provider.parseJournalSegments(t.Context(), head, "local", "", segments, false)
		require.NoError(t, err)
		require.Len(t, results, 1)
		msgs := results[0].Messages
		require.Len(t, msgs, 4)
		assert.Equal(t, []string{"P1", "A1", "A2", "P2"}, []string{
			msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content,
		})
		assert.Equal(t, 30, results[0].Session.TotalOutputTokens)
	})
}

type errAfterReader struct {
	r   io.Reader
	err error
}

func (e *errAfterReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		return n, e.err
	}
	return n, err
}
