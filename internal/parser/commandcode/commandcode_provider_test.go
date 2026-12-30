package commandcode

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestCommandCodeProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	projectDir := filepath.Join(root, "users-alice-code-sample-project")
	sourcePath := filepath.Join(projectDir, "sess_123.jsonl")
	testkit.WriteSourceFile(t, sourcePath, commandCodeProviderFixture())
	testkit.WriteSourceFile(t, filepath.Join(projectDir, "sess_123.checkpoints.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(projectDir, "sess_123.prompts.jsonl"), "{}\n")

	provider, ok := newTestProvider(parser.AgentCommandCode, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentCommandCode, discovered[0].Provider)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)
	assert.Empty(t, discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~commandcode:sess_123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		FingerprintKey: sourcePath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
}

func TestCommandCodeProviderWatchRootsStayBounded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := filepath.Join(root, "project", "session.jsonl")
	testkit.WriteSourceFile(t, transcript, "{}\n")
	companionCalls := 0
	provider := &commandCodeProvider{
		Def:  parser.AgentDef{Type: parser.AgentCommandCode},
		Caps: commandCodeProviderCapabilities(),
		sources: sourceset.NewDirectoryJSONLSourceSet(
			parser.AgentCommandCode,
			[]string{root},
			sourceset.WithCompanionFiles(func(path string) []string {
				companionCalls++
				return []string{commandCodeMetaCompanionPath(path)}
			}),
		),
	}

	assert.Equal(t, parser.CapabilitySupported, provider.Capabilities().Source.WatchRoots)
	assert.Implements(t, (*parser.WatchRootPlanner)(nil), provider)
	roots, err := parser.ResolveWatchRoots(t.Context(), provider)
	require.NoError(t, err)
	assert.Equal(t, []parser.WatchRoot{{
		Path:        root,
		Recursive:   true,
		DebounceKey: string(parser.AgentCommandCode) + ":jsonl:" + root,
	}}, roots)
	assert.Zero(t, companionCalls,
		"bounded root scheduling must not discover transcript companions")

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, "session.meta.json")
	assert.Equal(t, 1, companionCalls,
		"legacy WatchPlan must retain companion glob discovery")
}

func TestCommandCodeProviderDiscoversSymlinkedProjectDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	realProjectDir := filepath.Join(t.TempDir(), "real-project")
	linkProjectDir := filepath.Join(root, "linked-project")
	// Populate the target directory before symlinking so Windows records a
	// directory symlink. Symlinking a not-yet-existent target yields a file
	// symlink there, which discovery cannot descend into.
	testkit.WriteSourceFile(t, filepath.Join(realProjectDir, "sess_123.jsonl"), commandCodeProviderFixture())
	if err := os.Symlink(realProjectDir, linkProjectDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	sourcePath := filepath.Join(linkProjectDir, "sess_123.jsonl")

	provider, ok := newTestProvider(parser.AgentCommandCode, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "sess_123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func TestCommandCodeProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "project", "sess_123.jsonl")
	transcript := commandCodeProviderFixture()
	testkit.WriteSourceFile(t, sourcePath, transcript)

	provider, ok := newTestProvider(parser.AgentCommandCode, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, parser.DataVersionCurrent, outcome.Results[0].DataVersion)
	assert.Equal(t, "commandcode:sess_123", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, fingerprint.Hash, outcome.Results[0].Result.Session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

// TestCommandCodeProviderParseUsesSharedFingerprintHash verifies that file_hash
// is the shared fingerprint hash, which folds the .meta.json companion via
// WithCompanionFiles, rather than a bespoke transcript-only hash. A title-only
// .meta.json change therefore moves both the fingerprint and the stored hash.
func TestCommandCodeProviderParseUsesSharedFingerprintHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "project", "sess_123.jsonl")
	transcript := commandCodeProviderFixture()
	testkit.WriteSourceFile(t, sourcePath, transcript)
	testkit.WriteSourceFile(t, commandCodeMetaCompanionPath(sourcePath), `{"title":"Renamed"}`)

	provider, ok := newTestProvider(parser.AgentCommandCode, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, fingerprint.Hash)
	transcriptHash := fmt.Sprintf("%x", sha256.Sum256([]byte(transcript)))
	require.NotEqual(t, transcriptHash, fingerprint.Hash,
		"the .meta.json companion must participate in the fingerprint hash")

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      sources[0],
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, fingerprint.Hash, outcome.Results[0].Result.Session.File.Hash,
		"parse threads the shared fingerprint hash, not a transcript-only hash")
}

func commandCodeProviderFixture() string {
	return `{"id":"m1","timestamp":"2026-06-01T10:00:00Z","sessionId":"sess_123","role":"user","content":[{"type":"text","text":"Inspect server logs"}],"gitBranch":"feature/command-code","metadata":{"version":2,"cwd":"/Users/alice/code/sample-project"}}
{"id":"m2","timestamp":"2026-06-01T10:00:03Z","sessionId":"sess_123","role":"assistant","content":[{"type":"text","text":"The error is in the startup path."}],"gitBranch":"feature/command-code","metadata":{"version":2}}`
}

// TestCommandCodeProviderFingerprintIncludesContentHash guards that the Command
// Code provider computes a full-file content hash. The legacy per-agent parse
// stored a file_hash; without WithContentHashing the provider fingerprint hash
// is empty and a resync clears the stored file_hash to NULL. Toggle-provable:
// removing WithContentHashing from newCommandCodeSourceSet fails here.
func TestCommandCodeProviderFingerprintIncludesContentHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "users-alice-code-sample-project", "sess_123.jsonl")
	testkit.WriteSourceFile(t, sourcePath, commandCodeProviderFixture())

	provider, ok := newTestProvider(parser.AgentCommandCode, parser.ProviderConfig{Roots: []string{root}})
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
