package gemini

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestDiscoverGeminiSessions(t *testing.T) {
	tests := []struct {
		name      string
		files     map[string]string
		wantFiles []string
	}{
		{
			name: "Basic",
			files: map[string]string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-01T10-00-abc123.json"): "{}",
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-02T10-00-def456.json"): "{}",
				filepath.Join("tmp", "hash2", geminiChatsDir, "session-2026-01-03T10-00-ghi789.json"): "{}",
			},
			wantFiles: []string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-01T10-00-abc123.json"),
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-02T10-00-def456.json"),
				filepath.Join("tmp", "hash2", geminiChatsDir, "session-2026-01-03T10-00-ghi789.json"),
			},
		},
		{
			name: "NoChatDir",
			files: map[string]string{
				filepath.Join("tmp", "hash1", "other.txt"): "{}",
			},
			wantFiles: nil,
		},
		{
			name: "SkipsNonSessionFiles",
			files: map[string]string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-abc.json"):  "{}",
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-def.jsonl"): "{}",
				filepath.Join("tmp", "hash1", geminiChatsDir, "other.json"):        "{}",
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-def.txt"):   "{}",
			},
			wantFiles: []string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-abc.json"),
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-def.jsonl"),
			},
		},
		{
			name: "NamedDirs",
			files: map[string]string{
				filepath.Join("tmp", "my-project", geminiChatsDir, "session-2026-01-01T10-00-abc.json"): "{}",
			},
			wantFiles: []string{
				filepath.Join("tmp", "my-project", geminiChatsDir, "session-2026-01-01T10-00-abc.json"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)

			files := discoverGeminiTestSessions(t, dir)

			require.Len(t, files, len(tt.wantFiles), "files count")

			wantMap := make(map[string]bool)
			for _, p := range tt.wantFiles {
				wantMap[filepath.Join(dir, p)] = true
			}

			for _, f := range files {
				assert.Equal(t, parser.AgentGemini, f.Agent, "agent")
				assert.Truef(t, wantMap[f.Path],
					"unexpected file discovered: %q", f.Path)
			}
		})
	}

	t.Run("EmptyChatDir", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "tmp", "hash1", geminiChatsDir), 0o755), "mkdir")
		files := discoverGeminiTestSessions(t, dir)
		assert.Nil(t, files, "expected nil")
	})

	t.Run("Nonexistent", func(t *testing.T) {
		files := discoverGeminiTestSessions(t, filepath.Join(t.TempDir(), "does-not-exist"))
		assert.Nil(t, files, "expected nil")
	})

	t.Run("EmptyDir", func(t *testing.T) {
		files := discoverGeminiTestSessions(t, "")
		assert.Nil(t, files, "expected nil")
	})
}

// TestDiscoverGeminiBuildsProjectMapOncePerRoot guards against rebuilding the
// project map for every discovered source. The map depends only on the root,
// and BuildGeminiProjectMap re-reads and SHA-256-hashes projects.json each
// call, so a per-source rebuild makes discovery scale with session count.
func TestDiscoverGeminiBuildsProjectMapOncePerRoot(t *testing.T) {
	dir := t.TempDir()
	testkit.WriteTree(t, dir, map[string]string{
		filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-01T10-00-a.json"): "{}",
		filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-02T10-00-b.json"): "{}",
		filepath.Join("tmp", "hash2", geminiChatsDir, "session-2026-01-03T10-00-c.json"): "{}",
		filepath.Join("tmp", "hash3", geminiChatsDir, "session-2026-01-04T10-00-d.json"): "{}",
	})

	var calls int
	orig := buildGeminiProjectMap
	buildGeminiProjectMap = func(root string) map[string]GeminiProject {
		calls++
		return orig(root)
	}
	t.Cleanup(func() { buildGeminiProjectMap = orig })

	got := discoverGeminiTestSessions(t, dir)
	require.Len(t, got, 4, "expected all sessions discovered")
	assert.Equal(t, 1, calls,
		"project map should be built once per root, not once per source")
}

func TestFindGeminiSourceFile(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		targetID string
		wantFile string
	}{
		{
			name: "Found",
			files: map[string]string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-19T18-21-b0a4eadd.json"): `{"sessionId":"b0a4eadd-cb99-4165-94d9-64cad5a66d24","messages":[]}`,
			},
			targetID: "b0a4eadd-cb99-4165-94d9-64cad5a66d24",
			wantFile: filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-19T18-21-b0a4eadd.json"),
		},
		{
			name: "FoundJSONL",
			files: map[string]string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-19T18-21-b0a4eadd.jsonl"): "{\"sessionId\":\"b0a4eadd-cb99-4165-94d9-64cad5a66d24\",\"kind\":\"main\"}\n",
			},
			targetID: "b0a4eadd-cb99-4165-94d9-64cad5a66d24",
			wantFile: filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-19T18-21-b0a4eadd.jsonl"),
		},
		{
			name: "Nonexistent",
			files: map[string]string{
				filepath.Join("tmp", "hash1", geminiChatsDir, "session-2026-01-19T18-21-b0a4eadd.json"): `{"sessionId":"b0a4eadd-cb99-4165-94d9-64cad5a66d24","messages":[]}`,
			},
			targetID: "nonexistent-uuid-1234",
			wantFile: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			testkit.WriteTree(t, dir, tt.files)

			got := findGeminiTestSourceFile(t, dir, tt.targetID)
			want := ""
			if tt.wantFile != "" {
				want = filepath.Join(dir, tt.wantFile)
			}

			assert.Equal(t, want, got)
		})
	}

	t.Run("ShortID", func(t *testing.T) {
		dir := t.TempDir()
		for _, id := range []string{"", "a", "abc", "1234567"} {
			got := findGeminiTestSourceFile(t, dir, id)
			assert.Emptyf(t, got, "FindGeminiSourceFile(%q)", id)
		}
	})

	t.Run("EmptyDir", func(t *testing.T) {
		got := findGeminiTestSourceFile(t, "", "b0a4eadd-cb99-4165-94d9-64cad5a66d24")
		assert.Empty(t, got, "expected empty")
	})
}

func TestBuildGeminiProjectMap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	projectsJSON := `{"projects":{"/Users/alice/code/my-app":"my-app"}}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "projects.json"),
		[]byte(projectsJSON), 0o644,
	), "write")

	m := BuildGeminiProjectMap(dir)

	hash := parser.GeminiPathHash("/Users/alice/code/my-app")
	assert.Equal(t, "my_app", m[hash].Project, "project for hash")
	assert.Equal(t, "my_app", m["my-app"].Project, "project for name")
}

// Gemini keeps project paths long after their worktrees are deleted, so the
// map must resolve deleted paths that share a container with one scan.
func TestBuildGeminiProjectMapScansSharedContainerOnce(t *testing.T) {
	container := testkit.NewWorktreeContainer(t)
	deleted := []string{
		filepath.Join(container, "feature-a"),
		filepath.Join(container, "feature-b"),
		filepath.Join(container, "feature-c"),
	}
	projects := map[string]map[string]string{"projects": {}}
	for _, p := range deleted {
		projects["projects"][p] = filepath.Base(p)
	}
	data, err := json.Marshal(projects)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "projects.json"), data, 0o644))
	probes := countGeminiSiblingProbes(t, container)
	require.Equal(t, "my_project", parser.ExtractProjectFromCwd(deleted[0]))
	oneScan := probes.Swap(0)
	require.Positive(t, oneScan)

	m := BuildGeminiProjectMap(dir)

	for _, p := range deleted {
		assert.Equal(t, "my_project", m[parser.GeminiPathHash(p)].Project, p)
	}
	assert.Equal(t, oneScan, probes.Load(),
		"three deleted paths in one container need one scan")
}

func TestBuildGeminiProjectMapMissingFile(t *testing.T) {
	t.Parallel()
	m := BuildGeminiProjectMap(t.TempDir())
	assert.Empty(t, m, "expected empty map")
}

func TestResolveGeminiProject(t *testing.T) {
	projectMap := map[string]GeminiProject{
		parser.GeminiPathHash("/Users/alice/code/my-app"): {Project: "my_app"},
		"my-app":    {Project: "my_app"},
		"worktree1": {Project: "main_repo"},
	}

	tests := []struct {
		name    string
		dirName string
		want    string
	}{
		{
			"HashLookupHit",
			parser.GeminiPathHash("/Users/alice/code/my-app"),
			"my_app",
		},
		{
			"HashLookupMiss",
			parser.GeminiPathHash("/Users/alice/code/other"),
			"unknown",
		},
		{
			"NamedDirInMap",
			"my-app",
			"my_app",
		},
		{
			"NamedDirWorktreeResolved",
			"worktree1",
			"main_repo",
		},
		{
			"NamedDirNotInMap",
			"new-project",
			"new_project",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveGeminiProject(
				tt.dirName, projectMap,
			)
			assert.Equal(t, tt.want, got.Project)
		})
	}
}

func TestBuildGeminiProjectMapTrustedFolders(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	tfJSON := `{"trustedFolders":["/Users/alice/code/my-app","/Users/alice/code/other"]}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "trustedFolders.json"),
		[]byte(tfJSON), 0o644,
	), "write")

	m := BuildGeminiProjectMap(dir)

	hash1 := parser.GeminiPathHash("/Users/alice/code/my-app")
	assert.Equal(t, "my_app", m[hash1].Project, "hash for my-app")
	hash2 := parser.GeminiPathHash("/Users/alice/code/other")
	assert.Equal(t, "other", m[hash2].Project, "hash for other")
}

func TestBuildGeminiProjectMapBothFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	pJSON := `{"projects":{"/Users/alice/code/proj-a":"proj-a"}}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "projects.json"),
		[]byte(pJSON), 0o644,
	), "write")

	tfJSON := `{"trustedFolders":["/Users/alice/code/proj-b"]}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "trustedFolders.json"),
		[]byte(tfJSON), 0o644,
	), "write")

	m := BuildGeminiProjectMap(dir)

	hashA := parser.GeminiPathHash("/Users/alice/code/proj-a")
	assert.Equal(t, "proj_a", m[hashA].Project, "proj-a hash")
	hashB := parser.GeminiPathHash("/Users/alice/code/proj-b")
	assert.Equal(t, "proj_b", m[hashB].Project, "proj-b hash")
}

func TestBuildGeminiProjectMapProjectsWin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	pJSON := `{"projects":{"/Users/alice/code/my-app":"my-app"}}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "projects.json"),
		[]byte(pJSON), 0o644,
	), "write")

	tfJSON := `{"trustedFolders":["/Users/alice/code/my-app"]}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "trustedFolders.json"),
		[]byte(tfJSON), 0o644,
	), "write")

	m := BuildGeminiProjectMap(dir)

	hash := parser.GeminiPathHash("/Users/alice/code/my-app")
	assert.Equal(t, "my_app", m[hash].Project, "hash")
	assert.Equal(t, "my_app", m["my-app"].Project, "name key")
}

func countGeminiSiblingProbes(t *testing.T, dir string) *atomic.Int64 {
	t.Helper()
	var probes atomic.Int64
	orig := parser.ProbeGitfileTarget
	t.Cleanup(func() { parser.ProbeGitfileTarget = orig })
	parser.ProbeGitfileTarget = func(cleaned string) bool {
		if filepath.Base(cleaned) == ".git" &&
			filepath.Dir(filepath.Dir(cleaned)) == dir {
			probes.Add(1)
		}
		return orig(cleaned)
	}
	return &probes
}
