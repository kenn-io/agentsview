package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestOMOProviderKeepsPiLineageAndOMOIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "session-omo.jsonl")
	testkit.WriteSourceFile(t, sourcePath, strings.Join([]string{
		`{"type":"session","version":3,"id":"session-omo","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/pi-project"}`,
		`{"type":"message","id":"msg-1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Inspect the source."}]}}`,
		`{"type":"message","id":"msg-2","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Looks ready."},{"type":"toolCall","id":"t1","name":"bash","arguments":{"command":"ls"}}],"model":"claude-opus-4-5"}}`,
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentOMO, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentOMO, discovered[0].Provider)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: discovered[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "omo:session-omo", sess.ID)
	assert.Equal(t, parser.AgentOMO, sess.Agent)
	assert.NotEqual(t, parser.AgentPi, sess.Agent)
	assert.Empty(t, sess.Entrypoint)
	assert.Equal(t, "pi_project", sess.Project)
	assert.Equal(t, sourcePath, sess.File.Path)
	require.NotEmpty(t, outcome.Results[0].Result.Messages)
	foundTool := false
	for _, msg := range outcome.Results[0].Result.Messages {
		for _, call := range msg.ToolCalls {
			if call.ToolName == "bash" {
				foundTool = true
			}
		}
	}
	assert.True(t, foundTool)
}

func TestDirectAPIProviderParsesUsageOnlySessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "tools", "run-1.jsonl")
	testkit.WriteSourceFile(t, sourcePath, strings.Join([]string{
		`{"type":"session","version":3,"id":"run-1","timestamp":"2026-01-01T10:00:00Z","cwd":"/work/example-project"}`,
		`{"type":"session_info","id":"aaaaaaaa","parentId":null,"timestamp":"2026-01-01T10:00:00Z","name":"example intake"}`,
		`{"type":"message","id":"bbbbbbbb","parentId":"aaaaaaaa","timestamp":"2026-01-01T10:00:01Z","message":{"role":"assistant","provider":"example","model":"model-a","content":[],"usage":{"input":800,"output":50,"cacheRead":200,"cacheWrite":0,"totalTokens":1050},"timestamp":1767261601000}}`,
		`{"type":"message","id":"cccccccc","parentId":"bbbbbbbb","timestamp":"2026-01-01T10:00:02Z","message":{"role":"assistant","provider":"example","model":"model-b","content":[],"usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15},"timestamp":1767261602000}}`,
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentDirectAPI, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentDirectAPI, discovered[0].Provider)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: discovered[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	sess := result.Session
	assert.Equal(t, "direct-api:run-1", sess.ID)
	assert.Equal(t, parser.AgentDirectAPI, sess.Agent)
	assert.Equal(t, "example_project", sess.Project)
	assert.Equal(t, "example intake", sess.SessionName)
	assert.Empty(t, sess.ParentSessionID)
	assert.Empty(t, sess.RelationshipType)
	assert.Equal(t, 55, sess.TotalOutputTokens)

	require.Len(t, result.Messages, 2)
	assert.Equal(t, "model-a", result.Messages[0].Model)
	assert.Equal(t, 50, result.Messages[0].OutputTokens)
	assert.Equal(t, "model-b", result.Messages[1].Model)
	assert.Equal(t, 5, result.Messages[1].OutputTokens)
}

func TestOMPProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "session-123.jsonl")
	testkit.WriteSourceFile(t, sourcePath, piProviderFixture("session-123"))

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentOMP, discovered[0].Provider)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~omp:session-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.AgentOMP, found.Provider)
	assert.Equal(t, sourcePath, found.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      discovered[0],
		Fingerprint: parser.SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "omp:session-123", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, parser.AgentOMP, outcome.Results[0].Result.Session.Agent)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.File.Hash)

	require.NoError(t, os.Remove(sourcePath))
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, parser.AgentOMP, changed[0].Provider)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestOMPProviderFindsV1SessionByFilenameID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "v1-session.jsonl")
	testkit.WriteSourceFile(t, sourcePath, strings.Join([]string{
		`{"type":"session","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/v1-project"}`,
		`{"type":"message","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}`,
		"",
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~omp:v1-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: found})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "omp:v1-session", outcome.Results[0].Result.Session.ID)
}

// TestOMPProviderDiscoversTitleSlotSession reproduces issue #959: OMP
// v16.3+ writes a fixed-width title slot line before the session header,
// so discovery must look past it instead of only sniffing the first line.
func TestOMPProviderDiscoversTitleSlotSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "-repos-x", "2026-07-02T09-48-32-328Z_omp-slot.jsonl")
	testkit.WriteSourceFile(t, sourcePath, strings.Join([]string{
		`{"type":"title","v":1,"title":"Fix the widget","source":"auto","updatedAt":"2026-07-02T09:50:00.000Z","pad":"   "}`,
		`{"type":"session","version":3,"id":"omp-slot","timestamp":"2026-07-02T09:48:32.328Z","cwd":"/repos/x"}`,
		`{"type":"message","id":"msg-1","parentId":null,"timestamp":"2026-07-02T09:48:44.939Z","message":{"role":"user","content":[{"type":"text","text":"just response ok"}]}}`,
		"",
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1,
		"OMP session with leading title slot must be discovered")
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "omp:omp-slot", sess.ID)
	assert.Equal(t, "Fix the widget", sess.SessionName)
}

// TestStepCodeProviderSourceMethods covers StepCode's real on-disk shape: a
// project-encoded directory holding timestamp-prefixed transcripts, including
// a spawned subagent child written beside its parent. All must be discovered
// and land under the stepcode: prefix instead of merging into Pi's sessions.
func TestStepCodeProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := "--Users-alice-code-my-project--"
	parentID := "0199e4c2-1111-2222-3333-444455556666"
	parentStem := "2026-09-01T12-00-00-000Z_" + parentID
	sourcePath := filepath.Join(root, project, parentStem+".jsonl")
	testkit.WriteSourceFile(t, sourcePath, strings.Join([]string{
		`{"type":"session","version":3,"id":"` + parentID + `","timestamp":"2026-09-01T12:00:00.000Z","cwd":"/Users/alice/code/my-project"}`,
		`{"type":"message","id":"m1","parentId":null,"timestamp":"2026-09-01T12:00:01.000Z","message":{"role":"user","content":"Inspect the StepCode source."}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-09-01T12:00:02.000Z","message":{"role":"assistant","content":"Looks ready.","model":"step-5-preview","usage":{"input_tokens":10,"output_tokens":5}}}`,
		"",
	}, "\n"))

	// StepCode spawns subagents with --session-id subagent-<uuid>, so the child
	// lands beside its parent with no parentSession header.
	subagentID := "subagent-0199e4c2-7777-8888-9999-000011112222"
	subagentPath := filepath.Join(root, project, "2026-09-01T12-00-10-000Z_"+subagentID+".jsonl")
	testkit.WriteSourceFile(t, subagentPath, strings.Join([]string{
		`{"type":"session","version":3,"id":"` + subagentID + `","timestamp":"2026-09-01T12:00:10.000Z","cwd":"/Users/alice/code/my-project"}`,
		`{"type":"message","id":"s1","parentId":null,"timestamp":"2026-09-01T12:00:11.000Z","message":{"role":"user","content":"Summarize the diff."}}`,
		"",
	}, "\n"))

	// Rejected: the first line's type is not "session".
	testkit.WriteSourceFile(t, filepath.Join(root, project, "notes.jsonl"), `{"type":"message"}`+"\n")

	provider, ok := newTestProvider(parser.AgentStepCode, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.ElementsMatch(t, []string{sourcePath, subagentPath},
		[]string{discovered[0].DisplayPath, discovered[1].DisplayPath})
	for _, source := range discovered {
		assert.Equal(t, parser.AgentStepCode, source.Provider)
	}

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)

	// Timestamp-prefixed filenames defeat a filename lookup, so this resolves
	// through the session-header scan.
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~stepcode:" + parentID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parser.AgentStepCode, found.Provider)
	assert.Equal(t, sourcePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "stepcode:" + subagentID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, subagentPath, found.DisplayPath)

	parentSource := discovered[0]
	if parentSource.DisplayPath != sourcePath {
		parentSource = discovered[1]
	}
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      parentSource,
		Fingerprint: parser.SourceFingerprint{Key: sourcePath, Hash: "abc123"},
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "stepcode:"+parentID, sess.ID)
	assert.Equal(t, parser.AgentStepCode, sess.Agent)
	assert.Equal(t, "abc123", sess.File.Hash)

	// The parent transcript doesn't record the child's ID, so the child stays
	// unlinked but is classified as a subagent to keep it out of session lists.
	assert.Empty(t, sess.RelationshipType)
	childOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: parser.SourceRef{Provider: parser.AgentStepCode, DisplayPath: subagentPath},
	})
	require.NoError(t, err)
	require.Len(t, childOutcome.Results, 1)
	child := childOutcome.Results[0].Result.Session
	assert.Equal(t, "stepcode:"+subagentID, child.ID)
	assert.Empty(t, child.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, child.RelationshipType)
}

func TestPiProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "session-123.jsonl")
	lookupOnlyPath := filepath.Join(root, "encoded-cwd", "lookup-only.jsonl")
	testkit.WriteSourceFile(t, sourcePath, piProviderFixture("session-123"))
	testkit.WriteSourceFile(t, lookupOnlyPath, `{"type":"message"}`+"\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "encoded-cwd", "notes.txt"), "{}\n")
	rootPath := filepath.Join(root, "root-session.jsonl")
	testkit.WriteSourceFile(t, rootPath, piProviderFixture("root-session"))
	deepPath := filepath.Join(root, "encoded-cwd", "nested", "deep.jsonl")
	testkit.WriteSourceFile(t, deepPath, piProviderFixture("deep"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)
	assert.ElementsMatch(t, []string{sourcePath, rootPath, deepPath},
		[]string{discovered[0].DisplayPath, discovered[1].DisplayPath, discovered[2].DisplayPath})

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl"}, plan.Roots[0].IncludeGlobs)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~pi:session-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "pi:lookup-only",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, lookupOnlyPath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "pi:root-session",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rootPath, found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: rootPath, EventKind: "write", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, rootPath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestPiProviderDiscoveryAcceptsSessionHeaderInNonSessionIDFilename(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "2025.01.01.jsonl")
	testkit.WriteSourceFile(t, sourcePath, piProviderFixture("header-session-id"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "pi:header-session-id", outcome.Results[0].Result.Session.ID)

	_, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "2025.01.01",
	})
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestPiProviderDiscoversSymlinkedCWDDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetDir := t.TempDir()
	sourcePath := filepath.Join(root, "linked-cwd", "session-123.jsonl")
	targetPath := filepath.Join(targetDir, "session-123.jsonl")
	testkit.WriteSourceFile(t, targetPath, piProviderFixture("session-123"))
	if err := os.Symlink(targetDir, filepath.Join(root, "linked-cwd")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~pi:session-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func TestPiProviderSkipsSubagentArtifacts(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO, parser.AgentStepCode} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "encoded-cwd")
			childDir := filepath.Join(project, "parent", "run-abc", "run-0")
			wantPaths := []string{
				filepath.Join(root, "root-session.jsonl"),
				filepath.Join(project, "parent.jsonl"),
				filepath.Join(childDir, "session.jsonl"),
				filepath.Join(project, "subagent-artifacts-copy", "session.jsonl"),
			}
			for _, path := range wantPaths {
				testkit.WriteSourceFile(t, path, piProviderFixture(filepath.Base(path)))
			}

			artifactDirs := []string{
				filepath.Join(root, "subagent-artifacts"),
				filepath.Join(project, "subagent-artifacts"),
				filepath.Join(childDir, "subagent-artifacts"),
			}
			for _, dir := range artifactDirs {
				testkit.WriteSourceFile(t, filepath.Join(dir, "copied.jsonl"), piProviderFixture("artifact-copy"))
			}
			cacheLink := filepath.Join(artifactDirs[1], "outputs", "pnpm-store", "v11", "projects", "cache-link")
			require.NoError(t, os.MkdirAll(filepath.Dir(cacheLink), 0o755))
			if err := os.Symlink(filepath.Join(t.TempDir(), "removed-package"), cacheLink); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}

			provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			var paths []string
			for _, source := range discovered {
				paths = append(paths, source.DisplayPath)
			}
			assert.ElementsMatch(t, wantPaths, paths)

			streamer, ok := provider.(parser.StreamingDiscoverer)
			require.True(t, ok)
			var streamed []string
			err = streamer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
				streamed = append(streamed, source.DisplayPath)
				return nil
			})
			require.NoError(t, err)
			assert.ElementsMatch(t, wantPaths, streamed)

			for _, dir := range artifactDirs {
				artifactPath := filepath.Join(dir, "copied.jsonl")
				for _, req := range []parser.FindSourceRequest{
					{StoredFilePath: artifactPath},
					{FingerprintKey: artifactPath},
					{RawSessionID: "artifact-copy"},
				} {
					_, found, err := provider.FindSource(t.Context(), req)
					require.NoError(t, err)
					assert.False(t, found)
				}
				for _, event := range []string{"write", "remove"} {
					if event == "remove" {
						require.NoError(t, os.Remove(artifactPath))
					}
					req := parser.ChangedPathRequest{Path: artifactPath, EventKind: event, WatchRoot: root}
					relevance, err := parser.ResolveChangedPathRelevance(t.Context(), provider, req)
					require.NoError(t, err)
					assert.Equal(t, parser.ChangedPathNonData, relevance)
					changed, err := provider.SourcesForChangedPath(t.Context(), req)
					require.NoError(t, err)
					assert.Empty(t, changed)
				}
			}
		})
	}
}

func TestPiProviderKeepsExplicitArtifactNamedSessionRoot(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "subagent-artifacts")
	path := filepath.Join(root, "session.jsonl")
	testkit.WriteSourceFile(t, path, piProviderFixture("explicit-session"))
	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	var paths []string
	for _, source := range discovered {
		paths = append(paths, source.DisplayPath)
	}
	assert.Equal(t, []string{path}, paths)
}

func TestPiProviderKeepsIncompleteSessionDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "session.jsonl"), piProviderFixture("session"))
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing-sessions"), filepath.Join(root, "linked-sessions")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	_, err := provider.Discover(t.Context())
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	streamer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	err = streamer.DiscoverEach(t.Context(), func(parser.SourceRef) error { return nil })
	require.ErrorAs(t, err, &incomplete)
}

func TestPiProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "session-123.jsonl")
	testkit.WriteSourceFile(t, sourcePath, piProviderFixture("session-123"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{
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
	assert.Equal(t, "pi:session-123", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "pi_project", outcome.Results[0].Result.Session.Project)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func piProviderFixture(sessionID string) string {
	return strings.Join([]string{
		`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2025-01-01T10:00:00Z","cwd":"/Users/alice/code/pi-project"}`,
		`{"type":"message","id":"msg-1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"Inspect the Pi source."}}`,
		`{"type":"message","id":"msg-2","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"Looks ready.","model":"claude-opus-4-5","usage":{"input_tokens":10,"output_tokens":5}}}`,
	}, "\n")
}

// TestPiProviderFingerprintIncludesContentHash guards that the Pi provider
// computes a full-file content hash. The legacy per-agent parse stored a
// file_hash; without WithContentHashing the provider fingerprint hash is empty
// and a resync clears the stored file_hash to NULL. Toggle-provable: removing
// WithContentHashing from newPiSourceSet makes fp.Hash empty and fails here.
func TestPiProviderFingerprintIncludesContentHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "session-123.jsonl")
	testkit.WriteSourceFile(t, sourcePath, piProviderFixture("session-123"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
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

func ompMainFixture(id string) string {
	return strings.Join([]string{
		`{"type":"session","version":3,"id":"` + id + `","timestamp":"2026-07-14T06:45:53.798Z","cwd":"/home/u/repos/x","title":"Main task"}`,
		`{"type":"message","id":"m1","timestamp":"2026-07-14T06:45:54Z","message":{"role":"user","content":"do it"}}`,
	}, "\n") + "\n"
}

func ompSubagentFixture(id string) string {
	return strings.Join([]string{
		`{"type":"title","v":1,"title":"","updatedAt":"2026-07-14T06:48:08.907Z","pad":"   "}`,
		`{"type":"session","version":3,"id":"` + id + `","timestamp":"2026-07-14T06:48:08.907Z","cwd":"/home/u/repos/x"}`,
		`{"type":"message","id":"s1","timestamp":"2026-07-14T06:48:09Z","message":{"role":"user","content":"scout task"}}`,
	}, "\n") + "\n"
}

// TestPiProviderDiscoversAndParsesNativeParentSession verifies that native Pi
// parentSession resolves to the parent's header identity during discovery and
// parsing, even when the normal timestamp_UUID filename does not contain it.
func TestPiProviderDiscoversAndParsesNativeParentSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentPath := filepath.Join(proj, "2026-07-14T06-45-53-798Z_parent-uuid.jsonl")
	childPath := filepath.Join(proj, "2026-07-14T06-48-08-907Z_child-uuid.jsonl")
	testkit.WriteSourceFile(t, parentPath, strings.Join([]string{
		`{"type":"session","version":3,"id":"actual-parent-header","timestamp":"2026-07-14T06:45:53.798Z","cwd":"/home/u/repos/x"}`,
		`{"type":"message","id":"p1","timestamp":"2026-07-14T06:45:54Z","message":{"role":"user","content":"root"}}`,
		"",
	}, "\n"))
	parentPathJSON, err := json.Marshal(parentPath)
	require.NoError(t, err)
	testkit.WriteSourceFile(t, childPath, strings.Join([]string{
		`{"type":"session","version":3,"id":"child-uuid","timestamp":"2026-07-14T06:48:08.907Z","cwd":"/home/u/repos/x","parentSession":` + string(parentPathJSON) + `}`,
		`{"type":"message","id":"c1","timestamp":"2026-07-14T06:48:09Z","message":{"role":"user","content":"child"}}`,
		"",
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)

	byPath := make(map[string]parser.ParsedSession, len(discovered))
	for _, source := range discovered {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		byPath[source.DisplayPath] = outcome.Results[0].Result.Session
	}

	parent := byPath[parentPath]
	child := byPath[childPath]
	assert.Equal(t, "pi:actual-parent-header", parent.ID)
	assert.Equal(t, parent.ID, child.ParentSessionID)

	// No-hint FindSource (no stored path or fingerprint) must fall back to
	// scanning session headers: native filenames are timestamp-prefixed and do
	// not contain the header UUID.
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "actual-parent-header",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, parentPath, found.DisplayPath)
	assert.NotEqual(t, childPath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "child-uuid",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, childPath, found.DisplayPath)
	assert.NotEqual(t, parentPath, found.DisplayPath)

	// A stored path hint is still honored ahead of header scanning.
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: childPath,
		RawSessionID:   "actual-parent-header",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, childPath, found.DisplayPath,
		"stored path hints are preserved ahead of header lookup")

	// An unknown header UUID yields not-found rather than a wrong source.
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "missing-header-id",
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, found.DisplayPath)
}

// TestOMPProviderDiscoversNestedSubagents verifies that OMP subagent
// transcripts, which live one directory deeper than the main session
// (<project>/<session>/<agent>.jsonl) and nest recursively, are discovered
// and parsed as subagent sessions whose parent is recovered from the sibling
// parent transcript. Non-.jsonl companions (.md, .bash.log) are ignored.
func TestOMPProviderDiscoversNestedSubagents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "-repos-x")
	stem := "2026-07-14T06-45-53-798Z_parent-uuid"
	mainPath := filepath.Join(proj, stem+".jsonl")
	subPath := filepath.Join(proj, stem, "Scout.jsonl")
	subSubPath := filepath.Join(proj, stem, "Scout", "DeepScout.jsonl")
	testkit.WriteSourceFile(t, mainPath, ompMainFixture("parent-uuid"))
	testkit.WriteSourceFile(t, subPath, ompSubagentFixture("child-uuid"))
	testkit.WriteSourceFile(t, subSubPath, ompSubagentFixture("grandchild-uuid"))
	// Companions that sit beside a subagent transcript must not be discovered.
	testkit.WriteSourceFile(t, filepath.Join(proj, stem, "Scout.md"), "notes")
	testkit.WriteSourceFile(t, filepath.Join(proj, stem, "0.bash.log"), "log output")

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	paths := make([]string, len(discovered))
	for i, d := range discovered {
		paths[i] = d.DisplayPath
	}
	assert.ElementsMatch(t, []string{mainPath, subPath, subSubPath}, paths)

	byPath := make(map[string]parser.ParsedSession, len(discovered))
	for _, d := range discovered {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
			Source:  d,
			Machine: "devbox",
		})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		byPath[d.DisplayPath] = outcome.Results[0].Result.Session
	}

	main := byPath[mainPath]
	assert.Equal(t, "omp:parent-uuid", main.ID)
	assert.Empty(t, main.ParentSessionID, "main session has no parent")
	assert.Empty(t, string(main.RelationshipType), "main session has no relationship")

	sub := byPath[subPath]
	assert.Equal(t, "omp:child-uuid", sub.ID)
	assert.Equal(t, "omp:parent-uuid", sub.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, sub.RelationshipType)
	assert.Equal(t, "Scout", sub.SessionName, "subagent named after its transcript file")

	deep := byPath[subSubPath]
	assert.Equal(t, "omp:grandchild-uuid", deep.ID)
	assert.Equal(t, "omp:child-uuid", deep.ParentSessionID, "nested subagent parent")
	assert.Equal(t, parser.RelSubagent, deep.RelationshipType)
	assert.Equal(t, "DeepScout", deep.SessionName)
}

func TestOMPProviderDiscoversPathParentSubagentTree(t *testing.T) {
	tests := []struct {
		name                string
		parentReference     string
		grandchildReference string
		nativeAbsolute      bool
	}{
		{
			name:                "raw header IDs",
			parentReference:     "root-header-id",
			grandchildReference: "worker-header-id",
		},
		{
			name:           "native absolute paths",
			nativeAbsolute: true,
		},
		{
			name:                "native relative paths",
			parentReference:     "../2026-10-01T10-00-00-000Z_export.jsonl",
			grandchildReference: "../Worker.jsonl",
		},
		{
			name:                "relocated POSIX paths",
			parentReference:     "/previous/sessions/2026-10-01T10-00-00-000Z_export.jsonl",
			grandchildReference: "/previous/sessions/2026-10-01T10-00-00-000Z_export/Worker.jsonl",
		},
		{
			name:                "relocated foreign paths",
			parentReference:     `R:\previous\sessions\2026-10-01T10-00-00-000Z_export.jsonl`,
			grandchildReference: `R:\previous\sessions\2026-10-01T10-00-00-000Z_export\Worker.jsonl`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			projectDir := filepath.Join(root, "project")
			stem := "2026-10-01T10-00-00-000Z_export"
			mainPath := filepath.Join(projectDir, stem+".jsonl")
			childPath := filepath.Join(projectDir, stem, "Worker.jsonl")
			grandchildPath := filepath.Join(projectDir, stem, "Worker", "Nested.jsonl")
			parentReference := tt.parentReference
			grandchildReference := tt.grandchildReference
			if tt.nativeAbsolute {
				parentReference = mainPath
				grandchildReference = childPath
			}
			parentJSON, err := json.Marshal(parentReference)
			require.NoError(t, err)
			grandchildJSON, err := json.Marshal(grandchildReference)
			require.NoError(t, err)
			testkit.WriteSourceFile(t, mainPath, strings.Join([]string{
				`{"type":"title","v":1,"title":"Main task","pad":"   "}`,
				`{"type":"session","version":3,"id":"root-header-id","cwd":"/repos/example"}`,
				`{"type":"message","id":"root-message","message":{"role":"user","content":"root prompt"}}`,
				"",
			}, "\n"))
			testkit.WriteSourceFile(t, childPath, strings.Join([]string{
				`{"type":"title","v":1,"title":"","pad":"   "}`,
				`{"type":"session","version":3,"id":"worker-header-id","cwd":"/repos/example","parentSession":` + string(parentJSON) + `}`,
				`{"type":"message","id":"worker-message","message":{"role":"user","content":"child prompt"}}`,
				"",
			}, "\n"))
			testkit.WriteSourceFile(t, grandchildPath, strings.Join([]string{
				`{"type":"title","v":1,"title":"","pad":"   "}`,
				`{"type":"session","version":3,"id":"nested-header-id","cwd":"/repos/example","parentSession":` + string(grandchildJSON) + `}`,
				`{"type":"message","id":"nested-message","message":{"role":"user","content":"leaf prompt"}}`,
				"",
			}, "\n"))

			provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
				Roots:   []string{root},
				Machine: "devbox",
			})
			require.True(t, ok)
			discovered, err := provider.Discover(t.Context())
			require.NoError(t, err)
			paths := make([]string, len(discovered))
			byPath := make(map[string]parser.ParsedSession, len(discovered))
			for i, source := range discovered {
				paths[i] = source.DisplayPath
				outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
				require.NoError(t, err)
				require.True(t, outcome.ResultSetComplete)
				require.Len(t, outcome.Results, 1)
				byPath[source.DisplayPath] = outcome.Results[0].Result.Session
			}
			assert.ElementsMatch(t, []string{mainPath, childPath, grandchildPath}, paths)

			main := byPath[mainPath]
			assert.Equal(t, "omp:root-header-id", main.ID)
			assert.Empty(t, main.ParentSessionID)
			assert.Empty(t, main.RelationshipType)
			assert.Equal(t, "Main task", main.SessionName)

			child := byPath[childPath]
			assert.Equal(t, "omp:worker-header-id", child.ID)
			assert.Equal(t, "omp:root-header-id", child.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, child.RelationshipType)
			assert.Equal(t, "Worker", child.SessionName)
			assert.Equal(t, "child prompt", child.FirstMessage)

			grandchild := byPath[grandchildPath]
			assert.Equal(t, "omp:nested-header-id", grandchild.ID)
			assert.Equal(t, "omp:worker-header-id", grandchild.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, grandchild.RelationshipType)
			assert.Equal(t, "Nested", grandchild.SessionName)
			assert.Equal(t, "leaf prompt", grandchild.FirstMessage)
		})
	}
}

func TestOMPProviderFindSourceByNestedSubagentRawID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "-repos-x")
	stem := "2026-07-14T06-45-53-798Z_parent-uuid"
	mainPath := filepath.Join(proj, stem+".jsonl")
	subPath := filepath.Join(proj, stem, "Scout.jsonl")
	testkit.WriteSourceFile(t, mainPath, ompMainFixture("parent-uuid"))
	testkit.WriteSourceFile(t, subPath, ompSubagentFixture("child-uuid"))

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "child-uuid",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, subPath, found.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: found,
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "omp:child-uuid", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "omp:parent-uuid", outcome.Results[0].Result.Session.ParentSessionID)
}

// TestOMPProviderMapsSubagentChangedPath verifies a filesystem event on a
// nested subagent transcript resolves back to that subagent source so live
// updates re-parse it.
func TestOMPProviderMapsSubagentChangedPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "-repos-x")
	stem := "2026-07-14T06-45-53-798Z_parent-uuid"
	subPath := filepath.Join(proj, stem, "Scout.jsonl")
	testkit.WriteSourceFile(t, filepath.Join(proj, stem+".jsonl"), ompMainFixture("parent-uuid"))
	testkit.WriteSourceFile(t, subPath, ompSubagentFixture("child-uuid"))

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: subPath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, subPath, changed[0].DisplayPath)
}

// TestPiProviderDiscoversSubagentSessionsInSubdirectory reproduces issue #1894:
// the pi-subagents extension keeps a child session under the parent
// transcript's directory name (<project>/<parent>/<runId>/run-N/session.jsonl)
// instead of beside interactive chats, and Pi discovery rejected anything
// deeper than one project directory. Toggle-provable: restoring the
// root-or-one-level IncludePath drops the child and fails here.
func TestPiProviderDiscoversSubagentSessionsInSubdirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentStem := "2026-09-21T10-00-00-000Z_parent-uuid"
	parentPath := filepath.Join(proj, parentStem+".jsonl")
	childPath := filepath.Join(proj, parentStem, "run-abc", "run-0", "session.jsonl")
	testkit.WriteSourceFile(t, parentPath, piProviderFixture("parent-uuid"))
	testkit.WriteSourceFile(t, childPath, piProviderFixture("child-uuid"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	paths := make([]string, len(discovered))
	for i, d := range discovered {
		paths[i] = d.DisplayPath
	}
	assert.ElementsMatch(t, []string{parentPath, childPath}, paths)

	byPath := make(map[string]parser.ParsedSession, len(discovered))
	for _, d := range discovered {
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: d})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		byPath[d.DisplayPath] = outcome.Results[0].Result.Session
	}

	assert.Equal(t, "pi:parent-uuid", byPath[parentPath].ID)
	assert.Equal(t, parser.AgentPi, byPath[parentPath].Agent)
	assert.Empty(t, byPath[parentPath].ParentSessionID)

	// Fresh pi-subagents children are all named session.jsonl, so the header id
	// has to win over the filename-derived id.
	assert.Equal(t, "pi:child-uuid", byPath[childPath].ID)
	assert.Equal(t, parser.AgentPi, byPath[childPath].Agent)
	assert.Equal(t, "pi:parent-uuid", byPath[childPath].ParentSessionID)
	assert.Equal(t, parser.RelSubagent, byPath[childPath].RelationshipType)
}

// TestPiProviderLinksForkedSubagentToParent checks that a forked child keeps
// the parent link its header records when discovery reaches it under the
// parent transcript's directory instead of beside it.
func TestPiProviderLinksForkedSubagentToParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentStem := "2026-09-21T10-00-00-000Z_parent-uuid"
	parentPath := filepath.Join(proj, parentStem+".jsonl")
	testkit.WriteSourceFile(t, parentPath, piProviderFixture("parent-uuid"))
	parentPathJSON, err := json.Marshal(parentPath)
	require.NoError(t, err)
	forkPath := filepath.Join(
		proj, parentStem, "forks", "2026-09-21T10-05-00-000Z_fork-uuid.jsonl",
	)
	testkit.WriteSourceFile(t, forkPath, strings.Join([]string{
		`{"type":"session","version":3,"id":"fork-uuid","timestamp":"2026-09-21T10:05:00Z","cwd":"/Users/alice/code/pi-project","parentSession":` + string(parentPathJSON) + `}`,
		`{"type":"message","id":"f1","timestamp":"2026-09-21T10:05:01Z","message":{"role":"user","content":"continue"}}`,
		"",
	}, "\n"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)

	byPath := make(map[string]parser.SourceRef, len(discovered))
	for _, d := range discovered {
		byPath[d.DisplayPath] = d
	}
	require.Contains(t, byPath, forkPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: byPath[forkPath]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	fork := outcome.Results[0].Result.Session
	assert.Equal(t, "pi:fork-uuid", fork.ID)
	assert.Equal(t, "pi:parent-uuid", fork.ParentSessionID)
	assert.Equal(t, parser.RelFork, fork.RelationshipType)
}

// piChildFixture is a pi-subagents child whose header records the launching
// session in parentSession, as pi-subagents 0.77.0 and later write it.
func piChildFixture(t *testing.T, sessionID, parentPath string) string {
	t.Helper()
	parentPathJSON, err := json.Marshal(parentPath)
	require.NoError(t, err)
	return strings.Join([]string{
		`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-10-09T10:05:00Z","cwd":"/work/project","parentSession":` + string(parentPathJSON) + `}`,
		`{"type":"message","id":"c1","timestamp":"2026-10-09T10:05:01Z","message":{"role":"user","content":"do the task"}}`,
		"",
	}, "\n")
}

// TestPiProviderMarksHeaderParentedSubagentRunsAsSubagents checks that a
// pi-subagents child is a subagent even when its header records parentSession.
// Toggle-provable: guarding the run-directory lineage on an empty
// ParentSessionID types these children as forks.
func TestPiProviderMarksHeaderParentedSubagentRunsAsSubagents(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			prefix := string(agent) + ":"
			root := t.TempDir()
			proj := filepath.Join(root, "encoded-cwd")
			parentStem := "2026-10-09T10-00-00-000Z_parent-uuid"
			parentPath := filepath.Join(proj, parentStem+".jsonl")
			childPath := filepath.Join(proj, parentStem, "run-abc", "run-0", "session.jsonl")
			deepPath := filepath.Join(
				proj, parentStem, "run-abc", "run-0", "session",
				"run-def", "run-0", "session.jsonl",
			)
			testkit.WriteSourceFile(t, parentPath, piProviderFixture("parent-uuid"))
			testkit.WriteSourceFile(t, childPath, piChildFixture(t, "child-uuid", parentPath))
			testkit.WriteSourceFile(t, deepPath, piChildFixture(t, "grandchild-uuid", childPath))

			child, _, err := parsePiLikeSession(t.Context(), childPath, "proj", "local", agent, prefix)
			require.NoError(t, err)
			assert.Equal(t, prefix+"parent-uuid", child.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, child.RelationshipType)

			grandchild, _, err := parsePiLikeSession(t.Context(), deepPath, "proj", "local", agent, prefix)
			require.NoError(t, err)
			assert.Equal(t, prefix+"child-uuid", grandchild.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, grandchild.RelationshipType)
		})
	}
}

// TestPiProviderKeepsHeaderParentOutsideSubagentRunsAsFork checks that the
// run-directory rule does not retype other children that record parentSession:
// a run under an explicit sessionDir has no parent transcript above it, and a
// session outside a run-N directory is a /fork or /clone.
func TestPiProviderKeepsHeaderParentOutsideSubagentRunsAsFork(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentPath := filepath.Join(proj, "2026-10-09T10-00-00-000Z_parent-uuid.jsonl")
	testkit.WriteSourceFile(t, parentPath, piProviderFixture("parent-uuid"))
	for name, path := range map[string]string{
		"explicit session dir": filepath.Join(root, "custom", "run-abc", "run-0", "session.jsonl"),
		"sibling fork":         filepath.Join(proj, "2026-10-09T10-05-00-000Z_fork-uuid.jsonl"),
	} {
		t.Run(name, func(t *testing.T) {
			testkit.WriteSourceFile(t, path, piChildFixture(t, "fork-uuid", parentPath))

			child, _, err := parsePiLikeSession(t.Context(), path, "proj", "local", parser.AgentPi, "pi:")
			require.NoError(t, err)
			assert.Equal(t, "pi:parent-uuid", child.ParentSessionID)
			assert.Equal(t, parser.RelFork, child.RelationshipType)
		})
	}
}

// TestPiProviderDiscoversNestedSubagentsWithoutDuplicates checks that a child
// that delegates to its own child is found at every depth exactly once. The
// nested path reuses the child's session.jsonl stem because that is what
// pi-subagents derives the next session root from.
func TestPiProviderDiscoversNestedSubagentsWithoutDuplicates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentStem := "2026-09-21T10-00-00-000Z_parent-uuid"
	parentPath := filepath.Join(proj, parentStem+".jsonl")
	childPath := filepath.Join(proj, parentStem, "run-abc", "run-0", "session.jsonl")
	deepPath := filepath.Join(
		proj, parentStem, "run-abc", "run-0", "session",
		"run-def", "run-0", "session.jsonl",
	)
	testkit.WriteSourceFile(t, parentPath, piProviderFixture("parent-uuid"))
	testkit.WriteSourceFile(t, childPath, piProviderFixture("child-uuid"))
	testkit.WriteSourceFile(t, deepPath, piProviderFixture("grandchild-uuid"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	byPath := make(map[string]parser.SourceRef, len(discovered))
	for _, d := range discovered {
		require.NotContains(t, byPath, d.DisplayPath, "source discovered once")
		byPath[d.DisplayPath] = d
	}
	require.Len(t, byPath, 3)
	for _, path := range []string{parentPath, childPath, deepPath} {
		require.Contains(t, byPath, path)
	}

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: byPath[deepPath]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	grandchild := outcome.Results[0].Result.Session
	assert.Equal(t, "pi:grandchild-uuid", grandchild.ID)
	assert.Equal(t, "pi:child-uuid", grandchild.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, grandchild.RelationshipType)
}

// TestPiProviderLeavesUnmatchedSubagentShapesUnlinked checks that a
// session.jsonl is linked only when it sits in a run-N directory with a Pi
// transcript at <parent>.jsonl. An explicit pi-subagents sessionDir has no
// parent transcript above the run, so it must stay a standalone session.
func TestPiProviderLeavesUnmatchedSubagentShapesUnlinked(t *testing.T) {
	tests := []struct {
		name  string
		child string
		files map[string]string
	}{
		{
			name:  "explicit session dir without parent transcript",
			child: filepath.Join("run-abc", "run-0", "session.jsonl"),
		},
		{
			name:  "parent transcript is not a Pi session",
			child: filepath.Join("encoded-cwd", "notes", "run-abc", "run-0", "session.jsonl"),
			files: map[string]string{
				filepath.Join("encoded-cwd", "notes.jsonl"): `{"type":"message"}` + "\n",
			},
		},
		{
			name:  "attempt directory is not run-N",
			child: filepath.Join("encoded-cwd", "parent", "run-abc", "attempt", "session.jsonl"),
			files: map[string]string{
				filepath.Join("encoded-cwd", "parent.jsonl"): piProviderFixture("parent-uuid"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tt.files {
				testkit.WriteSourceFile(t, filepath.Join(root, rel), content)
			}
			childPath := filepath.Join(root, tt.child)
			testkit.WriteSourceFile(t, childPath, piProviderFixture("child-uuid"))

			provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
				StoredFilePath: childPath,
			})
			require.NoError(t, err)
			require.True(t, ok)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			child := outcome.Results[0].Result.Session
			assert.Equal(t, "pi:child-uuid", child.ID)
			assert.Empty(t, child.ParentSessionID)
			assert.Empty(t, child.RelationshipType)
		})
	}
}

// TestPiProviderIgnoresTranscriptlessSubagentDirectory checks that a subagent
// run directory holding only companion files does not fail discovery or add a
// source.
func TestPiProviderIgnoresTranscriptlessSubagentDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentStem := "2026-09-21T10-00-00-000Z_parent-uuid"
	parentPath := filepath.Join(proj, parentStem+".jsonl")
	testkit.WriteSourceFile(t, parentPath, piProviderFixture("parent-uuid"))
	runDir := filepath.Join(proj, parentStem, "run-abc", "run-0")
	testkit.WriteSourceFile(t, filepath.Join(runDir, "output.md"), "no transcript here")

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parentPath, discovered[0].DisplayPath)
}

// TestPiProviderDiscoversSubagentsUnderOverlappingRoots checks that adding a
// project directory as a second Pi root does not index the same nested
// transcript twice.
func TestPiProviderDiscoversSubagentsUnderOverlappingRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	proj := filepath.Join(root, "encoded-cwd")
	parentStem := "2026-09-21T10-00-00-000Z_parent-uuid"
	childPath := filepath.Join(proj, parentStem, "run-abc", "run-0", "session.jsonl")
	testkit.WriteSourceFile(t, filepath.Join(proj, parentStem+".jsonl"), piProviderFixture("parent-uuid"))
	testkit.WriteSourceFile(t, childPath, piProviderFixture("child-uuid"))

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root, proj}})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)

	seen := make(map[string]int, len(discovered))
	for _, d := range discovered {
		seen[d.DisplayPath]++
	}
	assert.Equal(t, 1, seen[childPath], "overlapping roots index one child source")
}
