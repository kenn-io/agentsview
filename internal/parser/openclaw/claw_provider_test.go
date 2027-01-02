package openclaw

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestOpenClawProviderSourceMethods(t *testing.T) {
	t.Parallel()
	spec := openClawProviderTestSpec()
	assertClawProviderSourceMethods(t, spec)
}

func TestOpenClawLegacyDiscoveryStopsBeforeNextEntry(t *testing.T) {
	for _, members := range []int{2, 200} {
		for _, cancelDiscovery := range []bool{false, true} {
			t.Run(strconv.Itoa(members)+"/cancel="+strconv.FormatBool(cancelDiscovery), func(t *testing.T) {
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "main", "sessions")
				for i := range members {
					id := "session-" + strconv.Itoa(i)
					testkit.WriteSourceFile(t, filepath.Join(sessionsDir, id+".jsonl"), clawProviderFixture(id, "hello"))
				}
				laterRoot := t.TempDir()
				laterDir := filepath.Join(laterRoot, "main", "sessions")
				testkit.WriteSourceFile(t, filepath.Join(laterDir, "later.jsonl"), clawProviderFixture("later", "later"))
				provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root, laterRoot}})
				require.True(t, ok)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				visited, opened, laterOpened := 0, 0, 0
				ctx = parser.WithStreamingDirectoryReader(ctx, func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
					if dir == sessionsDir {
						opened++
					}
					if dir == laterDir {
						laterOpened++
					}
					return parser.StreamDirectoryEntriesDirect(ctx, dir, func(entry os.DirEntry) error {
						if dir == sessionsDir {
							visited++
						}
						return yield(entry)
					})
				})
				consumerErr := parser.DiscoveryIncompleteError{Provider: parser.AgentOpenClaw, Reason: "consumer stopped"}
				yielded := 0
				err := provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(parser.SourceRef) error {
					yielded++
					if cancelDiscovery {
						cancel()
						return ctx.Err()
					}
					return consumerErr
				})
				if cancelDiscovery {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.Equal(t, consumerErr, err)
				}
				assert.Equal(t, 1, yielded)
				assert.Equal(t, 1, opened)
				assert.Zero(t, laterOpened)
				assert.Equal(t, 1, visited, "discovery must stop before visiting the rest of the archive")
			})
		}
	}
}

func TestOpenClawLegacyLookupUsesDiscoveryRanking(t *testing.T) {
	for _, tc := range []struct {
		name, firstName, secondName string
		symlink                     bool
	}{
		{"live over archive", "duplicate.jsonl.deleted.2026-01-01T00-00-00.000Z", "duplicate.jsonl", false},
		{"newer live copy", "duplicate.jsonl", "duplicate.jsonl", false},
		{"newer archive", "duplicate.jsonl.deleted.2026-01-01T00-00-00.000Z", "duplicate.jsonl.deleted.2026-02-01T00-00-00.000Z", false},
		{"newer symlink to older transcript", "duplicate.jsonl", "duplicate.jsonl", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, second := t.TempDir(), t.TempDir()
			older := filepath.Join(first, "main", "sessions", tc.firstName)
			newer := filepath.Join(second, "main", "sessions", tc.secondName)
			testkit.WriteSourceFile(t, older, clawProviderFixture("duplicate", "old copy"))
			testkit.WriteSourceFile(t, newer, clawProviderFixture("duplicate", "current copy"))
			oldTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			newTime := oldTime.Add(time.Hour)
			require.NoError(t, os.Chtimes(older, oldTime, oldTime))
			require.NoError(t, os.Chtimes(newer, newTime, newTime))
			if tc.symlink {
				target := filepath.Join(t.TempDir(), "transcript.jsonl")
				require.NoError(t, os.Rename(newer, target))
				targetTime := oldTime.Add(-time.Hour)
				require.NoError(t, os.Chtimes(target, targetTime, targetTime))
				if err := os.Symlink(target, newer); err != nil {
					t.Skipf("symlink not supported: %v", err)
				}
			}
			for _, roots := range [][]string{{first, second}, {second, first}} {
				provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: roots})
				require.True(t, ok)
				sources, err := provider.Discover(t.Context())
				require.NoError(t, err)
				require.Len(t, sources, 1)
				assert.Equal(t, newer, sources[0].DisplayPath)
				found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
					RawSessionID: "main:duplicate",
				})
				require.NoError(t, err)
				require.True(t, ok)
				assert.Equal(t, newer, found.DisplayPath)
			}
		})
	}
}

func TestOpenClawLegacyLookupValidatesStoredHintIdentity(t *testing.T) {
	root := t.TempDir()
	wanted := filepath.Join(root, "main", "sessions", "wanted.jsonl")
	other := filepath.Join(root, "main", "sessions", "other.jsonl")
	archive := wanted + ".deleted.2026-01-01T00-00-00.000Z"
	testkit.WriteSourceFile(t, wanted, clawProviderFixture("wanted", "current question"))
	testkit.WriteSourceFile(t, other, clawProviderFixture("other", "other question"))
	testkit.WriteSourceFile(t, archive, clawProviderFixture("wanted", "archived question"))
	provider, ok := newTestProvider(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	for _, field := range []string{"StoredFilePath", "FingerprintKey"} {
		for _, tc := range []struct {
			name, hint string
			prefer     bool
			want       string
		}{
			{"mismatched", other, false, wanted},
			{"preferred mismatched", other, true, wanted},
			{"matching", archive, false, wanted},
			{"preferred matching", archive, true, archive},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				req := parser.FindSourceRequest{RawSessionID: "main:wanted", PreferStoredSource: tc.prefer}
				if field == "StoredFilePath" {
					req.StoredFilePath = tc.hint
				} else {
					req.FingerprintKey = tc.hint
				}
				source, found, err := provider.FindSource(t.Context(), req)
				require.NoError(t, err)
				require.True(t, found)
				assert.Equal(t, "main:wanted", source.Key)
				assert.Equal(t, tc.want, source.DisplayPath)
			})
		}
	}
}

func TestQClawProviderSourceMethods(t *testing.T) {
	t.Parallel()
	spec := qClawProviderTestSpec()
	assertClawProviderSourceMethods(t, spec)
}

func TestOpenClawProviderDiscoversSymlinkedAgentDirectory(t *testing.T) {
	t.Parallel()
	spec := openClawProviderTestSpec()
	assertClawProviderDiscoversSymlinkedAgentDirectory(t, spec)
}

func TestQClawProviderDiscoversSymlinkedAgentDirectory(t *testing.T) {
	t.Parallel()
	spec := qClawProviderTestSpec()
	assertClawProviderDiscoversSymlinkedAgentDirectory(t, spec)
}

func TestOpenClawProviderStreamingDiscoveryPropagatesAgentSymlinkErrors(t *testing.T) {
	spec := openClawProviderTestSpec()
	assertClawProviderStreamingDiscoveryPropagatesAgentSymlinkErrors(t, spec)
}

func TestQClawProviderStreamingDiscoveryPropagatesAgentSymlinkErrors(t *testing.T) {
	spec := qClawProviderTestSpec()
	assertClawProviderStreamingDiscoveryPropagatesAgentSymlinkErrors(t, spec)
}

// A followed agent-directory symlink whose target cannot be resolved must
// surface incomplete streaming discovery rather than reading as absent:
// reconciliation treats a clean DiscoverEach as authoritative and would
// tombstone every session beneath the symlink.
func assertClawProviderStreamingDiscoveryPropagatesAgentSymlinkErrors(
	t *testing.T, spec clawProviderTestSpec,
) {
	t.Helper()
	discoverEach := func(t *testing.T, root string) ([]string, error) {
		t.Helper()
		provider, ok := newTestProvider(spec.agent, parser.ProviderConfig{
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
	writeHealthySession := func(t *testing.T, root string) string {
		t.Helper()
		path := filepath.Join(root, "main", "sessions", "abc-123.jsonl")
		testkit.WriteSourceFile(t, path, spec.fixture("abc-123", "healthy question"))
		return path
	}

	t.Run("dangling agent symlink", func(t *testing.T) {
		root := t.TempDir()
		healthy := writeHealthySession(t, root)
		target := filepath.Join(t.TempDir(), "linked-agent")
		require.NoError(t, os.MkdirAll(target, 0o755))
		link := filepath.Join(root, "linked")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		require.NoError(t, os.RemoveAll(target))

		_, err := discoverEach(t, root)

		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrNotExist)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)

		require.NoError(t, os.Remove(link))
		yielded, err := discoverEach(t, root)
		require.NoError(t, err)
		assert.Equal(t, []string{healthy}, yielded)
	})

	t.Run("unstatable agent symlink target", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory read permissions are not enforced on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		root := t.TempDir()
		healthy := writeHealthySession(t, root)
		targetParent := t.TempDir()
		target := filepath.Join(targetParent, "linked-agent")
		require.NoError(t, os.MkdirAll(target, 0o755))
		if err := os.Symlink(target, filepath.Join(root, "linked")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		require.NoError(t, os.Chmod(targetParent, 0o000))
		t.Cleanup(func() { _ = os.Chmod(targetParent, 0o755) })

		_, err := discoverEach(t, root)

		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrPermission)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)

		require.NoError(t, os.Chmod(targetParent, 0o755))
		yielded, err := discoverEach(t, root)
		require.NoError(t, err)
		assert.Equal(t, []string{healthy}, yielded)
	})
}

func TestOpenClawProviderParse(t *testing.T) {
	t.Parallel()
	spec := openClawProviderTestSpec()
	assertClawProviderParse(t, spec)
}

func TestQClawProviderParse(t *testing.T) {
	t.Parallel()
	spec := qClawProviderTestSpec()
	assertClawProviderParse(t, spec)
}

type clawProviderTestSpec struct {
	agent       parser.AgentType
	prefix      string
	sessionFile func(string) bool
	fixture     func(string, string) string
}

func openClawProviderTestSpec() clawProviderTestSpec {
	return clawProviderTestSpec{
		agent:       parser.AgentOpenClaw,
		prefix:      "openclaw",
		sessionFile: IsOpenClawSessionFile,
		fixture: func(sessionID string, firstMessage string) string {
			return clawProviderFixture(sessionID, firstMessage)
		},
	}
}

func qClawProviderTestSpec() clawProviderTestSpec {
	return clawProviderTestSpec{
		agent:       parser.AgentQClaw,
		prefix:      "qclaw",
		sessionFile: IsQClawSessionFile,
		fixture: func(sessionID string, firstMessage string) string {
			return clawProviderFixture(sessionID, firstMessage)
		},
	}
}

func assertClawProviderSourceMethods(t *testing.T, spec clawProviderTestSpec) {
	t.Helper()

	root := t.TempDir()
	activePath := filepath.Join(root, "main", "sessions", "abc-123.jsonl")
	activeArchivePath := filepath.Join(
		root, "main", "sessions",
		"abc-123.jsonl.deleted.2026-01-01T00-00-00.000Z",
	)
	oldArchivePath := filepath.Join(
		root, "main", "sessions",
		"def-456.jsonl.deleted.2026-01-01T00-00-00.000Z",
	)
	newArchivePath := filepath.Join(
		root, "main", "sessions",
		"def-456.jsonl.reset.2026-03-01T00-00-00.000Z",
	)
	testkit.WriteSourceFile(t, activePath, spec.fixture("abc-123", "active question"))
	testkit.WriteSourceFile(t, activeArchivePath, spec.fixture("abc-123", "archived active"))
	testkit.WriteSourceFile(t, oldArchivePath, spec.fixture("def-456", "old archive"))
	testkit.WriteSourceFile(t, newArchivePath, spec.fixture("def-456", "new archive"))
	testkit.WriteSourceFile(t, filepath.Join(root, "main", "sessions", "notes.jsonl.tmp"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "bad agent", "sessions", "skip.jsonl"), "{}\n")

	provider, ok := newTestProvider(spec.agent, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	wantGlobs := []string{"*.jsonl", "*.jsonl.*"}
	if spec.agent == parser.AgentOpenClaw {
		wantGlobs = append(wantGlobs,
			"openclaw-agent.sqlite", "openclaw-agent.sqlite-*",
		)
	}
	assert.ElementsMatch(t, wantGlobs, plan.Roots[0].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, activePath, discovered[0].DisplayPath)
	assert.Equal(t, "main", discovered[0].ProjectHint)
	assert.Equal(t, newArchivePath, discovered[1].DisplayPath)
	assert.Equal(t, "main", discovered[1].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~" + spec.prefix + ":main:abc-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, activePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "main:def-456",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, newArchivePath, found.DisplayPath)

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: activeArchivePath,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, activePath, found.DisplayPath)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, activePath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)
	// The legacy processOpenClaw/processQClaw path persisted a content hash;
	// the provider fingerprint must too, or a resync clears stored file_hash.
	assert.NotEmpty(t, fingerprint.Hash)

	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      found,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	assert.Equal(t, fingerprint.Hash, parsed.Results[0].Result.Session.File.Hash)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: newArchivePath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, newArchivePath, changed[0].DisplayPath)

	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: activeArchivePath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)

	require.NoError(t, os.Remove(activePath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: activePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, activeArchivePath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(newArchivePath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: newArchivePath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, oldArchivePath, changed[0].DisplayPath)

	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      oldArchivePath,
			EventKind: "write",
			WatchRoot: filepath.Join(root, "..", "other-root"),
		},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)

	assert.True(t, spec.sessionFile(filepath.Base(activeArchivePath)))
}

func assertClawProviderDiscoversSymlinkedAgentDirectory(
	t *testing.T,
	spec clawProviderTestSpec,
) {
	t.Helper()

	root := t.TempDir()
	targetRoot := t.TempDir()
	targetAgent := filepath.Join(targetRoot, "main")
	sourceAgent := filepath.Join(root, "main")
	sourcePath := filepath.Join(sourceAgent, "sessions", "abc-123.jsonl")
	testkit.WriteSourceFile(
		t,
		filepath.Join(targetAgent, "sessions", "abc-123.jsonl"),
		spec.fixture("abc-123", "from symlink"),
	)
	if err := os.Symlink(targetAgent, sourceAgent); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	provider, ok := newTestProvider(spec.agent, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~" + spec.prefix + ":main:abc-123",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)
}

func assertClawProviderParse(t *testing.T, spec clawProviderTestSpec) {
	t.Helper()

	root := t.TempDir()
	sourcePath := filepath.Join(root, "main", "sessions", "abc-123.jsonl")
	testkit.WriteSourceFile(t, sourcePath, spec.fixture("abc-123", "provider question"))

	provider, ok := newTestProvider(spec.agent, parser.ProviderConfig{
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
	assert.Equal(t, spec.prefix+":main:abc-123", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, "project", outcome.Results[0].Result.Session.Project)
	assert.Equal(t, "devbox", outcome.Results[0].Result.Session.Machine)
	assert.Equal(t, "abc123", outcome.Results[0].Result.Session.File.Hash)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func clawProviderFixture(sessionID string, firstMessage string) string {
	return `{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-02-25T10:00:00Z","cwd":"/home/user/project"}` + "\n" +
		`{"type":"message","id":"m1","timestamp":"2026-02-25T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"` + firstMessage + `"}],"timestamp":"2026-02-25T10:00:01Z"}}` + "\n" +
		`{"type":"message","id":"m2","timestamp":"2026-02-25T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Done."}],"timestamp":"2026-02-25T10:00:02Z"}}` + "\n"
}
