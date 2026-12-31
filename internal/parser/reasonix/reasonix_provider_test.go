package reasonix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func writeReasonixSession(t *testing.T, dir, sessionID string) string {
	t.Helper()
	transcript := filepath.Join(dir, sessionID+".jsonl")
	testkit.WriteSourceFile(t, transcript, strings.Join([]string{
		`{"role":"user","content":"explain the bug"}`,
		`{"role":"assistant","content":"here is the fix","reasoning_content":"think"}`,
	}, "\n"))
	meta := transcript + ".meta"
	testkit.WriteSourceFile(t, meta, `{"id":"`+sessionID+
		`","model":"claude","topic_title":"Bug fix","workspace_root":"/home/u/proj",`+
		`"created_at":"2026-02-01T10:00:00Z","updated_at":"2026-02-01T10:05:00Z"}`)
	return transcript
}

func TestReasonixProviderDiscoverAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := writeReasonixSession(
		t, filepath.Join(root, "projects", "proj", "sessions"), "session-123",
	)

	provider, ok := newTestProvider(parser.AgentReasonix, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentReasonix, discovered[0].Provider)
	assert.Equal(t, transcript, discovered[0].DisplayPath)
	assert.Equal(t, "proj", discovered[0].ProjectHint)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      discovered[0],
		Fingerprint: parser.SourceFingerprint{Hash: "deadbeef"},
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "reasonix:session-123", sess.ID)
	assert.Equal(t, parser.AgentReasonix, sess.Agent)
	assert.Equal(t, "Bug fix", sess.SessionName)
	assert.Equal(t, "deadbeef", sess.File.Hash)
}

// TestReasonixProviderFingerprintFoldsSidecar verifies the composite
// fingerprint sums the transcript and its .jsonl.meta sidecar sizes and takes
// the later mtime, mirroring the legacy reasonixEffectiveInfo.
func TestReasonixProviderFingerprintFoldsSidecar(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := writeReasonixSession(
		t, filepath.Join(root, "sessions"), "session-fp",
	)

	provider, ok := newTestProvider(parser.AgentReasonix, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	transcriptInfo, err := os.Stat(transcript)
	require.NoError(t, err)
	metaInfo, err := os.Stat(transcript + ".meta")
	require.NoError(t, err)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	fp, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.Equal(t, transcriptInfo.Size()+metaInfo.Size(), fp.Size,
		"composite size must include the sidecar")
	assert.NotEmpty(t, fp.Hash)
}

func TestReasonixProviderFingerprintHashChangesForSidecarOnlyChange(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := writeReasonixSession(
		t, filepath.Join(root, "sessions"), "session-fp-hash",
	)

	provider, ok := newTestProvider(parser.AgentReasonix, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)

	before, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)

	testkit.WriteSourceFile(t, transcript+".meta", `{"id":"session-fp-hash","model":"gpt-4.1",`+
		`"topic_title":"Updated","workspace_root":"/home/u/other",`+
		`"created_at":"2026-02-01T10:00:00Z","updated_at":"2026-02-01T10:10:00Z"}`)

	after, err := provider.Fingerprint(t.Context(), discovered[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash,
		"metadata-only changes must affect the composite fingerprint hash")
}

// TestReasonixProviderChangedPathSidecar verifies a .jsonl.meta sidecar event
// classifies against its sibling transcript.
func TestReasonixProviderChangedPathSidecar(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := writeReasonixSession(
		t, filepath.Join(root, "projects", "proj", "sessions"), "session-cp",
	)

	provider, ok := newTestProvider(parser.AgentReasonix, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path:      transcript + ".meta",
		EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, transcript, sources[0].DisplayPath)
	assert.Equal(t, "proj", sources[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "session-cp",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, transcript, found.DisplayPath)
}

func TestReasonixProviderChangedPathLayouts(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name        string
		dir         string
		sessionID   string
		wantProject string
	}{
		{
			name:        "project bare",
			dir:         filepath.Join(root, "projects", "proj", "sessions"),
			sessionID:   "project-bare",
			wantProject: "proj",
		},
		{
			name:        "project nested",
			dir:         filepath.Join(root, "projects", "proj", "sessions", "project-nested"),
			sessionID:   "project-nested",
			wantProject: "proj",
		},
		{
			name:      "global",
			dir:       filepath.Join(root, "sessions"),
			sessionID: "global-session",
		},
		{
			name:      "archive",
			dir:       filepath.Join(root, "archive"),
			sessionID: "archive-session",
		},
		{
			name:      "subagent",
			dir:       filepath.Join(root, "sessions", "subagents"),
			sessionID: "subagent-session",
		},
	}

	provider, ok := newTestProvider(parser.AgentReasonix, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transcript := writeReasonixSession(t, tt.dir, tt.sessionID)
			sources, err := provider.SourcesForChangedPath(
				t.Context(),
				parser.ChangedPathRequest{Path: transcript, EventKind: "write"},
			)
			require.NoError(t, err)
			require.Len(t, sources, 1)
			assert.Equal(t, transcript, sources[0].DisplayPath)
			assert.Equal(t, tt.wantProject, sources[0].ProjectHint)
		})
	}
}

func TestReasonixProviderChangedPathDeletedSidecarAndTranscript(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := writeReasonixSession(
		t, filepath.Join(root, "projects", "proj", "sessions"), "session-delete",
	)
	meta := transcript + ".meta"
	provider, ok := newTestProvider(parser.AgentReasonix, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	require.NoError(t, os.Remove(meta))
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path:      meta,
		EventKind: "remove",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, transcript, sources[0].DisplayPath,
		"deleted sidecar events must reparse the live transcript")

	require.NoError(t, os.Remove(transcript))
	sources, err = provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path:      transcript,
		EventKind: "remove",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1,
		"deleted transcripts remain candidates for the engine's remove filter")
	assert.Equal(t, transcript, sources[0].DisplayPath)
}
