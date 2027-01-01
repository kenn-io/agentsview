package claude

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudeProviderScopedDiscoveryBoundsTraversal(t *testing.T) {
	base := filepath.Clean(t.TempDir())
	for i := range 128 {
		testkit.WriteSourceFile(t, filepath.Join(base, fmt.Sprintf("sibling-%d", i), "other.jsonl"), testkit.ClaudeTranscript("other"))
	}
	for _, mode := range []string{"project", "subagents", "file", "gone", "ancestor file", "unreadable scope", "overlap", "multi-root", "unreadable nested", "symlink", "yield error", "root yield error", "file yield error"} {
		t.Run(mode, func(t *testing.T) {
			root := base
			if mode == "symlink" || mode == "root yield error" {
				root = filepath.Clean(t.TempDir())
			}
			project := filepath.Join(root, "target")
			if mode == "symlink" {
				require.NoError(t, os.Symlink(filepath.Clean(t.TempDir()), project))
			}
			main := filepath.Join(project, "session-main.jsonl")
			subagents := filepath.Join(project, "session-main", "subagents")
			child := filepath.Join(subagents, "agent-child.jsonl")
			healthy := filepath.Join(root, "healthy", "session-healthy.jsonl")
			testkit.WriteSourceFile(t, main, testkit.ClaudeTranscript("main"))
			testkit.WriteSourceFile(t, child, testkit.ClaudeTranscript("child"))
			testkit.WriteSourceFile(t, filepath.Join(project, "blocked"), "file")
			roots := []string{root}
			if mode == "multi-root" {
				roots = append(roots, filepath.Clean(t.TempDir()))
				healthy = filepath.Join(roots[1], "healthy", "session-healthy.jsonl")
			}
			testkit.WriteSourceFile(t, healthy, testkit.ClaudeTranscript("healthy"))
			bounded := mode == "project" || mode == "subagents" || mode == "file" || mode == "gone" || mode == "ancestor file" || mode == "unreadable scope"
			requested := []string{subagents, project, filepath.Dir(healthy)}
			want := []string{main, child, healthy}
			switch mode {
			case "project":
				requested, want = []string{project}, []string{main, child}
			case "subagents":
				requested, want = []string{subagents}, []string{child}
			case "file", "file yield error":
				requested, want = []string{main}, []string{main}
			case "gone":
				requested, want = []string{filepath.Join(root, "gone")}, nil
			case "ancestor file":
				requested, want = []string{filepath.Join(project, "blocked", "subagents")}, nil
			case "unreadable scope":
				requested, want = []string{project}, nil
			case "unreadable nested":
				want = []string{main, healthy}
			case "root yield error":
				requested = []string{root}
			}
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: roots})
			require.True(t, ok)
			var scopes []parser.ReconciliationScope
			for _, path := range requested {
				plan, err := provider.ResolveReconciliationScopes(t.Context(), parser.ReconciliationScopeRequest{Roots: []string{path}})
				require.NoError(t, err)
				scopes = append(scopes, plan.Scopes...)
			}
			reads := make(map[string]int)
			ctx := parser.WithStreamingDirectoryReader(t.Context(), func(ctx context.Context, path string, yield func(os.DirEntry) error) error {
				reads[path]++
				if mode == "unreadable scope" && path == project || mode == "unreadable nested" && path == subagents {
					return os.ErrPermission
				}
				return parser.StreamDirectoryEntriesDirect(ctx, path, yield)
			})
			var paths []string
			stop := errors.New("consumer stopped")
			err := provider.(parser.ScopedStreamingDiscoverer).DiscoverScopesEach(ctx, scopes, func(source parser.SourceRef) error {
				paths = append(paths, source.DisplayPath)
				wantRoot, wantProject := root, "target"
				if source.DisplayPath == healthy {
					wantRoot, wantProject = roots[len(roots)-1], "healthy"
				}
				assert.Equal(t, wantRoot, source.Opaque.(ClaudeSource).Root)
				assert.Equal(t, wantProject, source.ProjectHint)
				if strings.HasSuffix(mode, "yield error") {
					return stop
				}
				return nil
			})
			switch mode {
			case "unreadable scope", "unreadable nested":
				require.ErrorIs(t, err, os.ErrPermission)
				assert.ElementsMatch(t, want, paths)
			case "yield error", "root yield error", "file yield error":
				require.Equal(t, stop, err)
				assert.Len(t, paths, 1)
			default:
				require.NoError(t, err)
				assert.ElementsMatch(t, want, paths)
			}
			if bounded {
				assert.LessOrEqual(t, len(reads), 3, "discovery work must stay constant as siblings grow")
				for path := range reads {
					assert.True(t, parser.ReconciliationScopeWithinOrSame(path, requested[0]), "read outside the requested subtree: %s", path)
				}
			}
			if mode == "multi-root" {
				assert.Equal(t, map[string]int{project: 1, filepath.Dir(subagents): 1, subagents: 1, filepath.Dir(healthy): 1}, reads)
			}
			for path, count := range reads {
				assert.Equal(t, 1, count, "repeated directory read: %s", path)
			}
		})
	}
}

func TestClaudeProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := "-Users-dev-code-demo"
	sessionID := "session-main"
	sourcePath := filepath.Join(root, projectDir, sessionID+".jsonl")
	subagentPath := filepath.Join(
		root,
		projectDir,
		sessionID,
		"subagents",
		"workflows",
		"wf-123",
		"agent-worker.jsonl",
	)
	testkit.WriteSourceFile(t, sourcePath, testkit.ClaudeTranscript("main question"))
	testkit.WriteSourceFile(t, subagentPath, testkit.ClaudeTranscript("subagent question"))
	testkit.WriteSourceFile(
		t,
		filepath.Join(root, projectDir, sessionID, "subagents", "not-agent.jsonl"),
		testkit.ClaudeTranscript("ignored"),
	)
	flatSubagentPath := filepath.Join(root, projectDir, "agent-root.jsonl")
	testkit.WriteSourceFile(t, flatSubagentPath, testkit.ClaudeTranscript("flat subagent question"))

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl", "agent-*.meta.json"}, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	assert.ElementsMatch(t, []string{sourcePath, subagentPath, flatSubagentPath}, []string{
		discovered[0].DisplayPath,
		discovered[1].DisplayPath,
		discovered[2].DisplayPath,
	})
	for _, source := range discovered {
		assert.Equal(t, parser.AgentClaude, source.Provider)
		assert.Equal(t, projectDir, source.ProjectHint)
	}

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "remote~" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "agent-worker",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, subagentPath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, subagentPath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: subagentPath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, subagentPath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(subagentPath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: subagentPath, EventKind: "rename", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, subagentPath, changed[0].DisplayPath)

	flatChanged, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      flatSubagentPath,
			EventKind: "write",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	require.Len(t, flatChanged, 1)
	assert.Equal(t, flatSubagentPath, flatChanged[0].DisplayPath)

	ignored, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, projectDir, sessionID, "subagents", "not-agent.jsonl"),
			EventKind: "write",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, ignored)
}

func TestClaudeFullParseHonorsContextBetweenLines(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	testkit.WriteSourceFile(t, path, testkit.ClaudeTranscript("question"))
	ctx := testkit.NewCancelOnErrCheckContext(t, 4)

	_, _, err := ClaudeParseFile(
		ctx, path, "project", "machine", ClaudeParseOptions{},
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudeProviderDiscoversSymlinkedProjectDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetRoot := t.TempDir()
	projectDir := "-Users-dev-code-demo"
	sessionID := "session-main"
	targetProject := filepath.Join(targetRoot, projectDir)
	sourceProject := filepath.Join(root, projectDir)
	sourcePath := filepath.Join(sourceProject, sessionID+".jsonl")
	subagentPath := filepath.Join(
		sourceProject,
		sessionID,
		"subagents",
		"jobs",
		"job-1",
		"agent-linked.jsonl",
	)
	testkit.WriteSourceFile(
		t,
		filepath.Join(targetProject, sessionID+".jsonl"),
		testkit.ClaudeTranscript("from symlink"),
	)
	testkit.WriteSourceFile(
		t,
		filepath.Join(targetProject, sessionID, "subagents", "jobs", "job-1", "agent-linked.jsonl"),
		testkit.ClaudeTranscript("from symlink subagent"),
	)
	if err := os.Symlink(targetProject, sourceProject); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.ElementsMatch(t, []string{sourcePath, subagentPath}, parsertest.SourceDisplayPaths(discovered))

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "agent-linked",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, subagentPath, found.DisplayPath)
}

// A followed project-directory symlink whose target cannot be resolved must
// surface incomplete streaming discovery rather than reading as absent:
// reconciliation treats a clean DiscoverEach as authoritative and would
// tombstone every session beneath the symlink.
func TestClaudeProviderStreamingDiscoveryPropagatesProjectSymlinkErrors(t *testing.T) {
	discoverEach := func(t *testing.T, root string) ([]string, error) {
		t.Helper()
		provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
			Roots: []string{root},
		})
		require.True(t, ok)
		discoverer, ok := provider.(parser.StreamingDiscoverer)
		require.True(t, ok)
		var yielded []string
		err := discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
			yielded = append(yielded, source.DisplayPath)
			return nil
		})
		return yielded, err
	}
	healthyPath := func(root string) string {
		return filepath.Join(root, "-Users-dev-code-demo", "session-main.jsonl")
	}

	t.Run("dangling project symlink", func(t *testing.T) {
		root := t.TempDir()
		testkit.WriteSourceFile(t, healthyPath(root), testkit.ClaudeTranscript("hello claude"))
		target := filepath.Join(t.TempDir(), "linked-project")
		require.NoError(t, os.MkdirAll(target, 0o755))
		link := filepath.Join(root, "linked")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		require.NoError(t, os.RemoveAll(target))

		yielded, err := discoverEach(t, root)

		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrNotExist)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		// The walker records the failure and continues with healthy siblings.
		assert.Equal(t, []string{healthyPath(root)}, yielded)

		require.NoError(t, os.Remove(link))
		yielded, err = discoverEach(t, root)
		require.NoError(t, err)
		assert.Equal(t, []string{healthyPath(root)}, yielded)
	})

	t.Run("unstatable project symlink target", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory read permissions are not enforced on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		root := t.TempDir()
		testkit.WriteSourceFile(t, healthyPath(root), testkit.ClaudeTranscript("hello claude"))
		targetParent := t.TempDir()
		target := filepath.Join(targetParent, "linked-project")
		require.NoError(t, os.MkdirAll(target, 0o755))
		if err := os.Symlink(target, filepath.Join(root, "linked")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		require.NoError(t, os.Chmod(targetParent, 0o000))
		t.Cleanup(func() { _ = os.Chmod(targetParent, 0o755) })

		yielded, err := discoverEach(t, root)

		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrPermission)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		assert.Equal(t, []string{healthyPath(root)}, yielded)

		require.NoError(t, os.Chmod(targetParent, 0o755))
		yielded, err = discoverEach(t, root)
		require.NoError(t, err)
		assert.Equal(t, []string{healthyPath(root)}, yielded)
	})
}

func TestClaudeRawCaptureRootReplacementIsIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name string
		file bool
		err  error
	}{
		{name: "project temporarily vanishes after enumeration", err: os.ErrNotExist},
		{name: "project temporarily becomes a file after enumeration", file: true, err: syscall.ENOTDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "sessions")
			project := filepath.Join(root, "project")
			testkit.WriteSourceFile(t, filepath.Join(project, "session-main.jsonl"), testkit.ClaudeTranscript("hello claude"))
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			ctx := parser.WithStreamingDirectoryReader(t.Context(), func(ctx context.Context, path string, yield func(os.DirEntry) error) error {
				return parser.StreamDirectoryEntriesDirect(ctx, path, func(entry os.DirEntry) error {
					if path != root || entry.Name() != "project" {
						return yield(entry)
					}
					moved := filepath.Join(base, "moved-project")
					require.NoError(t, os.Rename(project, moved))
					if tc.file {
						require.NoError(t, os.WriteFile(project, []byte("replacement"), 0o600))
					}
					err := yield(entry)
					if tc.file {
						require.NoError(t, os.Remove(project))
					}
					require.NoError(t, os.Rename(moved, project))
					return err
				})
			})

			discovery, err := parser.DiscoverRawCaptureSources(ctx, provider)

			require.ErrorIs(t, err, tc.err)
			var incomplete parser.DiscoveryIncompleteError
			require.ErrorAs(t, err, &incomplete)
			assert.False(t, discovery.Complete)
		})
	}

	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "ignored.txt"), nil, 0o600,
	))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	paused := make(chan struct{})
	resume := make(chan struct{})
	progressCalls := 0
	ctx := parser.WithRawCaptureDiscoveryProgress(t.Context(), func() error {
		progressCalls++
		if progressCalls == 2 {
			close(paused)
			<-resume
		}
		return nil
	})
	type discoveryResult struct {
		discovery parser.RawCaptureDiscovery
		err       error
	}
	resultCh := make(chan discoveryResult, 1)
	go func() {
		discovery, err := parser.DiscoverRawCaptureSources(ctx, provider)
		resultCh <- discoveryResult{discovery: discovery, err: err}
	}()

	<-paused
	require.NoError(t, os.Rename(root, root+"-old"))
	require.NoError(t, os.Mkdir(root, 0o700))
	close(resume)
	result := <-resultCh

	require.Error(t, result.err)
	require.ErrorIs(t, result.err, parser.ErrStreamingDirectoryChanged)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, result.err, &incomplete)
	assert.False(t, result.discovery.Complete)
}

func TestClaudeProviderStreamingDiscoveryStopsAfterYieldError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, project := range []string{"-Users-dev-code-one", "-Users-dev-code-two"} {
		testkit.WriteSourceFile(
			t, filepath.Join(root, project, "session.jsonl"),
			testkit.ClaudeTranscript("streamed"),
		)
	}
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)

	stop := errors.New("stop discovery")
	calls := 0
	err := discoverer.DiscoverEach(t.Context(), func(parser.SourceRef) error {
		calls++
		return stop
	})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, 1, calls)
}

func TestClaudeProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := "-Users-dev-code-demo"
	sessionID := "session-main"
	sourcePath := filepath.Join(root, projectDir, sessionID+".jsonl")
	testkit.WriteSourceFile(t, sourcePath, testkit.ClaudeTranscript("parse question"))

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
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
	require.False(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, sessionID, result.Result.Session.ID)
	assert.Equal(t, parser.AgentClaude, result.Result.Session.Agent)
	assert.Equal(t, "demo", result.Result.Session.Project)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, sourcePath, result.Result.Session.File.Path)
	assert.Equal(t, "abc123", result.Result.Session.File.Hash)
	assert.Equal(t, "parse question", result.Result.Session.FirstMessage)
	assert.Len(t, result.Result.Messages, 2)
}

func TestClaudeProviderParseAdoptsAITitle(t *testing.T) {
	tests := []struct {
		name  string
		extra []string
		want  string
	}{
		{name: "ai title only", extra: []string{`{"type":"ai-title","aiTitle":" Generated Title "}`}, want: "Generated Title"},
		{name: "last title wins", extra: []string{`{"type":"ai-title","aiTitle":"Old"}`, `{"type":"ai-title","aiTitle":"New"}`}, want: "New"},
		{name: "rename before title", extra: []string{`{"type":"system","content":"<command-name>/rename</command-name><command-args>Renamed</command-args>"}`, `{"type":"ai-title","aiTitle":"Generated"}`}, want: "Renamed"},
		{name: "rename after title", extra: []string{`{"type":"ai-title","aiTitle":"Generated"}`, `{"type":"system","content":"<command-name>/rename</command-name><command-args>Renamed</command-args>"}`}, want: "Renamed"},
		{name: "empty rename clears title", extra: []string{`{"type":"ai-title","aiTitle":"Generated"}`, `{"type":"system","content":"<command-name>/rename</command-name><command-args></command-args>"}`}, want: ""},
		{name: "invalid titles keep fallback", extra: []string{`{"type":"ai-title","aiTitle":""}`, `{"type":"ai-title","aiTitle":42}`, `{"type":"ai-title"}`, `{malformed`}, want: ""},
		{name: "custom title beats ai title", extra: []string{`{"type":"custom-title","customTitle":" Custom "}`, `{"type":"ai-title","aiTitle":"Generated"}`}, want: "Custom"},
		{name: "custom title after rename wins", extra: []string{`{"type":"system","content":"<command-name>/rename</command-name><command-args>Renamed</command-args>"}`, `{"type":"custom-title","customTitle":"Custom"}`}, want: "Custom"},
		{name: "rename after custom title wins", extra: []string{`{"type":"custom-title","customTitle":"Custom"}`, `{"type":"system","content":"<command-name>/rename</command-name><command-args>Renamed</command-args>"}`}, want: "Renamed"},
		{name: "invalid custom titles keep ai title", extra: []string{`{"type":"ai-title","aiTitle":"Generated"}`, `{"type":"custom-title","customTitle":""}`, `{"type":"custom-title","customTitle":42}`, `{"type":"custom-title"}`}, want: "Generated"},
		{name: "agent name and session name stay decoys", extra: []string{`{"type":"agent-name","agentName":"Agent"}`, `{"type":"user","sessionName":"Session"}`}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "session.jsonl")
			lines := append([]string{
				`{"type":"user","timestamp":"2026-01-01T00:00:00Z","uuid":"u1","message":{"content":"First question"}}`,
				`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"text","text":"Answer"}]}}`,
			}, tt.extra...)
			testkit.WriteSourceFile(t, path, strings.Join(lines, "\n")+"\n")
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, tt.want, outcome.Results[0].Result.Session.SessionName)
			t.Logf("SessionName=%q", outcome.Results[0].Result.Session.SessionName)
			assert.Equal(t, "First question", outcome.Results[0].Result.Session.FirstMessage)
			require.Len(t, outcome.Results[0].Result.Messages, 2)
			assert.Equal(t, "Answer", outcome.Results[0].Result.Messages[1].Content)
		})
	}
	t.Run("fork title fans out", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "project", "fork.jsonl")
		lines := []string{testkit.ClaudeMetadataLine(map[string]any{
			"type": "user", "uuid": "root", "message": map[string]any{"content": "Fork question"},
		}), testkit.ClaudeMetadataLine(map[string]any{
			"type": "assistant", "uuid": "root-answer", "parentUuid": "root",
			"message": map[string]any{"content": []map[string]any{{"type": "text", "text": "Root answer"}}},
		})}
		for _, prefix := range []string{"first", "second"} {
			parent := "root-answer"
			for i := 1; i <= 4; i++ {
				user := fmt.Sprintf("%s-user-%d", prefix, i)
				assistant := fmt.Sprintf("%s-assistant-%d", prefix, i)
				lines = append(lines, testkit.ClaudeMetadataLine(map[string]any{
					"type": "user", "uuid": user, "parentUuid": parent,
					"message": map[string]any{"content": fmt.Sprintf("%s question %d", prefix, i)},
				}), testkit.ClaudeMetadataLine(map[string]any{
					"type": "assistant", "uuid": assistant, "parentUuid": user,
					"message": map[string]any{"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%s answer %d", prefix, i)}}},
				}))
				parent = assistant
			}
		}
		lines = append(lines, `{"type":"ai-title","aiTitle":"Fork title"}`)
		testkit.WriteSourceFile(t, path, strings.Join(lines, "\n")+"\n")
		provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 2)
		for _, result := range outcome.Results {
			assert.Equal(t, "Fork title", result.Result.Session.SessionName)
		}
	})
}

func TestClaudeProviderUploadAndTitleBoundaries(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "upload.jsonl")
	testkit.WriteSourceFile(t, path, strings.Join([]string{
		`{"type":"ai-title","aiTitle":"Uploaded title"}`,
		`{"type":"user","sessionId":"upload-session","isSidechain":false,"message":{"content":"Uploaded question"}}`,
	}, "\n")+"\n")
	results, err := parseClaudeSession(path, "uploaded-project", "devbox")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.SessionName)
	assert.Equal(t, "uploaded-project", results[0].Session.Project)
	assert.Equal(t, "Uploaded question", results[0].Session.FirstMessage)
}

func TestClaudeProviderIncrementalTitleEscalation(t *testing.T) {
	emptyName := ""
	existingName := "Existing title"
	tests := []struct {
		name         string
		storedName   *string
		appended     string
		wantStatus   parser.IncrementalStatus
		wantForce    bool
		wantConsumed int64
		wantMessages int
		wantContent  string
	}{
		{
			name:         "empty stored name",
			storedName:   &emptyName,
			appended:     `{"type":"ai-title","aiTitle":"Appended title"}`,
			wantStatus:   parser.IncrementalNeedsFullParse,
			wantForce:    true,
			wantMessages: 0,
		},
		{
			name:         "existing stored name",
			storedName:   &existingName,
			appended:     `{"type":"ai-title","aiTitle":"Appended title"}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"ai-title","aiTitle":"Appended title"}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "stored name unavailable",
			appended:     `{"type":"ai-title","aiTitle":"Appended title"}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"ai-title","aiTitle":"Appended title"}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "empty title",
			storedName:   &emptyName,
			appended:     `{"type":"ai-title","aiTitle":""}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"ai-title","aiTitle":""}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "non-string title",
			storedName:   &emptyName,
			appended:     `{"type":"ai-title","aiTitle":42}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"ai-title","aiTitle":42}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "missing title field",
			storedName:   &emptyName,
			appended:     `{"type":"ai-title"}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"ai-title"}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "custom title differs from stored name",
			storedName:   &existingName,
			appended:     `{"type":"custom-title","customTitle":"Renamed"}`,
			wantStatus:   parser.IncrementalNeedsFullParse,
			wantForce:    true,
			wantMessages: 0,
		},
		{
			name:         "custom title repeats stored name",
			storedName:   &existingName,
			appended:     `{"type":"custom-title","customTitle":"Existing title"}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"custom-title","customTitle":"Existing title"}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "custom title without stored name",
			appended:     `{"type":"custom-title","customTitle":"Renamed"}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"custom-title","customTitle":"Renamed"}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "empty custom title",
			storedName:   &existingName,
			appended:     `{"type":"custom-title","customTitle":""}`,
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(`{"type":"custom-title","customTitle":""}`) + 1),
			wantMessages: 0,
		},
		{
			name:         "malformed line",
			storedName:   &emptyName,
			appended:     `{malformed`,
			wantStatus:   parser.IncrementalNoNewData,
			wantMessages: 0,
		},
		{
			name:         "ordinary user message",
			storedName:   &emptyName,
			appended:     testjsonl.ClaudeUserJSON("Appended question", testkit.TimeEarlyS5),
			wantStatus:   parser.IncrementalApplied,
			wantConsumed: int64(len(testjsonl.ClaudeUserJSON("Appended question", testkit.TimeEarlyS5)) + 1),
			wantMessages: 1,
			wantContent:  "Appended question",
		},
	}

	statusName := func(status parser.IncrementalStatus) string {
		switch status {
		case parser.IncrementalNoNewData:
			return "IncrementalNoNewData"
		case parser.IncrementalApplied:
			return "IncrementalApplied"
		case parser.IncrementalNeedsFullParse:
			return "IncrementalNeedsFullParse"
		default:
			return "IncrementalUnsupported"
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "incremental.jsonl")
			initial := testkit.ClaudeTranscript("First question")
			testkit.WriteSourceFile(t, path, initial)
			info, err := os.Stat(path)
			require.NoError(t, err)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(tt.appended + "\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			current, err := os.Stat(path)
			require.NoError(t, err)
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "incremental"})
			require.NoError(t, err)
			require.True(t, ok)
			outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
				Source: source, Fingerprint: parser.SourceFingerprint{Key: path, Size: current.Size()},
				SessionID: "incremental", Offset: info.Size(), StartOrdinal: 2,
				StoredSessionName: tt.storedName,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantForce, outcome.ForceReplace)
			assert.Equal(t, tt.wantConsumed, outcome.ConsumedBytes)
			assert.Len(t, outcome.Messages, tt.wantMessages)
			if tt.wantContent != "" {
				require.Len(t, outcome.Messages, 1)
				assert.Equal(t, tt.wantContent, outcome.Messages[0].Content)
			}
			t.Logf("appended=%s status=%s force_replace=%t consumed=%d messages=%d", tt.appended, statusName(status), outcome.ForceReplace, outcome.ConsumedBytes, len(outcome.Messages))
		})
	}
}

func TestClaudeProviderParseResolvesPersistedToolResultsThroughStoredPathResolver(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := "demo-project"
	sessionID := "session-persisted"
	sourcePath := filepath.Join(root, projectDir, sessionID+".jsonl")
	resultPath := filepath.Join(
		root, projectDir, sessionID, "tool-results", "r1.txt",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(resultPath), 0o755))
	fullOutput := "resolved full output line 1\nresolved full output line 2\n"
	require.NoError(t, os.WriteFile(resultPath, []byte(fullOutput), 0o644))
	// The transcript references the companion through a canonical stored
	// spelling that no longer matches the on-disk layout; only the caller's
	// StoredPathResolver can map it back to the physical companion file.
	storedPath := "devbox:" + resultPath
	persistedNotice := "<persisted-output>\nOutput too large (35B). Full output saved to: " +
		storedPath + "\n</persisted-output>"
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2026-08-13T12:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/work/demo"}`,
		`{"type":"assistant","timestamp":"2026-08-13T12:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make"}}]}}`,
		`{"type":"user","timestamp":"2026-08-13T12:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + strconv.Quote(persistedNotice) + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + strconv.Quote(storedPath) + `,"persistedOutputSize":35}}`,
	}, "\n") + "\n"
	testkit.WriteSourceFile(t, sourcePath, content)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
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
		Machine:     "devbox",
		StoredPathResolver: func(path string) (string, bool) {
			if unqualified, found := strings.CutPrefix(path, "devbox:"); found {
				return unqualified, true
			}
			return "", false
		},
	})

	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	messages := outcome.Results[0].Result.Messages
	require.Len(t, messages, 3)
	toolResults := messages[2].ToolResults
	require.Len(t, toolResults, 1)
	assert.Equal(t, len(fullOutput), toolResults[0].ContentLength)
	assert.Equal(t, fullOutput, toolResults[0].DecodedContent(),
		"a stored persisted-output path must resolve through ParseRequest.StoredPathResolver")
}

// A changed tool result must recapture every source whose raw capture plan
// uploads it. Sync selects only the owning transcript, because a subagent's
// transcript-only fingerprint cannot change with its parent's results.
func TestClaudeToolResultChangeSelectsSourcesByConsumer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "project-a")
	owner := filepath.Join(projectDir, "session-1.jsonl")
	subagent := filepath.Join(projectDir, "session-1", "subagents", "agent-a1.jsonl")
	for _, path := range []string{owner, subagent, filepath.Join(projectDir, "session-2.jsonl")} {
		testkit.WriteSourceFile(t, path, testkit.ClaudeTranscript(filepath.Base(path)))
	}
	result := filepath.Join(projectDir, "session-1", "tool-results", "out.txt")
	testkit.WriteSourceFile(t, result, "output\n")
	resultInfo, err := os.Stat(result)
	require.NoError(t, err)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	var uploaders []string
	for _, source := range discovered {
		plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		for _, entry := range plan.Entries {
			info, err := os.Stat(entry.LocalPath)
			require.NoError(t, err)
			if os.SameFile(resultInfo, info) {
				uploaders = append(uploaders, source.Key)
			}
		}
	}
	keys := func(sources []parser.SourceRef) []string {
		out := make([]string, 0, len(sources))
		for _, source := range sources {
			out = append(out, source.Key)
		}
		return out
	}

	req := parser.ChangedPathRequest{Path: result, EventKind: "change", WatchRoot: root}
	captured, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, req)
	require.NoError(t, err)
	synced, err := provider.SourcesForChangedPath(t.Context(), req)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{owner, subagent}, uploaders)
	assert.ElementsMatch(t, uploaders, keys(captured))
	assert.Equal(t, []string{owner}, keys(synced))
}

func TestClaudePlanRawCaptureCarriesRecordedForkParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "demo-project")
	worktreeDir := filepath.Join(root, "demo-project-worktree")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	require.NoError(t, os.MkdirAll(worktreeDir, 0o755))
	origPath := filepath.Join(projectDir, "orig-1111.jsonl")
	forkPath := filepath.Join(worktreeDir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(origPath, []byte(compactedOriginalContent()), 0o644))
	fork := compactedForkContent(lineageDerivedFromLine("fork-2222", "fork:orig-1111"))
	require.NoError(t, os.WriteFile(forkPath, []byte(fork), 0o644))

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	var forkSource parser.SourceRef
	for _, source := range sources {
		if strings.HasSuffix(source.Key, "fork-2222.jsonl") {
			forkSource = source
		}
	}
	require.NotEmpty(t, forkSource.Key)

	// The fork's root is not the original's and it sits in another
	// project directory, so only the recorded link names the transcript
	// the parser trims against.
	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, forkSource)
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, "demo-project/orig-1111.jsonl", plan.Entries[1].Path)
	assert.True(t, plan.Entries[1].Appendable)
}

func TestClaudePlanRawCaptureCarriesLineageSiblingInputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "demo-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	origPath := filepath.Join(projectDir, "orig-1111.jsonl")
	forkPath := filepath.Join(projectDir, "fork-2222.jsonl")
	unrelatedPath := filepath.Join(projectDir, "unrelated-3333.jsonl")
	require.NoError(t, os.WriteFile(origPath, []byte(lineageOriginalContent()), 0o644))
	require.NoError(t, os.WriteFile(forkPath, []byte(lineageForkContent()), 0o644))
	unrelated := strings.Join([]string{
		lineageUserLine("z1", "", "2026-02-01T10:00:00Z", "unrelated-3333", "", "other root"),
		lineageAssistantLine("z2", "z1", "2026-02-01T10:00:05Z", "unrelated-3333", "", "msg_z", "other answer", 3),
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(unrelatedPath, []byte(unrelated), 0o644))
	subagentDir := filepath.Join(projectDir, "fork-2222", "subagents", "agent-4444")
	require.NoError(t, os.MkdirAll(subagentDir, 0o755))
	subagentPath := filepath.Join(subagentDir, "agent-4444.jsonl")
	require.NoError(t, os.WriteFile(subagentPath, []byte(lineageForkContent()), 0o644))

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 4)
	findSource := func(suffix string) parser.SourceRef {
		for _, source := range sources {
			if strings.HasSuffix(source.Key, suffix) {
				return source
			}
		}
		require.FailNowf(t, "test failed", "source %s not discovered", suffix)
		return parser.SourceRef{}
	}

	// The bg fork replays the original's chain, so its capture plan must carry
	// the original transcript as an appendable lineage input: the original
	// can keep growing independently of the fork.
	forkPlan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, findSource("fork-2222.jsonl"))
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, forkPlan.Entries, 2)
	assert.Equal(t, "demo-project/fork-2222.jsonl", forkPlan.Entries[0].Path)
	assert.True(t, forkPlan.Entries[0].Appendable)
	assert.Equal(t, "demo-project/orig-1111.jsonl", forkPlan.Entries[1].Path)
	assert.True(t, forkPlan.Entries[1].Appendable,
		"sibling lineage inputs can grow independently of the fork")
	// Windows temp roots can surface the same physical file under both 8.3
	// and expanded path spellings, so compare file identity, not strings.
	assertSameFile := func(want, got string) {
		wantInfo, err := os.Stat(want)
		require.NoError(t, err)
		gotInfo, err := os.Stat(got)
		require.NoError(t, err)
		assert.True(t, os.SameFile(wantInfo, gotInfo),
			"expected LocalPath %q to refer to %q", got, want)
	}
	assertSameFile(forkPath, forkPlan.Entries[0].LocalPath)
	assertSameFile(origPath, forkPlan.Entries[1].LocalPath)

	// The interactive original never trims, so its plan must not carry
	// siblings; the unrelated-root transcript and subagent transcripts never
	// participate in lineage either.
	origPlan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, findSource("orig-1111.jsonl"))
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, origPlan.Entries, 1)
	assert.Equal(t, "demo-project/orig-1111.jsonl", origPlan.Entries[0].Path)
	assert.True(t, origPlan.Entries[0].Appendable)

	subagentPlan, supported, err := parser.ResolveRawCapturePlan(
		t.Context(), provider, findSource("agent-4444.jsonl"))
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, subagentPlan.Entries, 1)
	assert.True(t, subagentPlan.Entries[0].Appendable)
}

func TestClaudeProviderParseIncremental(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-dev-code-demo", "inc.jsonl")
	initial := testjsonl.JoinJSONL(
		`{"type":"agent-setting","entrypoint":"sdk-cli"}`,
		testjsonl.ClaudeUserJSON("hello world", testkit.TimeEarly),
		testjsonl.ClaudeAssistantJSON("hi there", testkit.TimeEarlyS1),
	)
	testkit.WriteSourceFile(t, sourcePath, initial)
	info, err := os.Stat(sourcePath)
	require.NoError(t, err)

	appended := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("follow up", testkit.TimeEarlyS5),
		testjsonl.ClaudeAssistantJSON("got it", testkit.TimeLate),
	)
	f, err := os.OpenFile(sourcePath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	currentInfo, err := os.Stat(sourcePath)
	require.NoError(t, err)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "inc",
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:                 source,
			Fingerprint:            parser.SourceFingerprint{Key: sourcePath, Size: currentInfo.Size()},
			SessionID:              "inc",
			Offset:                 info.Size(),
			StartOrdinal:           2,
			StoredEntrypoint:       "sdk-cli",
			StoredUserMessageCount: 1,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.Equal(t, "inc", outcome.SessionID)
	assert.Equal(t, int64(len(appended)), outcome.ConsumedBytes)
	require.Len(t, outcome.Messages, 2)
	assert.Equal(t, 2, outcome.Messages[0].Ordinal)
	assert.Equal(t, parser.RoleUser, outcome.Messages[0].Role)
	assert.Contains(t, outcome.Messages[0].Content, "follow up")
	assert.Equal(t, 3, outcome.Messages[1].Ordinal)
	assert.Equal(t, parser.RoleAssistant, outcome.Messages[1].Role)
	assert.Contains(t, outcome.Messages[1].Content, "got it")
}

func TestClaudeProviderFirstPromptReparseEligibleKinds(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want parser.IncrementalStatus
	}{
		{"", parser.IncrementalNeedsFullParse},
		{parser.SessionKindRoborev, parser.IncrementalApplied},
		{parser.SessionKindNonInteractive, parser.IncrementalApplied},
	} {
		t.Run("kind="+tc.kind, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "first.jsonl")
			initial := `{"type":"agent-setting","entrypoint":"sdk-cli"}` + "\n"
			prompt := `{"type":"user","uuid":"first","turnOrigin":"sdk","message":{"content":"Review the change."}}` + "\n"
			testkit.WriteSourceFile(t, path, initial+prompt)
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "first"})
			require.NoError(t, err)
			require.True(t, found)
			outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
				Source: source, Fingerprint: parser.SourceFingerprint{Key: path, Size: int64(len(initial) + len(prompt))},
				SessionID: "first", Offset: int64(len(initial)), StoredEntrypoint: "sdk-cli", StoredSessionKind: tc.kind,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, status)
			assert.Equal(t, tc.want == parser.IncrementalNeedsFullParse, outcome.ForceReplace)
			if tc.want == parser.IncrementalApplied {
				require.Len(t, outcome.Messages, 1)
				assert.Equal(t, "Review the change.", outcome.Messages[0].Content)
			}
		})
	}
}

// A live sync reads only the new lines, so it can't tell whether every tool
// call has been answered. A tool result turns a "tool call pending" status
// unknown, and so does a prompt cut off mid-write after a bookkeeping record.
// An append with no new conversation message (bookkeeping, or a system row such
// as a compact summary) says nothing and returns no verdict.
func TestClaudeProviderParseIncrementalTerminationStatus(t *testing.T) {
	const (
		prompt      = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Read both files"}}`
		toolCalls   = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}},{"type":"tool_use","id":"toolu_2","name":"Read","input":{}}]}}`
		firstResult = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"}]}}`
		newPrompt   = `{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2024-01-01T10:00:04Z","message":{"role":"user","content":"Never mind, do something else"}}`
		note        = `{"type":"system","uuid":"s1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","subtype":"info","content":"note"}`
		compact     = `{"type":"user","isCompactSummary":true,"uuid":"c1","parentUuid":"a1","timestamp":"2024-01-01T10:00:03Z","message":{"role":"user","content":"Summary of the conversation so far"}}`
		partial     = `{"type":"user","uuid":"u2","parentUuid":"s1","timestamp":"2024-01-01T10:00:03Z","message":{"role":"user","con`
	)
	// Claude Code ends a run it can't continue with a message it writes itself
	// ("<synthetic>"); a real model's stop_sequence doesn't end the turn.
	const syntheticReply = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:02Z","message":{"id":"msg_a1","role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"Not logged in."}]}}`
	unknown := new(parser.TerminationStatus(""))
	for _, tc := range []struct {
		name     string
		initial  string
		lastUUID string
		appended string
		want     *parser.TerminationStatus
	}{
		{"one of two parallel calls answered", prompt + "\n" + toolCalls + "\n", "a1", firstResult + "\n", unknown},
		{"plain prompt after a pending call", prompt + "\n" + toolCalls + "\n", "a1", newPrompt + "\n", unknown},
		{"compact summary keeps the stored status", prompt + "\n" + toolCalls + "\n", "a1", compact + "\n", nil},
		{"bookkeeping record keeps the stored status", prompt + "\n" + toolCalls + "\n", "a1", note + "\n", nil},
		{"half-written prompt after a bookkeeping record", prompt + "\n" + toolCalls + "\n", "a1", note + "\n" + partial, unknown},
		{"synthetic stop_sequence awaits the user", prompt + "\n", "u1", syntheticReply + "\n", new(parser.TerminationAwaitingUser)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "pending.jsonl")
			content := tc.initial
			testkit.WriteSourceFile(t, path, content)
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "pending"})
			require.NoError(t, err)
			require.True(t, found)

			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(tc.appended)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			info, err := os.Stat(path)
			require.NoError(t, err)

			outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
				Source: source, Fingerprint: parser.SourceFingerprint{Key: path, Size: info.Size()},
				SessionID: "pending", Offset: int64(len(content)), StartOrdinal: 1,
				LastEntryUUID: tc.lastUUID, StoredUserMessageCount: 1,
			})
			require.NoError(t, err)
			require.Equal(t, parser.IncrementalApplied, status)
			if tc.want == nil {
				assert.Nil(t, outcome.TerminationStatus)
			} else {
				require.NotNil(t, outcome.TerminationStatus)
				assert.Equal(t, *tc.want, *outcome.TerminationStatus)
			}
		})
	}
}

func TestClaudeProviderParseIncrementalWebSearchResultNeedsFullParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(
		root, "-Users-dev-code-demo", "inc-web-search.jsonl")
	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2026-07-30T10:00:00Z",`+
			`"uuid":"u1","message":{"content":"find something"}}`,
		`{"type":"assistant","timestamp":"2026-07-30T10:00:01Z",`+
			`"uuid":"a1","parentUuid":"u1","message":{"id":"msg_1",`+
			`"model":"claude-sonnet-4-5","content":[{"type":"tool_use",`+
			`"id":"toolu_s1","name":"WebSearch","input":{"query":"q"}}],`+
			`"usage":{"input_tokens":10,"output_tokens":5,`+
			`"server_tool_use":{"web_search_requests":0}}}}`,
	)
	testkit.WriteSourceFile(t, sourcePath, initial)

	appended := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2026-07-30T10:00:04Z",` +
			`"uuid":"u2","parentUuid":"a1","message":{"content":[{"type":` +
			`"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},` +
			`"toolUseResult":{"query":"q","searchCount":1}}`,
	)
	f, err := os.OpenFile(sourcePath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "inc-web-search",
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source: source,
			Fingerprint: parser.SourceFingerprint{
				Key:  sourcePath,
				Size: int64(len(initial) + len(appended)),
			},
			SessionID:     "inc-web-search",
			Offset:        int64(len(initial)),
			StartOrdinal:  2,
			LastEntryUUID: "a1",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace,
		"the stored assistant row must be rewritten with the billed search")
}

// A tool result can split one response, so an appended search can belong to
// a response whose earlier records and searches are already stored. Only a
// full parse sees the response's whole search total.
func TestClaudeProviderParseIncrementalSplitResponseSearchNeedsFullParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(
		root, "-Users-dev-code-demo", "inc-split-search.jsonl")
	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2026-07-30T10:00:00Z",`+
			`"uuid":"u1","message":{"content":"find something"}}`,
		`{"type":"assistant","timestamp":"2026-07-30T10:00:01Z",`+
			`"uuid":"a1","parentUuid":"u1","message":{"id":"msg_1",`+
			`"model":"claude-sonnet-4-5","content":[{"type":"tool_use",`+
			`"id":"toolu_s1","name":"WebSearch","input":{"query":"a"}}],`+
			`"usage":{"input_tokens":10,"output_tokens":5,`+
			`"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","timestamp":"2026-07-30T10:00:04Z",`+
			`"uuid":"u2","parentUuid":"a1","message":{"content":[{"type":`+
			`"tool_result","tool_use_id":"toolu_s1","content":"hits"}]},`+
			`"toolUseResult":{"query":"a","searchCount":2}}`,
	)
	testkit.WriteSourceFile(t, sourcePath, initial)

	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2026-07-30T10:00:05Z",`+
			`"uuid":"a2","parentUuid":"u2","message":{"id":"msg_1",`+
			`"model":"claude-sonnet-4-5","content":[{"type":"tool_use",`+
			`"id":"toolu_s2","name":"WebSearch","input":{"query":"b"}}],`+
			`"usage":{"input_tokens":10,"output_tokens":5,`+
			`"server_tool_use":{"web_search_requests":0}}}}`,
		`{"type":"user","timestamp":"2026-07-30T10:00:08Z",`+
			`"uuid":"u3","parentUuid":"a2","message":{"content":[{"type":`+
			`"tool_result","tool_use_id":"toolu_s2","content":"hits"}]},`+
			`"toolUseResult":{"query":"b","searchCount":3}}`,
	)
	f, err := os.OpenFile(sourcePath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "inc-split-search",
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source: source,
			Fingerprint: parser.SourceFingerprint{
				Key:  sourcePath,
				Size: int64(len(initial) + len(appended)),
			},
			SessionID:     "inc-split-search",
			Offset:        int64(len(initial)),
			StartOrdinal:  3,
			LastEntryUUID: "u2",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
}

func TestClaudeProviderParseIncrementalPreservesLinkWithoutMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-dev-code-demo", "inc-link-only.jsonl")
	initial := testkit.ClaudeTranscript("hello world")
	testkit.WriteSourceFile(t, sourcePath, initial)

	appended := `{"type":"user","isMeta":true,"timestamp":"2024-01-01T10:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_link_only","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"linkonly"}}` + "\n"
	f, err := os.OpenFile(sourcePath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "inc-link-only",
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source: source,
			Fingerprint: parser.SourceFingerprint{
				Key:  sourcePath,
				Size: int64(len(initial) + len(appended)),
			},
			SessionID:    "inc-link-only",
			Offset:       int64(len(initial)),
			StartOrdinal: 2,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.Empty(t, outcome.Messages)
	assert.Equal(t, int64(len(appended)), outcome.ConsumedBytes)
	assert.Equal(t, []parser.ClaudeSubagentLink{{
		ToolUseID:         "toolu_link_only",
		SubagentSessionID: "agent-linkonly",
	}}, outcome.SubagentLinks)
}

func TestClaudeProviderParseIncrementalTruncatedNeedsFullParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-dev-code-demo", "truncated.jsonl")
	initial := testkit.ClaudeTranscript("hello world")
	testkit.WriteSourceFile(t, sourcePath, initial)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "truncated",
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:      source,
			Fingerprint: parser.SourceFingerprint{Key: sourcePath, Size: int64(len(initial) / 2)},
			SessionID:   "truncated",
			Offset:      int64(len(initial)),
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
}

func TestClaudeProviderParseIncrementalEmptyTruncationNeedsFullParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-Users-dev-code-demo", "empty-truncated.jsonl")
	initial := testkit.ClaudeTranscript("hello world")
	testkit.WriteSourceFile(t, sourcePath, initial)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "empty-truncated",
	})
	require.NoError(t, err)
	require.True(t, ok)

	outcome, status, err := provider.ParseIncremental(
		t.Context(),
		parser.IncrementalRequest{
			Source:      source,
			Fingerprint: parser.SourceFingerprint{Key: sourcePath, Size: 0},
			SessionID:   "empty-truncated",
			Offset:      int64(len(initial)),
		},
	)
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)
}

func TestClaudeSubagentMetaTitle(t *testing.T) {
	tests := []struct {
		name      string
		relPath   string
		jsonl     string
		metaJSON  string
		wantTitle string
	}{
		{
			name:      "subagent reads description from sibling meta.json",
			relPath:   filepath.Join("proj", "parent-1", "subagents", "agent-a1.jsonl"),
			jsonl:     testkit.ClaudeTranscript("audit auth handler"),
			metaJSON:  `{"agentType":"general-purpose","description":"  Audit auth handler: token checks  ","finished":true}`,
			wantTitle: "Audit auth handler: token checks",
		},
		{
			name:      "multiline and control characters in meta.json description normalize to one line",
			relPath:   filepath.Join("proj", "parent-1", "subagents", "agent-norm.jsonl"),
			jsonl:     testkit.ClaudeTranscript("work"),
			metaJSON:  `{"description":"  Audit\n\tauth\u0000  handler\r\nchecks  "}`,
			wantTitle: "Audit auth handler checks",
		},
		{
			name:      "long meta.json description truncates at rune limit",
			relPath:   filepath.Join("proj", "parent-1", "subagents", "agent-long.jsonl"),
			jsonl:     testkit.ClaudeTranscript("work"),
			metaJSON:  `{"description":"` + strings.Repeat("a", 240) + `"}`,
			wantTitle: strings.Repeat("a", 200) + "...",
		},
		{
			name:      "nested workflow subagent reads sibling meta.json",
			relPath:   filepath.Join("proj", "parent-1", "subagents", "workflows", "wf-1", "agent-w1.jsonl"),
			jsonl:     testkit.ClaudeTranscript("workflow step"),
			metaJSON:  `{"description":"Workflow review step"}`,
			wantTitle: "Workflow review step",
		},
		{
			name:    "transcript custom-title takes precedence over meta.json",
			relPath: filepath.Join("proj", "parent-1", "subagents", "agent-a2.jsonl"),
			jsonl: testjsonl.JoinJSONL(
				testjsonl.ClaudeUserJSON("work", testkit.TimeEarly),
				testjsonl.ClaudeAssistantJSON("done", testkit.TimeEarlyS1),
				`{"type":"custom-title","customTitle":"Renamed subagent"}`,
			),
			metaJSON:  `{"description":"Meta fallback"}`,
			wantTitle: "Renamed subagent",
		},
		{
			name:    "transcript ai-title takes precedence over meta.json",
			relPath: filepath.Join("proj", "parent-1", "subagents", "agent-a3.jsonl"),
			jsonl: testjsonl.JoinJSONL(
				testjsonl.ClaudeUserJSON("work", testkit.TimeEarly),
				testjsonl.ClaudeAssistantJSON("done", testkit.TimeEarlyS1),
				`{"type":"ai-title","aiTitle":"Generated title"}`,
			),
			metaJSON:  `{"description":"Meta fallback"}`,
			wantTitle: "Generated title",
		},
		{
			name:      "malformed meta.json leaves SessionName empty without error",
			relPath:   filepath.Join("proj", "parent-1", "subagents", "agent-a4.jsonl"),
			jsonl:     testkit.ClaudeTranscript("work"),
			metaJSON:  `{not valid json`,
			wantTitle: "",
		},
		{
			name:      "non-string description leaves SessionName empty",
			relPath:   filepath.Join("proj", "parent-1", "subagents", "agent-a5.jsonl"),
			jsonl:     testkit.ClaudeTranscript("work"),
			metaJSON:  `{"description":123}`,
			wantTitle: "",
		},
		{
			name:      "top-level session ignores sibling meta.json",
			relPath:   filepath.Join("proj", "session-root.jsonl"),
			jsonl:     testkit.ClaudeTranscript("root prompt"),
			metaJSON:  `{"description":"Should be ignored"}`,
			wantTitle: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			jsonlPath := filepath.Join(root, tc.relPath)
			testkit.WriteSourceFile(t, jsonlPath, tc.jsonl)
			if tc.metaJSON != "" {
				metaPath := strings.TrimSuffix(jsonlPath, ".jsonl") + ".meta.json"
				testkit.WriteSourceFile(t, metaPath, tc.metaJSON)
			}
			provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
				Roots:   []string{root},
				Machine: "devbox",
			})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "devbox"})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, tc.wantTitle, outcome.Results[0].Result.Session.SessionName)
		})
	}
}

func TestClaudeSubagentMetaChangedPathCaptureAndStatHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	subPath := filepath.Join(root, "-Users-dev-proj", "parent-1", "subagents", "agent-a1.jsonl")
	metaPath := strings.TrimSuffix(subPath, ".jsonl") + ".meta.json"
	topPath := filepath.Join(root, "-Users-dev-proj", "parent-1.jsonl")
	testkit.WriteSourceFile(t, topPath, testkit.ClaudeTranscript("root"))
	testkit.WriteSourceFile(t, subPath, testkit.ClaudeTranscript("subagent"))

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	hasher, ok := provider.(parser.MultiFileStatHasher)
	require.True(t, ok)

	topDigestBefore := hasher.ComputeMultiFileStatHash(topPath)
	subDigestBefore := hasher.ComputeMultiFileStatHash(subPath)
	require.NotZero(t, subDigestBefore)

	testkit.WriteSourceFile(t, metaPath, `{"description":"Review query plan"}`)

	subDigestAfter := hasher.ComputeMultiFileStatHash(subPath)
	assert.NotEqual(t, subDigestBefore, subDigestAfter, "writing sibling .meta.json must change subagent stat digest")
	assert.Equal(t, topDigestBefore, hasher.ComputeMultiFileStatHash(topPath), "top-level stat digest must stay unchanged")

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: metaPath, EventKind: "write", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, subPath, changed[0].DisplayPath)

	rawChanged, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{
		Path: metaPath, EventKind: "write", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, rawChanged, 1)
	assert.Equal(t, subPath, rawChanged[0].DisplayPath)

	captureProvider, ok := provider.(parser.RawCaptureProvider)
	require.True(t, ok)
	plan, err := captureProvider.PlanRawCapture(t.Context(), changed[0])
	require.NoError(t, err)
	var capturedPaths []string
	for _, entry := range plan.Entries {
		capturedPaths = append(capturedPaths, entry.LocalPath)
	}
	assert.Contains(t, capturedPaths, subPath)
	assert.Contains(t, capturedPaths, metaPath)
}

func TestClaudeSubagentContinuationKeepsTranscriptAITitleOverLaterMeta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	firstPath := filepath.Join(root, "-Users-dev-proj", "parent-1", "subagents", "agent-c1.jsonl")
	secondPath := filepath.Join(root, "-Users-dev-proj", "parent-2", "subagents", "agent-c1.jsonl")

	firstBody := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first step", "2026-06-16T10:00:00Z"),
		testjsonl.ClaudeAssistantJSON("done 1", "2026-06-16T10:00:05Z"),
		`{"type":"ai-title","aiTitle":"Transcript AI title"}`,
	)
	secondBody := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("second step", "2026-06-16T10:05:00Z"),
		testjsonl.ClaudeAssistantJSON("done 2", "2026-06-16T10:05:05Z"),
	)
	testkit.WriteSourceFile(t, firstPath, firstBody)
	testkit.WriteSourceFile(t, secondPath, secondBody)
	testkit.WriteSourceFile(t, strings.TrimSuffix(secondPath, ".jsonl")+".meta.json", `{"description":"Later continuation meta"}`)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, sources)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0], Machine: "devbox"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "Transcript AI title", outcome.Results[0].Result.Session.SessionName)
}

func TestClaudeSubagentIncrementalAITitleSupersedesMetaTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	subPath := filepath.Join(root, "-Users-dev-proj", "parent-1", "subagents", "agent-ai1.jsonl")
	metaPath := strings.TrimSuffix(subPath, ".jsonl") + ".meta.json"
	initial := testkit.ClaudeTranscript("initial prompt")
	testkit.WriteSourceFile(t, subPath, initial)
	testkit.WriteSourceFile(t, metaPath, `{"description":"Sidecar title"}`)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}, Machine: "devbox"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	// Append an ai-title record after initial ingestion.
	appended := initial + "\n" + `{"type":"ai-title","aiTitle":"Generated AI title"}` + "\n"
	testkit.WriteSourceFile(t, subPath, appended)

	storedMeta := "Sidecar title"
	outcome, status, err := provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
		Source:            sources[0],
		Fingerprint:       parser.SourceFingerprint{Key: subPath, Size: int64(len(appended))},
		SessionID:         "agent-ai1",
		Offset:            int64(len(initial)),
		StartOrdinal:      2,
		StoredSessionName: &storedMeta,
	})
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalNeedsFullParse, status)
	assert.True(t, outcome.ForceReplace)

	// Once the generated title is stored, repeating the same ai-title stays incremental.
	storedAI := "Generated AI title"
	outcome, status, err = provider.ParseIncremental(t.Context(), parser.IncrementalRequest{
		Source:            sources[0],
		Fingerprint:       parser.SourceFingerprint{Key: subPath, Size: int64(len(appended))},
		SessionID:         "agent-ai1",
		Offset:            int64(len(initial)),
		StartOrdinal:      2,
		StoredSessionName: &storedAI,
	})
	require.NoError(t, err)
	assert.Equal(t, parser.IncrementalApplied, status)
	assert.False(t, outcome.ForceReplace)
}

func TestClaudeSubagentIndexResolvesContinuationSiblings(t *testing.T) {
	t.Run("discovery populates pass-scoped index without re-scanning disk", func(t *testing.T) {
		root := t.TempDir()
		p1 := filepath.Join(root, "proj", "parent-1", "subagents", "agent-a1.jsonl")
		p2 := filepath.Join(root, "proj", "parent-2", "subagents", "workflows", "wf", "agent-a1.jsonl")
		sameParent := filepath.Join(root, "proj", "parent-1", "subagents", "workflows", "wf", "agent-a1.jsonl")
		otherAgent := filepath.Join(root, "proj", "parent-2", "subagents", "agent-other.jsonl")
		for _, path := range []string{p1, p2, sameParent, otherAgent} {
			testkit.WriteSourceFile(t, path, testkit.ClaudeTranscript("msg"))
		}

		ctx := WithClaudeSubagentIndex(t.Context(), NewLazyClaudeSubagentIndex())
		provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		_, err := provider.Discover(ctx)
		require.NoError(t, err)

		// A sibling created after discovery is not seen in the same pass,
		// proving lookups reuse the discovery scan without re-walking disk.
		lateSibling := filepath.Join(root, "proj", "parent-3", "subagents", "agent-a1.jsonl")
		testkit.WriteSourceFile(t, lateSibling, testkit.ClaudeTranscript("late"))

		got, err := ClaudeSubagentMetaPaths(ctx, p1)
		require.NoError(t, err)
		assert.Equal(t, []string{
			strings.TrimSuffix(p1, ".jsonl") + ".meta.json",
			strings.TrimSuffix(p2, ".jsonl") + ".meta.json",
		}, got)

		gotOther, err := ClaudeSubagentMetaPaths(ctx, otherAgent)
		require.NoError(t, err)
		assert.Equal(t, []string{
			strings.TrimSuffix(otherAgent, ".jsonl") + ".meta.json",
		}, gotOther)
	})

	t.Run("discovery records unlistable sibling subagents error in shared index", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0111 permission error requires non-root unix")
		}
		root := t.TempDir()
		p1 := filepath.Join(root, "proj", "parent-1", "subagents", "agent-a1.jsonl")
		p2 := filepath.Join(root, "proj", "parent-2", "subagents", "agent-a1.jsonl")
		testkit.WriteSourceFile(t, p1, testkit.ClaudeTranscript("first"))
		testkit.WriteSourceFile(t, p2, testkit.ClaudeTranscript("second"))

		p2SubagentsDir := filepath.Dir(p2)
		require.NoError(t, os.Chmod(p2SubagentsDir, 0o111))
		t.Cleanup(func() { _ = os.Chmod(p2SubagentsDir, 0o700) })

		ctx := WithClaudeSubagentIndex(t.Context(), NewLazyClaudeSubagentIndex())
		provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		discovered, err := provider.Discover(ctx)
		require.NoError(t, err)
		require.Len(t, discovered, 1)
		assert.Equal(t, p1, discovered[0].DisplayPath)

		_, err = ClaudeSubagentMetaPaths(ctx, p1)
		require.Error(t, err)
		assert.Zero(t, ClaudeSubagentMetaStatHash(ctx, p1))
		assert.Zero(t, ClaudeMultiFileStatHash(ctx, p1))
	})

	t.Run("lazy index scans on demand and resolves on-disk siblings", func(t *testing.T) {
		root := t.TempDir()
		p1 := filepath.Join(root, "proj", "parent-1", "subagents", "agent-a1.jsonl")
		p2 := filepath.Join(root, "proj", "parent-2", "subagents", "agent-a1.jsonl")
		testkit.WriteSourceFile(t, p1, testkit.ClaudeTranscript("first"))
		testkit.WriteSourceFile(t, p2, testkit.ClaudeTranscript("second"))

		ctx := WithClaudeSubagentIndex(t.Context(), NewLazyClaudeSubagentIndex())
		got, err := ClaudeSubagentMetaPaths(ctx, p1)
		require.NoError(t, err)
		assert.Equal(t, []string{
			strings.TrimSuffix(p1, ".jsonl") + ".meta.json",
			strings.TrimSuffix(p2, ".jsonl") + ".meta.json",
		}, got)
	})

	t.Run("lazy index ignores unreadable subtree under current parent but reports other parents", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 permission error requires non-root unix")
		}
		root := t.TempDir()
		p1 := filepath.Join(root, "proj", "parent-1", "subagents", "agent-a1.jsonl")
		p2 := filepath.Join(root, "proj", "parent-2", "subagents", "agent-a1.jsonl")
		testkit.WriteSourceFile(t, p1, testkit.ClaudeTranscript("first"))
		testkit.WriteSourceFile(t, p2, testkit.ClaudeTranscript("second"))
		unreadable := filepath.Join(root, "proj", "parent-1", "subagents", "aaa-unreadable")
		require.NoError(t, os.MkdirAll(unreadable, 0o700))
		require.NoError(t, os.Chmod(unreadable, 0o000))
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })

		idx := NewLazyClaudeSubagentIndex()
		siblingsForP1, err := idx.siblingTranscripts(p1)
		require.NoError(t, err)
		assert.Equal(t, []string{p2}, siblingsForP1)

		_, err = idx.siblingTranscripts(p2)
		require.Error(t, err)
	})
}

func TestClaudeParseSourceSizeIncludesToolResultsSidecars(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "proj")
	sessionPath := filepath.Join(project, "parent-1.jsonl")
	sessionContent := testkit.ClaudeTranscript("parent")
	testkit.WriteSourceFile(t, sessionPath, sessionContent)

	smallSidecar := filepath.Join(project, "parent-1", "tool-results", "small.txt")
	smallPayload := strings.Repeat("x", 4096)
	testkit.WriteSourceFile(t, smallSidecar, smallPayload)

	oversizedSidecar := filepath.Join(project, "parent-1", "tool-results", "oversized.txt")
	testkit.WriteSourceFile(t, oversizedSidecar, "head")
	require.NoError(t, os.Truncate(oversizedSidecar, parser.MaxPersistedToolResultSize+8192))

	sub1 := filepath.Join(project, "parent-1", "subagents", "agent-a1.jsonl")
	sub2 := filepath.Join(project, "parent-2", "subagents", "agent-a1.jsonl")
	sub1Content := testkit.ClaudeTranscript("sub1")
	sub2Content := testkit.ClaudeTranscript("sub2")
	testkit.WriteSourceFile(t, sub1, sub1Content)
	testkit.WriteSourceFile(t, sub2, sub2Content)

	subOwnSidecar := filepath.Join(project, "parent-1", "subagents", "agent-a1", "tool-results", "sub.txt")
	subOwnPayload := strings.Repeat("y", 2048)
	testkit.WriteSourceFile(t, subOwnSidecar, subOwnPayload)

	parent2Sidecar := filepath.Join(project, "parent-2", "tool-results", "p2.txt")
	parent2Payload := strings.Repeat("z", 1024)
	testkit.WriteSourceFile(t, parent2Sidecar, parent2Payload)

	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sizer := provider.(parser.ParseSourceSizer)

	parentRef, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: sessionPath})
	require.NoError(t, err)
	require.True(t, found)
	gotParent, err := sizer.ParseSourceSize(t.Context(), parentRef)
	require.NoError(t, err)
	wantParent := int64(len(sessionContent)) + int64(len(smallPayload)) + int64(parser.MaxPersistedToolResultSize)
	assert.Equal(t, wantParent, gotParent)

	subRef, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: sub1})
	require.NoError(t, err)
	require.True(t, found)
	gotSub, err := sizer.ParseSourceSize(t.Context(), subRef)
	require.NoError(t, err)
	wantSub := int64(len(sub1Content)+len(sub2Content)) +
		int64(len(smallPayload)) + int64(parser.MaxPersistedToolResultSize) +
		int64(len(subOwnPayload)) + int64(len(parent2Payload))
	assert.Equal(t, wantSub, gotSub)
}

func TestClaudeParseClonesMetadataSubstringsFromLargeLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "proj", "session-clone.jsonl")
	bigPayload := strings.Repeat("tool output line 0123456789\n", 20000)
	inline := testkit.MustJSONString(t, bigPayload)
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","uuid":"u-root","promptSource":"cli","cwd":"/tmp/p","message":{"role":"user","content":"run"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a-1","parentUuid":"u-root","effort":"high","requestId":"req-1","message":{"id":"msg-1","role":"assistant","model":"claude-sonnet-4","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat big.txt"}}]}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u-result","parentUuid":"a-1","promptSource":"tool","message":{"role":"user","content":[{"type":"text","text":"checked"},{"type":"tool_result","tool_use_id":"toolu_1","content":` + inline + `,"is_error":false}]}}`,
	}, "\n") + "\n"
	testkit.WriteSourceFile(t, sessionPath, content)

	results, err := parseClaudeSession(sessionPath, "proj", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 3)

	resMsg := results[0].Messages[2]
	require.Len(t, resMsg.ToolResults, 1)
	raw := resMsg.ToolResults[0].ContentRaw
	require.Greater(t, len(raw), 500_000)

	rawStart := uintptr(unsafe.Pointer(unsafe.StringData(raw)))
	// The raw output is a substring of the compact JSON line retained by
	// the parser. Locate that line's exact bounds using the output's offset.
	// Padding the output range can include unrelated neighboring allocations.
	line := compactClaudeEntry([]byte(strings.Split(content, "\n")[2]))
	rawOffset := strings.Index(line, raw)
	require.GreaterOrEqual(t, rawOffset, 0)
	lineStart := rawStart - uintptr(rawOffset)
	lineEnd := lineStart + uintptr(len(line))

	assertNotPinnedToRaw := func(name, s string) {
		t.Helper()
		require.NotEmpty(t, s, name)
		ptr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		pinsLine := ptr >= lineStart && ptr < lineEnd
		assert.False(t, pinsLine, "%s must be cloned so it does not pin the large tool_result line", name)
	}

	assertNotPinnedToRaw("SourceUUID", resMsg.SourceUUID)
	assertNotPinnedToRaw("SourceParentUUID", resMsg.SourceParentUUID)
	assertNotPinnedToRaw("PromptSource", resMsg.PromptSource)
	assertNotPinnedToRaw("Content", resMsg.Content)
	assertNotPinnedToRaw("ToolUseID", resMsg.ToolResults[0].ToolUseID)
	assert.Equal(t, "u-result", resMsg.SourceUUID)
	assert.Equal(t, "a-1", resMsg.SourceParentUUID)
	assert.Equal(t, "tool", resMsg.PromptSource)
	assert.Equal(t, "checked", resMsg.Content)
	assert.Equal(t, "toolu_1", resMsg.ToolResults[0].ToolUseID)
	assert.Equal(t, bigPayload, parser.DecodeContent(raw))
}

// The resolved line must be the bytes json.Marshal with json.Deterministic
// produces for it: sorted keys and minimal JSON for values it passes through.
// A block whose saved output was read keeps its placeholder and names the
// output by index.
func TestResolveClaudePersistedToolResultsOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "proj", "s.jsonl")
	found := filepath.Join(dir, "proj", "s", "tool-results", "found.txt")
	copied := filepath.Join(dir, "proj", "s", "tool-results", "copied.txt")
	empty := filepath.Join(dir, "proj", "s", "tool-results", "empty.txt")
	missing := filepath.Join(dir, "proj", "s", "tool-results", "missing.txt")
	const output = "line1\n\"quoted\"\t\x1b[0m \u00e9 \U0001F600 \\ end"
	testkit.WriteSourceFile(t, found, output)
	testkit.WriteSourceFile(t, copied, output)
	testkit.WriteSourceFile(t, empty, "")

	stub := func(path string) string {
		return testkit.MustJSONString(t, "<persisted-output>\nFull output saved to: "+path+"\n</persisted-output>")
	}
	line := `{"z" : 1, "type":"user", "k\"q":true, "k#":null, "message" : {"role":"user", "content":[ ` +
		`{"type":"text", "text":"a\/bA"}, ` +
		`{"type":"tool_result","tool_use_id":"t1","content":` + stub(found) + `}, ` +
		`{"type":"tool_result","tool_use_id":"t2","content":` + stub(missing) + `}, ` +
		`{"type":"tool_result","tool_use_id":"t3","content":[ {"type":"text","text":"inline"} ]}, ` +
		`{"type":"tool_result","tool_use_id":"t4","content":` + stub(empty) + `}, ` +
		`{"type":"tool_result","tool_use_id":"t5","content":` + stub(copied) + `} ]}}`

	outputs := newClaudeSavedOutputs()
	got, err := resolveClaudePersistedToolResultsContext(t.Context(), sessionPath, line, nil, outputs)
	require.NoError(t, err)

	key := testkit.MustJSONString(t, outputs.key)
	want := `{"k\"q":true,"k#":null,"message":{"content":[` +
		`{"type":"text","text":"a/bA"},` +
		`{` + key + `:0,"content":` + stub(found) + `,"tool_use_id":"t1","type":"tool_result"},` +
		`{"_persistedOutputUnresolved":true,"content":` + stub(missing) + `,"tool_use_id":"t2","type":"tool_result"},` +
		`{"type":"tool_result","tool_use_id":"t3","content":[{"type":"text","text":"inline"}]},` +
		`{` + key + `:1,"content":` + stub(empty) + `,"tool_use_id":"t4","type":"tool_result"},` +
		// Equal outputs share an index, so equal blocks stay equal.
		`{` + key + `:0,"content":` + stub(copied) + `,"tool_use_id":"t5","type":"tool_result"}` +
		`],"role":"user"},"type":"user","z":1}`
	require.Equal(t, want, got)

	var results []parser.ParsedToolResult
	gjson.Get(got, "message.content").ForEach(func(_, block gjson.Result) bool {
		if result, ok := outputs.toolResult(block); ok {
			results = append(results, result)
		}
		return true
	})
	assert.Equal(t, []parser.ParsedToolResult{
		{ToolUseID: "t1", Source: "tool_result", ContentLength: len(output), ContentText: output},
		{
			ToolUseID: "t2", Source: "tool_result", ContentLength: len(gjson.Parse(stub(missing)).Str),
			ContentRaw: stub(missing), PersistedOutputUnresolved: true,
		},
		{ToolUseID: "t3", Source: "tool_result", ContentLength: len("inline"), ContentRaw: `[{"type":"text","text":"inline"}]`},
		{ToolUseID: "t4", Source: "tool_result", ContentRaw: `""`},
		{ToolUseID: "t5", Source: "tool_result", ContentLength: len(output), ContentText: output},
	}, results)
}

func TestResolveClaudePersistedToolResultsKeepsLineWhenOutputIsNotUTF8(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "proj", "s.jsonl")
	textPath := filepath.Join(dir, "proj", "s", "tool-results", "text.txt")
	binaryPath := filepath.Join(dir, "proj", "s", "tool-results", "binary.bin")
	testkit.WriteSourceFile(t, textPath, "text output")
	testkit.WriteSourceFile(t, binaryPath, "binary \xff\xfe output")
	stub := func(path string) string {
		return testkit.MustJSONString(t, "<persisted-output>\nFull output saved to: "+path+"\n</persisted-output>")
	}
	line := `{"type":"user","message":{"content":[` +
		`{"type":"tool_result","tool_use_id":"t1","content":` + stub(textPath) + `},` +
		`{"type":"tool_result","tool_use_id":"t2","content":` + stub(binaryPath) + `}]}}`

	outputs := newClaudeSavedOutputs()
	got, err := resolveClaudePersistedToolResultsContext(t.Context(), sessionPath, line, nil, outputs)
	require.NoError(t, err)
	assert.Equal(t, line, got)
	// The text output read before the failure is not kept for a line that
	// does not name it, and reading it again starts from a clean table.
	assert.Empty(t, outputs.texts)
	outputs.add("text output")
	assert.Equal(t, []string{"text output"}, outputs.texts)
}

// A transcript can hold a block that an earlier parse rewrote, byte for byte.
// The key that named the earlier parse's output names nothing in a later
// parse, so the block keeps its own content.
func TestParseClaudeSessionIgnoresAnEarlierParsesOutputKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "proj", "s.jsonl")
	sidecarPath := filepath.Join(dir, "proj", "s", "tool-results", "saved.txt")
	testkit.WriteSourceFile(t, sidecarPath, "saved output")
	const placeholder = "<persisted-output>\npreview\n</persisted-output>"
	resolved := `{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u-1","parentUuid":"a-1",` +
		`"toolUseResult":{"persistedOutputPath":` + testkit.MustJSONString(t, sidecarPath) + `},"message":{"role":"user","content":[` +
		`{"type":"tool_result","tool_use_id":"toolu_saved","content":` + testkit.MustJSONString(t, placeholder) + `}]}}`
	earlier, err := resolveClaudePersistedToolResultsContext(
		t.Context(), sessionPath, resolved, nil, newClaudeSavedOutputs(),
	)
	require.NoError(t, err)
	rewrittenBlock := gjson.Get(earlier, "message.content.0").Raw
	require.Contains(t, rewrittenBlock, persistedOutputIndexKeyPrefix)
	testkit.WriteSourceFile(t, sessionPath, strings.Join([]string{
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","uuid":"u-0","cwd":"/tmp/p","message":{"role":"user","content":"run"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a-1","parentUuid":"u-0","message":{"id":"msg-1","role":"assistant","model":"claude-sonnet-4","content":[` +
			`{"type":"tool_use","id":"toolu_saved","name":"Bash","input":{"command":"a"}}]}}`,
		resolved,
		`{"type":"user","timestamp":"2026-01-01T00:00:03Z","uuid":"u-2","parentUuid":"u-1","message":{"role":"user","content":[` +
			rewrittenBlock + `]}}`,
	}, "\n")+"\n")

	results, err := parseClaudeSession(sessionPath, "proj", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	var got []string
	for _, message := range results[0].Messages {
		for _, result := range message.ToolResults {
			got = append(got, result.DecodedContent())
		}
	}
	assert.Equal(t, []string{"saved output", placeholder}, got)
}

func setupClaudeLargeToolResultFixture(tb testing.TB, repeats int) (parser.Provider, parser.SourceRef, string, string) {
	tb.Helper()
	root := tb.TempDir()
	path := filepath.Join(root, "proj", "large.jsonl")
	payload := strings.Repeat("line of tool output with \"quotes\"\n", repeats)
	raw := testkit.MustJSONString(tb, payload)
	lines := []string{
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","uuid":"u-0","cwd":"/tmp/p","message":{"role":"user","content":"run"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a-1","parentUuid":"u-0","message":{"id":"msg-1","role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat log"}}]}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u-1","parentUuid":"a-1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + raw + `}]}}`,
	}
	testkit.WriteSourceFile(tb, path, strings.Join(lines, "\n")+"\n")
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(tb, ok)
	sources, err := provider.Discover(tb.Context())
	require.NoError(tb, err)
	require.Len(tb, sources, 1)
	return provider, sources[0], payload, raw
}

func TestClaudeProviderParseLargeToolResultLine(t *testing.T) {
	t.Parallel()
	provider, source, payload, raw := setupClaudeLargeToolResultFixture(t, 64)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	messages := outcome.Results[0].Result.Messages
	require.Len(t, messages, 3)
	require.Len(t, messages[2].ToolResults, 1)
	assert.Equal(t, raw, messages[2].ToolResults[0].ContentRaw)
	assert.Equal(t, len(payload), messages[2].ToolResults[0].ContentLength)
}

func BenchmarkClaudeProviderParseLargeToolResultLine(b *testing.B) {
	provider, source, payload, raw := setupClaudeLargeToolResultFixture(b, 110_000) // ~3.7 MiB
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		outcome, err := provider.Parse(b.Context(), parser.ParseRequest{Source: source})
		require.NoError(b, err)
		require.Len(b, outcome.Results, 1)
		messages := outcome.Results[0].Result.Messages
		require.Len(b, messages, 3)
		require.Len(b, messages[2].ToolResults, 1)
		require.Equal(b, len(payload), messages[2].ToolResults[0].ContentLength)
	}
}

func setupClaudeSavedToolResultFixture(tb testing.TB, repeats int) (parser.Provider, parser.SourceRef, string) {
	tb.Helper()
	root := tb.TempDir()
	path := filepath.Join(root, "proj", "saved.jsonl")
	sidecarPath := filepath.Join(root, "proj", "saved", "tool-results", "big.txt")
	payload := strings.Repeat("line of tool output with \"quotes\"\n", repeats)
	testkit.WriteSourceFile(tb, sidecarPath, payload)
	placeholder := testkit.MustJSONString(tb, "<persisted-output>\nFull output saved to: "+sidecarPath+"\n</persisted-output>")
	lines := []string{
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","uuid":"u-0","cwd":"/tmp/p","gitBranch":"main","message":{"role":"user","content":"run"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","uuid":"a-1","parentUuid":"u-0","message":{"id":"msg-1","role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat log"}}]}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:02Z","uuid":"u-1","parentUuid":"a-1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + placeholder + `}]}}`,
	}
	testkit.WriteSourceFile(tb, path, strings.Join(lines, "\n")+"\n")
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(tb, ok)
	sources, err := provider.Discover(tb.Context())
	require.NoError(tb, err)
	require.Len(tb, sources, 1)
	return provider, sources[0], payload
}

func TestClaudeProviderParseSavedToolResult(t *testing.T) {
	t.Parallel()
	provider, source, payload := setupClaudeSavedToolResultFixture(t, 64)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	messages := outcome.Results[0].Result.Messages
	require.Len(t, messages, 3)
	require.Len(t, messages[2].ToolResults, 1)
	assert.Equal(t, payload, messages[2].ToolResults[0].DecodedContent())
	assert.Equal(t, len(payload), messages[2].ToolResults[0].ContentLength)
}

func BenchmarkClaudeProviderParseSavedToolResult(b *testing.B) {
	provider, source, payload := setupClaudeSavedToolResultFixture(b, 120_000) // ~4 MiB
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		outcome, err := provider.Parse(b.Context(), parser.ParseRequest{Source: source})
		require.NoError(b, err)
		require.Len(b, outcome.Results, 1)
		messages := outcome.Results[0].Result.Messages
		require.Len(b, messages, 3)
		require.Len(b, messages[2].ToolResults, 1)
		require.Equal(b, len(payload), messages[2].ToolResults[0].ContentLength)
	}
}
