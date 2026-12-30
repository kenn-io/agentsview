package kimi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestKimiProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	legacyPath := filepath.Join(root, "abc123", "uuid-1", "wire.jsonl")
	newPath := filepath.Join(
		root,
		"wd_kimi-code_057f5c09ee3f",
		"session_uuid-2",
		"agents",
		"main",
		"wire.jsonl",
	)
	invalidPath := filepath.Join(
		root,
		"wd_kimi-code_057f5c09ee3f",
		"session_uuid-3",
		"agents",
		"sub agent",
		"wire.jsonl",
	)
	testkit.WriteSourceFile(t, legacyPath, kimiProviderFixture("legacy question"))
	testkit.WriteSourceFile(t, newPath, kimiProviderFixture("new layout question"))
	testkit.WriteSourceFile(t, invalidPath, kimiProviderFixture("bad agent"))
	testkit.WriteSourceFile(t, filepath.Join(root, "abc123", "uuid-1", "other.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "wire.jsonl"), "{}\n")

	provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl", "metadata.json", "state.json"}, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, parser.AgentKimi, discovered[0].Provider)
	assert.Equal(t, legacyPath, discovered[0].DisplayPath)
	assert.Equal(t, "abc123", discovered[0].ProjectHint)
	assert.Equal(t, newPath, discovered[1].DisplayPath)
	assert.Equal(t, "kimi-code", discovered[1].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~kimi:abc123:uuid-1",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, legacyPath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, legacyPath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "wd_kimi-code_057f5c09ee3f:main:session_uuid-2",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, newPath, found.DisplayPath)

	require.NoError(t, os.Remove(legacyPath))
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: legacyPath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, legacyPath, changed[0].DisplayPath)
}

func TestKimiProviderDiscoversSymlinkedProjectDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetRoot := t.TempDir()
	targetProject := filepath.Join(targetRoot, "abc123")
	sourceProject := filepath.Join(root, "abc123")
	sourcePath := filepath.Join(sourceProject, "uuid-1", "wire.jsonl")
	testkit.WriteSourceFile(
		t,
		filepath.Join(targetProject, "uuid-1", "wire.jsonl"),
		kimiProviderFixture("from symlink"),
	)
	if err := os.Symlink(targetProject, sourceProject); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~kimi:abc123:uuid-1",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func TestKimiProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "abc123", "uuid-1", "wire.jsonl")
	testkit.WriteSourceFile(t, sourcePath, kimiProviderFixture("provider question"))

	provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: parser.SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
	assert.Equal(t, "kimi:abc123:uuid-1", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.Project)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func TestKimiProviderCwdCapabilityAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(
		root, "wd_kimi-code_057f5c09ee3f", "session_uuid-cwd",
		"agents", "main", "wire.jsonl",
	)
	testkit.WriteSourceFile(t, sourcePath, kimiConfigUpdateCwdLine(t)+"\n"+
		`{"type":"turn.prompt","input":[{"type":"text","text":"cwd"}]}`+"\n")

	provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	assert.Equal(t, parser.CapabilitySupported, provider.Capabilities().Content.Cwd)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "/Users/helix/Code/mcp-hub", outcome.Results[0].Result.Session.Cwd)
}

func TestKimiProviderParseNewLayoutRoundTrip(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rawID := "wd_kimi-code_057f5c09ee3f:main:session_uuid-2"
	sourcePath := filepath.Join(
		root,
		"wd_kimi-code_057f5c09ee3f",
		"session_uuid-2",
		"agents",
		"main",
		"wire.jsonl",
	)
	testkit.WriteSourceFile(t, sourcePath, kimiProviderFixture("new layout provider question"))

	provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~kimi:" + rawID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, source.DisplayPath)
	assert.Equal(t, "kimi-code", source.ProjectHint)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      source,
		Fingerprint: parser.SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	session := outcome.Results[0].Result.Session
	assert.Equal(t, "kimi:"+rawID, session.ID)
	assert.Empty(t, session.ParentSessionID)
	assert.Equal(t, "kimi-code", session.Project)
	assert.Equal(t, "devbox", session.Machine)
	assert.Equal(t, sourcePath, session.File.Path)
	assert.Equal(t, "abc123", session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func kimiProviderFixture(firstMessage string) string {
	return `{"type":"metadata","protocol_version":"1.3"}` + "\n" +
		`{"timestamp":1704067200.0,"message":{"type":"TurnBegin","payload":{"user_input":[{"type":"text","text":"` + firstMessage + `"}]}}}` + "\n" +
		`{"timestamp":1704067201.0,"message":{"type":"ContentPart","payload":{"type":"text","text":"Done."}}}` + "\n" +
		`{"timestamp":1704067202.0,"message":{"type":"TurnEnd","payload":{}}}` + "\n"
}

// TestKimiProviderFingerprintIncludesContentHash guards that the Kimi provider
// computes a full-file content hash. The legacy per-agent parse stored a
// file_hash; without WithContentHashing the provider fingerprint hash is empty
// and a resync clears the stored file_hash to NULL. Toggle-provable: removing
// WithContentHashing from newKimiSourceSet makes fp.Hash empty and fails here.
func TestKimiProviderFingerprintIncludesContentHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "abc123", "uuid-1", "wire.jsonl")
	testkit.WriteSourceFile(t, sourcePath, kimiProviderFixture("inspect logs"))

	provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fp, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, fp.Hash)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: fp,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, fp.Hash, outcome.Results[0].Result.Session.File.Hash)
}

func TestKimiProviderSessionTitle(t *testing.T) {
	tests := []struct {
		name     string
		state    string
		metadata string
		want     string
	}{
		{name: "state title", state: `{"custom_title":" Chosen name ","title_generated":false}`, want: "Chosen name"},
		{name: "state title beats legacy metadata", state: `{"custom_title":"Current"}`, metadata: `{"title":"Legacy"}`, want: "Current"},
		{name: "legacy metadata title", state: `{"custom_title":null}`, metadata: `{"title":"Legacy"}`, want: "Legacy"},
		{name: "untitled placeholder", metadata: `{"title":"Untitled"}`, want: ""},
		{name: "no title files", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			sessionDir := filepath.Join(root, "abc123", "uuid-1")
			testkit.WriteSourceFile(t, filepath.Join(sessionDir, "wire.jsonl"), kimiProviderFixture("provider question"))
			if tt.state != "" {
				testkit.WriteSourceFile(t, filepath.Join(sessionDir, "state.json"), tt.state)
			}
			if tt.metadata != "" {
				testkit.WriteSourceFile(t, filepath.Join(sessionDir, "metadata.json"), tt.metadata)
			}
			provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, tt.want, outcome.Results[0].Result.Session.SessionName)
			assert.Equal(t, "provider question", outcome.Results[0].Result.Session.FirstMessage)
		})
	}

	t.Run("state change resyncs the transcript", func(t *testing.T) {
		root := t.TempDir()
		sessionDir := filepath.Join(root, "abc123", "uuid-1")
		wirePath := filepath.Join(sessionDir, "wire.jsonl")
		statePath := filepath.Join(sessionDir, "state.json")
		testkit.WriteSourceFile(t, wirePath, kimiProviderFixture("provider question"))
		testkit.WriteSourceFile(t, statePath, `{"custom_title":"Before"}`)
		provider, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		before, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)

		testkit.WriteSourceFile(t, statePath, `{"custom_title":"After rename"}`)
		after, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		assert.NotEqual(t, before.Hash, after.Hash)
		changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: statePath})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, sources[0].Key, changed[0].Key)
	})
}

func TestKimiSubagentSources(t *testing.T) {
	root := t.TempDir()
	p, ok := newTestProvider(parser.AgentKimi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	path := filepath.Join(root, "atlas", "parent01", "subagents", "worker", "wire.jsonl")
	testkit.WriteSourceFile(t, path, kimiProviderFixture("question"))
	refs, err := p.Discover(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{path}, parsertest.SourceDisplayPaths(refs))
	rawID := "atlas:subagents:parent01:worker"
	out, err := p.Parse(t.Context(), parser.ParseRequest{Source: refs[0]})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	sess := out.Results[0].Result.Session
	assert.Equal(t, "kimi:"+rawID, sess.ID)
	assert.Equal(t, "kimi:atlas:parent01", sess.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, sess.RelationshipType)
	assert.Equal(t, "atlas", sess.Project)
}
