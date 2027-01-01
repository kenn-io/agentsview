package copilot

import (
	"os"
	"path/filepath"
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
		require.NoError(t, os.Symlink(otherFile, filepath.Join(sessDir, "events.1.jsonl")))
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
}
