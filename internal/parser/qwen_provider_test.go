package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQwenProviderSourceMethods(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "-Users-alice-code-sample-project")
	sourcePath := filepath.Join(projectDir, "chats", "session-123.jsonl")
	nonIDPath := filepath.Join(projectDir, "chats", "2025.01.01.jsonl")
	writeSourceFile(t, sourcePath, qwenProviderFixture("session-123"))
	writeSourceFile(t, nonIDPath, qwenProviderFixture("header-session-id"))
	writeSourceFile(t, filepath.Join(projectDir, "notes", "skip.jsonl"), "{}\n")
	writeSourceFile(t, filepath.Join(root, "root-session.jsonl"), "{}\n")
	writeSourceFile(t, filepath.Join(projectDir, "chats", "nested", "deep.jsonl"), "{}\n")

	provider, ok := NewProvider(AgentQwen, ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, []string{nonIDPath, sourcePath}, sourceDisplayPaths(discovered))
	assert.Equal(t, []string{"sample_project", "sample_project"}, sourceProjects(discovered))

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl"}, plan.Roots[0].IncludeGlobs)

	found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		FullSessionID: "host~qwen:session-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	_, ok, err = provider.FindSource(t.Context(), FindSourceRequest{
		RawSessionID: "2025.01.01",
	})
	require.NoError(t, err)
	assert.False(t, ok)

	found, ok, err = provider.FindSource(t.Context(), FindSourceRequest{
		StoredFilePath: nonIDPath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, nonIDPath, found.DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestQwenProviderDiscoversSymlinkedProjectDirectory(t *testing.T) {
	root := t.TempDir()
	targetDir := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-alice-code-sample-project", "chats", "session-123.jsonl")
	targetPath := filepath.Join(targetDir, "chats", "session-123.jsonl")
	writeSourceFile(t, targetPath, qwenProviderFixture("session-123"))
	if err := os.Symlink(targetDir, filepath.Join(root, "-Users-alice-code-sample-project")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := NewProvider(AgentQwen, ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		FullSessionID: "host~qwen:session-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func TestQwenProviderParse(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-alice-code-sample-project", "chats", "session-123.jsonl")
	writeSourceFile(t, sourcePath, qwenProviderFixture("session-123"))

	provider, ok := NewProvider(AgentQwen, ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source:      sources[0],
		Fingerprint: SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, DataVersionCurrent, outcome.Results[0].DataVersion)
	assert.Equal(t, "qwen:session-123", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "sample_project", outcome.Results[0].Result.Session.Project)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func TestQwenProviderFingerprintIncludesContentHash(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-alice-code-sample-project", "chats", "session-123.jsonl")
	writeSourceFile(t, sourcePath, qwenProviderFixture("session-123"))

	provider, ok := NewProvider(AgentQwen, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fp, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	// The legacy processQwen path persisted a full-file content hash; the
	// migrated provider must too, or a resync clears the stored file_hash.
	require.NotEmpty(t, fp.Hash)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source:      sources[0],
		Fingerprint: fp,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, fp.Hash, outcome.Results[0].Result.Session.File.Hash)
}

// TestQwenProviderFindSourceResolvesStoredPathOutsideRoots locks in single-
// session resync parity with the legacy processQwen path: when the DB-stored
// file_path points outside any configured QWEN_PROJECTS_DIR, FindSource must
// still resolve it from the path's implicit <root>/<project>/chats/ layout and
// recover the project as ProjectHint, so a reparse keeps the canonical
// qwen:<stem> ID instead of failing with "provider source not found".
func TestQwenProviderFindSourceResolvesStoredPathOutsideRoots(t *testing.T) {
	storedRoot := t.TempDir()
	sourcePath := filepath.Join(
		storedRoot, "-Users-alice-code-sample-project", "chats", "session-123.jsonl",
	)
	writeSourceFile(t, sourcePath, qwenProviderFixture("session-123"))

	// Provider is configured with an unrelated root, so the in-root lookup
	// cannot match the stored path.
	provider, ok := NewProvider(AgentQwen, ProviderConfig{
		Roots:   []string{t.TempDir()},
		Machine: "devbox",
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{
		StoredFilePath: sourcePath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
	assert.Equal(t, "sample_project", found.ProjectHint)

	outcome, err := provider.Parse(t.Context(), ParseRequest{
		Source:  found,
		Machine: "devbox",
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "qwen:session-123", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "sample_project", outcome.Results[0].Result.Session.Project)

	// A stored path that is not a valid Qwen source shape stays unresolved.
	_, ok, err = provider.FindSource(t.Context(), FindSourceRequest{
		StoredFilePath: filepath.Join(storedRoot, "loose.jsonl"),
	})
	require.NoError(t, err)
	assert.False(t, ok)
}

func qwenProviderFixture(sessionID string) string {
	return strings.Join([]string{
		`{"uuid":"u1","sessionId":"` + sessionID + `","timestamp":"2026-05-05T11:08:38.572Z","type":"user","cwd":"/Users/alice/code/sample-project","message":{"role":"user","parts":[{"text":"Calculate .089 * 7.85788"}]}}`,
		`{"uuid":"u2","sessionId":"` + sessionID + `","timestamp":"2026-05-05T11:08:46.529Z","type":"assistant","cwd":"/Users/alice/code/sample-project","model":"qwen","message":{"role":"model","parts":[{"text":"The user wants multiplication.","thought":true},{"text":"0.089 times 7.85788 is 0.69935132"}]},"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"cachedContentTokenCount":5}}`,
	}, "\n")
}

func TestQwenSubagentSources(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "atlas", "subagents", "parent01")
	usage := `{"sessionId":"parent01","type":"assistant","message":{"role":"model","parts":[]},"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":12}}` + "\n"
	tool := `{"sessionId":"parent01","type":"assistant","message":{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]}}` + "\n"
	path := filepath.Join(dir, "agent-a.jsonl")
	meta := filepath.Join(dir, "agent-a.meta.json")
	writeSourceFile(t, path, usage+tool)
	writeSourceFile(t, filepath.Join(dir, "agent-b.jsonl"), usage)
	writeSourceFile(t, path+".stream", usage)
	writeSourceFile(t, filepath.Join(dir, "other.jsonl"), usage)
	p, ok := NewProvider(AgentQwen, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	refs, err := p.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, refs, 2)
	for _, id := range []string{"agent-a", "agent-b"} {
		raw := "parent01:subagent:" + id
		ref, found, err := p.FindSource(t.Context(), FindSourceRequest{RawSessionID: raw})
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, filepath.Join(dir, id+".jsonl"), ref.DisplayPath)
		out, err := p.Parse(t.Context(), ParseRequest{Source: ref})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		r := out.Results[0].Result
		assert.Equal(t, "qwen:"+raw, r.Session.ID)
		require.Len(t, r.Messages, 1)
		msg := r.Messages[0]
		assert.Empty(t, msg.Model)
		assert.Equal(t, 12, msg.OutputTokens)
		assert.Equal(t, id == "agent-a", msg.HasToolUse)
		assert.Equal(t, id == "agent-b", msg.IsSystem)
	}
	outside := newQwenSourceSet([]string{t.TempDir()})
	ref, found, err := outside.FindSource(t.Context(), FindSourceRequest{StoredFilePath: path})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "atlas", ref.ProjectHint)
	before, err := p.Fingerprint(t.Context(), refs[0])
	require.NoError(t, err)
	for _, tc := range []struct{ body, model, parent string }{
		{`{"persistedCliFlags":{"model":"fallback"}}`, "fallback", "qwen:parent01"},
		{`{"parentAgentId":"bad/id"}`, "", "qwen:parent01:subagent:agent-bad_id"},
		{`{"parentAgentId":"b","model":"primary","persistedCliFlags":{"model":"fallback"}}`, "primary", "qwen:parent01:subagent:agent-b"},
	} {
		writeSourceFile(t, meta, tc.body)
		changed, err := p.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: meta, WatchRoot: root})
		require.NoError(t, err)
		require.Equal(t, []string{path}, sourceDisplayPaths(changed))
		fp, err := p.Fingerprint(t.Context(), changed[0])
		require.NoError(t, err)
		assert.NotEqual(t, before.Hash, fp.Hash)
		out, err := p.Parse(t.Context(), ParseRequest{Source: changed[0], Fingerprint: fp})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		r := out.Results[0].Result
		require.Len(t, r.Messages, 1)
		assert.Equal(t, tc.parent, r.Session.ParentSessionID)
		assert.Equal(t, tc.model, r.Messages[0].Model)
		assert.Equal(t, fp.Size, r.Session.File.Size)
		assert.Equal(t, fp.MTimeNS, r.Session.File.Mtime)
		before = fp
	}
	worker := filepath.Join(root, "atlas", "subagents", "chats", "agent-worker.jsonl")
	writeSourceFile(t, worker, usage)
	refs, err = p.Discover(t.Context())
	require.NoError(t, err)
	assert.Contains(t, sourceDisplayPaths(refs), worker)
	assert.Equal(t, "chats:subagent:agent-worker", qwenSessionIDFromPath(root, worker))
	ref, found, err = outside.FindSource(t.Context(), FindSourceRequest{StoredFilePath: worker})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "atlas", ref.ProjectHint)
}

func TestQwenSubagentsProjectMainChat(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "subagents", "chats", "agent-main.jsonl")
	writeSourceFile(t, path, qwenProviderFixture("agent-main"))
	assert.Equal(t, "agent-main", qwenSessionIDFromPath(root, path))
	p, ok := NewProvider(AgentQwen, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	refs, err := p.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, refs, 1)
	out, err := p.Parse(t.Context(), ParseRequest{Source: refs[0]})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	assert.Equal(t, "qwen:agent-main", out.Results[0].Result.Session.ID)
	assert.Empty(t, out.Results[0].Result.Session.ParentSessionID)
}
