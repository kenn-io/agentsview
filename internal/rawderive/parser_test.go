package rawderive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestProviderParserUsesProviderCaptureContractAndStablePaths(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	localPath := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("session"), 0o400))
	stablePath := "/canonical/claude/session.jsonl"
	manifest := parserTestManifest(t, parser.AgentClaude, stablePath, []rawsync.Entry{{
		Path: "session.jsonl", Type: "file", Length: 7,
		Objects: []rawsync.ObjectRef{objectRefForBytes(t, []byte("session"))},
	}})
	provider := &providerParserFixture{root: root, localPath: localPath}
	factory := &providerParserFixtureFactory{provider: provider}
	dispatch, err := NewProviderParser([]parser.ProviderFactory{factory}, "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, &Materialization{
		root: root, entries: map[string]string{"session.jsonl": localPath},
	})
	require.NoError(t, err)
	assert.False(t, parsed.Tombstone)
	require.Len(t, parsed.Outcome.Results, 1)
	assert.Equal(t, stablePath, parsed.Outcome.Results[0].Result.Session.File.Path)
	assert.Equal(t, "hosted-worker", factory.config.Machine)
	assert.True(t, factory.config.StableSourceSnapshots)
	assert.Equal(t, []string{root}, factory.config.Roots)
	assert.Equal(t, stablePath, factory.config.PathRewriter(localPath))
	assert.Equal(t, stablePath, provider.request.Source.Key)
	assert.Equal(t, stablePath, provider.request.Fingerprint.Key)
	resolved, ok := provider.request.StoredPathResolver(stablePath)
	assert.True(t, ok)
	assert.Equal(t, localPath, resolved)
}

func TestProviderParserAcceptsPortableClaudeSourceIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	localPath := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("session"), 0o400))
	manifest := parserTestManifest(
		t, parser.AgentClaude, `C:\Users\agent\projects\session.jsonl`,
		[]rawsync.Entry{{
			Path: "session.jsonl", Type: "file", Length: 7,
			Objects: []rawsync.ObjectRef{objectRefForBytes(t, []byte("session"))},
		}},
	)
	provider := &providerParserFixture{root: root, localPath: localPath}
	dispatch, err := NewProviderParser(
		[]parser.ProviderFactory{&providerParserFixtureFactory{provider: provider}},
		"hosted-worker",
	)
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, &Materialization{
		root: root, entries: map[string]string{"session.jsonl": localPath},
	})

	require.NoError(t, err)
	require.Len(t, parsed.Outcome.Results, 1)
	assert.Equal(t, manifest.Manifest.SourceKey, provider.request.Source.Key)
}

func TestProviderParserRunsRegisteredClaudeParserWithoutLeakingMaterializedPath(t *testing.T) {
	t.Parallel()
	contents := []byte(
		`{"type":"user","timestamp":"2026-08-13T12:00:00Z","uuid":"u1",` +
			`"sessionId":"session-a","message":{"content":"hello"},"cwd":"/work/project"}` + "\n" +
			`{"type":"assistant","timestamp":"2026-08-13T12:00:01Z","uuid":"a1",` +
			`"parentUuid":"u1","sessionId":"session-a","message":{"content":"hi"}}` + "\n",
	)
	stablePath := "/canonical/claude/project/session.jsonl"
	// Use 100 ns precision so the assertion is portable to Windows filesystems.
	sourceModTime := time.Date(2026, 8, 13, 11, 30, 0, 246813500, time.UTC)
	object := objectRefForBytes(t, contents)
	manifest := parserTestManifest(t, parser.AgentClaude, stablePath, []rawsync.Entry{{
		Path: "project/session.jsonl", Type: "file", Length: int64(len(contents)),
		ModTimeNS: sourceModTime.UnixNano(),
		Objects:   []rawsync.ObjectRef{object},
	}})
	materialized, err := (Materializer{
		Store:         &materializerStore{objects: map[rawsync.ObjectRef][]byte{object: contents}},
		BaseDir:       t.TempDir(),
		MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	defer func() { require.NoError(t, materialized.Cleanup()) }()
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, parsed.Outcome.Results, 1)
	assert.Equal(t, stablePath, parsed.Outcome.Results[0].Result.Session.File.Path)
	assert.NotContains(t, parsed.Outcome.Results[0].Result.Session.File.Path, materialized.Root())
	assert.Equal(t, parser.AgentClaude, parsed.Outcome.Results[0].Result.Session.Agent)
	assert.Equal(t, sourceModTime.UnixNano(), parsed.Outcome.Results[0].Result.Session.File.Mtime,
		"parser output must inherit the captured source mod time, not the worker clock")
}

// hostileServerRepo creates a real git repository outside any materialized
// tree and returns a working directory inside it whose lexical base name
// ("workdir") differs from the repository name a filesystem git-root walk
// would leak.
func hostileServerRepo(t *testing.T, repoName string) string {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, repoName)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o700))
	cwd := filepath.Join(repo, "workdir")
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	return cwd
}

// TestProviderParserHostedParseKeepsClaudeProjectLexicalForHostileCwd pins
// that a hostile cwd recorded in a materialized transcript cannot make the
// hosted parse walk this worker's filesystem: the attributed project stays
// the lexical cwd base name and never leaks the server-side repository name
// a git-root walk would find.
func TestProviderParserHostedParseKeepsClaudeProjectLexicalForHostileCwd(t *testing.T) {
	t.Parallel()
	hostileCwd := hostileServerRepo(t, "server-secret-claude")
	contents := []byte(
		`{"type":"user","timestamp":"2026-08-13T12:00:00Z","uuid":"u1",` +
			`"sessionId":"session-hostile","message":{"content":"hello"},"cwd":` +
			strconv.Quote(hostileCwd) + `}` + "\n" +
			`{"type":"assistant","timestamp":"2026-08-13T12:00:01Z","uuid":"a1",` +
			`"parentUuid":"u1","sessionId":"session-hostile","message":{"content":"hi"}}` + "\n",
	)
	object := objectRefForBytes(t, contents)
	stablePath := "/canonical/claude/project/session-hostile.jsonl"
	manifest := parserTestManifest(t, parser.AgentClaude, stablePath, []rawsync.Entry{{
		Path: "project/session-hostile.jsonl", Type: "file", Length: int64(len(contents)),
		Objects: []rawsync.ObjectRef{object},
	}})
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: map[rawsync.ObjectRef][]byte{object: contents}},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, parsed.Outcome.Results, 1)
	project := parsed.Outcome.Results[0].Result.Session.Project
	assert.Equal(t, "workdir", project,
		"hosted project attribution must stay lexical for a hostile recorded cwd")
	assert.NotContains(t, project, "secret",
		"the server-side repository name must not leak through project attribution")
}

// TestProviderParserHostedParseKeepsDBBackedProjectLexicalForHostileCwd pins
// the same contract for a provider whose project extraction runs through an
// unconditional cwd helper: the working directory recorded inside a
// materialized provider database must stay lexical metadata and must not
// walk this worker's filesystem.
func TestProviderParserHostedParseKeepsDBBackedProjectLexicalForHostileCwd(t *testing.T) {
	t.Parallel()
	hostileCwd := hostileServerRepo(t, "server-secret-forge")
	dbBytes := forgeSnapshotFixtureWithCwd(t, map[string]string{
		"conv-001": "2026-05-02 09:58:15",
	}, hostileCwd)
	dbRef := objectRefForBytes(t, dbBytes)
	manifest := parserTestManifest(t, parser.AgentForge, parser.ForgeDBFilename, []rawsync.Entry{{
		Path: parser.ForgeDBFilename, Type: "file", Length: int64(len(dbBytes)),
		Objects: []rawsync.ObjectRef{dbRef},
	}})
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: map[rawsync.ObjectRef][]byte{dbRef: dbBytes}},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, parsed.Outcome.Results, 1)
	project := parsed.Outcome.Results[0].Result.Session.Project
	assert.Equal(t, "workdir", project,
		"db-backed hosted attribution must stay lexical for a hostile recorded cwd")
	assert.NotContains(t, project, "secret",
		"the server-side repository name must not leak through project attribution")
}

// TestProviderParserAppliesHostedProjectPolicyToDiscoveryAndParse pins that
// every context rawderive hands to a provider -- raw-capture discovery and
// the parse itself -- carries the hosted filesystem-project-discovery guard,
// by probing through the same context-honoring helper providers use.
func TestProviderParserAppliesHostedProjectPolicyToDiscoveryAndParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	localPath := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("session"), 0o400))
	hostileCwd := hostileServerRepo(t, "server-secret-policy")
	manifest := parserTestManifest(t, parser.AgentClaude, "/canonical/claude/session.jsonl", []rawsync.Entry{{
		Path: "session.jsonl", Type: "file", Length: 7,
		Objects: []rawsync.ObjectRef{objectRefForBytes(t, []byte("session"))},
	}})
	fixture := &projectPolicyProbingFixture{
		root: root, localPath: localPath, hostileCwd: hostileCwd,
	}
	dispatch, err := NewProviderParser(
		[]parser.ProviderFactory{&projectPolicyProbingFactory{provider: fixture}}, "hosted-worker",
	)
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, &Materialization{
		root: root, entries: map[string]string{"session.jsonl": localPath},
	})

	require.NoError(t, err)
	require.Len(t, parsed.Outcome.Results, 1)
	for _, probe := range []struct {
		name    string
		project string
	}{{"discovery", fixture.discoveryProject}, {"parse", fixture.parseProject}} {
		assert.Equal(t, "workdir", probe.project,
			"the hosted %s context must disable filesystem project discovery", probe.name)
		assert.NotContains(t, probe.project, "secret", probe.name)
	}
}

func TestStablePathMapUsesLongestSourceKeySuffix(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "worker#root")
	deepPath := filepath.Join(root, "x", "y", "file.jsonl")
	shallowPath := filepath.Join(root, "y", "file.jsonl")
	deepObject := objectRefForBytes(t, []byte("deep"))
	shallowObject := objectRefForBytes(t, []byte("shallow"))
	stablePath := "/canonical/x/y/file.jsonl"
	manifest := parserTestManifest(t, parser.AgentClaude, stablePath, []rawsync.Entry{
		{
			Path: "x/y/file.jsonl", Type: "file", Length: deepObject.Length,
			Objects: []rawsync.ObjectRef{deepObject},
		},
		{
			Path: "y/file.jsonl", Type: "file", Length: shallowObject.Length,
			Objects: []rawsync.ObjectRef{shallowObject},
		},
	})
	paths := newStablePathMap(manifest, &Materialization{
		root: root,
		entries: map[string]string{
			"x/y/file.jsonl": deepPath,
			"y/file.jsonl":   shallowPath,
		},
	})

	resolved, ok := paths.resolve(stablePath)
	require.True(t, ok)
	assert.Equal(t, deepPath, resolved)
	assert.Equal(t, stablePath, paths.rewrite(deepPath))
	assert.Equal(t, paths.prefix+"y/file.jsonl", paths.rewrite(shallowPath))
	stableVirtual := parser.VirtualSourcePath(stablePath, "conversation-1")
	assert.Equal(t, stableVirtual,
		paths.rewrite(parser.VirtualSourcePath(deepPath, "conversation-1")))
	resolved, ok = paths.resolve(stableVirtual)
	require.True(t, ok)
	assert.Equal(t, deepPath, resolved)
}

func TestStablePathMapResolvesOriginalClientPathAliases(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := filepath.Join(root, "project", "session-a.jsonl")
	sidecar := filepath.Join(root, "project", "session-a", "tool-results", "r1.txt")
	transcriptObject := objectRefForBytes(t, []byte("transcript"))
	sidecarObject := objectRefForBytes(t, []byte("sidecar"))

	for _, tc := range []struct {
		name         string
		provider     parser.AgentType
		sourceKey    string
		embeddedPath string
		// caseMismatch is a case-only respelling of embeddedPath.
		caseMismatch string
		// foldsCase reports whether the case-only respelling resolves: only
		// Pi-family providers fold Windows aliases; every other provider
		// keeps exact lookup.
		foldsCase bool
	}{
		{
			name:         "posix client path",
			provider:     parser.AgentClaude,
			sourceKey:    "/srv/agent/projects/project/session-a.jsonl",
			embeddedPath: "/srv/agent/projects/project/session-a/tool-results/r1.txt",
			caseMismatch: "/srv/Agent/projects/project/session-a/tool-results/r1.txt",
		},
		{
			name:         "windows client path parsed on another host",
			provider:     parser.AgentClaude,
			sourceKey:    `C:\ProgramData\agent\projects\project\session-a.jsonl`,
			embeddedPath: `C:\ProgramData\agent\projects\project\session-a\tool-results\r1.txt`,
			caseMismatch: `c:\programdata\AGENT\projects\project\session-a\tool-results\r1.txt`,
		},
		{
			name:         "windows client path keeps exact lookup for iCodeMate",
			provider:     parser.AgentIcodemate,
			sourceKey:    `C:\ProgramData\agent\projects\project\session-a.jsonl`,
			embeddedPath: `C:\ProgramData\agent\projects\project\session-a\tool-results\r1.txt`,
			caseMismatch: `C:\PROGRAMDATA\agent\projects\project\session-a\tool-results\r1.txt`,
		},
		{
			name:         "windows client path folds case for Pi",
			provider:     parser.AgentPi,
			sourceKey:    `C:\ProgramData\agent\projects\project\session-a.jsonl`,
			embeddedPath: `C:\ProgramData\agent\projects\project\session-a\tool-results\r1.txt`,
			caseMismatch: `c:\programdata\AGENT\projects\project\session-a\tool-results\r1.txt`,
			foldsCase:    true,
		},
		{
			name:         "windows client path folds case for OMP",
			provider:     parser.AgentOMP,
			sourceKey:    `C:\ProgramData\agent\projects\project\session-a.jsonl`,
			embeddedPath: `C:\ProgramData\agent\projects\project\session-a\tool-results\r1.txt`,
			caseMismatch: `C:\PROGRAMDATA\agent\projects\project\session-a\tool-results\r1.txt`,
			foldsCase:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			manifest := parserTestManifest(t, tc.provider, tc.sourceKey, []rawsync.Entry{
				{
					Path: "project/session-a.jsonl", Type: "file", Length: transcriptObject.Length,
					Objects: []rawsync.ObjectRef{transcriptObject},
				},
				{
					Path: "project/session-a/tool-results/r1.txt", Type: "file", Length: sidecarObject.Length,
					Objects: []rawsync.ObjectRef{sidecarObject},
				},
			})
			paths := newStablePathMap(manifest, &Materialization{
				root: root,
				entries: map[string]string{
					"project/session-a.jsonl":               transcript,
					"project/session-a/tool-results/r1.txt": sidecar,
				},
			})

			resolved, ok := paths.resolve(tc.embeddedPath)
			require.True(t, ok,
				"an original client path embedded in a transcript must resolve to its materialized companion")
			assert.Equal(t, sidecar, resolved)
			resolved, ok = paths.resolve(tc.sourceKey)
			require.True(t, ok)
			assert.Equal(t, transcript, resolved)
			resolved, ok = paths.resolve(tc.caseMismatch)
			if tc.foldsCase {
				require.True(t, ok, "Pi-family Windows aliases resolve case-insensitively")
				assert.Equal(t, sidecar, resolved)
			} else {
				assert.False(t, ok, "non-Pi providers keep exact client path lookup")
			}

			// Aliases are lookup keys only: they must never become rewrite
			// targets for worker-local paths.
			assert.Equal(t, tc.sourceKey, paths.rewrite(transcript))
			assert.Equal(t, tc.embeddedPath, paths.rewrite(tc.embeddedPath))
		})
	}
}

// A source key directly under the filesystem root and declared root aliases
// are Pi-family replay inputs. Every other provider keeps the prior lexical
// derivation: no client root for "/project/...", and no declared aliases.
// The project's Claude planner never emits root aliases, but rawsync manifest
// validation accepts a valid externally supplied v2 manifest for any provider
// that carries them, so the Claude "declared root alias" row pins that the
// replay ignores such an alias rather than resolving through it.
func TestStablePathMapScopesFilesystemRootAndRootAliasesToPiFamily(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := filepath.Join(root, "project", "session-a.jsonl")
	sidecar := filepath.Join(root, "project", "session-a", "tool-results", "r1.txt")
	transcriptObject := objectRefForBytes(t, []byte("transcript"))
	sidecarObject := objectRefForBytes(t, []byte("sidecar"))

	for _, tc := range []struct {
		name        string
		sourceKey   string
		rootAliases []string
		// embedded is a client path to a companion; piOnly reports that only
		// Pi-family providers resolve it.
		embedded string
		piOnly   bool
		// skipClaude drops a Claude row that another test already owns.
		skipClaude bool
	}{
		{"filesystem-root source key", "/project/session-a.jsonl", nil, "/project/session-a/tool-results/r1.txt", false, false},
		{"declared root alias", "/srv/project/session-a.jsonl", []string{"/alias"}, "/alias/project/session-a/tool-results/r1.txt", true, false},
		// The derived client root resolving for Claude is owned by
		// TestStablePathMapResolvesOriginalClientPathAliases; the Pi and OMP
		// rows show declaring aliases does not displace it.
		{"derived client root", "/srv/project/session-a.jsonl", []string{"/alias"}, "/srv/project/session-a/tool-results/r1.txt", false, true},
	} {
		for _, provider := range []parser.AgentType{parser.AgentClaude, parser.AgentPi, parser.AgentOMP} {
			if tc.skipClaude && provider == parser.AgentClaude {
				continue
			}
			t.Run(tc.name+"/"+string(provider), func(t *testing.T) {
				t.Parallel()
				manifest := parserTestManifest(t, provider, tc.sourceKey, []rawsync.Entry{
					{
						Path: "project/session-a.jsonl", Type: "file", Length: transcriptObject.Length,
						Objects: []rawsync.ObjectRef{transcriptObject},
					},
					{
						Path: "project/session-a/tool-results/r1.txt", Type: "file", Length: sidecarObject.Length,
						Objects: []rawsync.ObjectRef{sidecarObject},
					},
				}, tc.rootAliases)
				paths := newStablePathMap(manifest, &Materialization{
					root: root,
					entries: map[string]string{
						"project/session-a.jsonl":               transcript,
						"project/session-a/tool-results/r1.txt": sidecar,
					},
				})

				resolved, ok := paths.resolve(tc.sourceKey)
				require.True(t, ok, "the manifest source key always resolves")
				assert.Equal(t, transcript, resolved)
				resolved, ok = paths.resolve(tc.embedded)
				wantOK := !tc.piOnly || provider != parser.AgentClaude
				assert.Equal(t, wantOK, ok, tc.embedded)
				if wantOK {
					assert.Equal(t, sidecar, resolved)
				}
			})
		}
	}
}

func TestStablePathMapSkipsClientAliasesWithoutEntrySuffix(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	session := filepath.Join(root, "session.jsonl")
	object := objectRefForBytes(t, []byte("session"))
	// A source key that does not end in any manifest entry carries no safe
	// client-root derivation, so no aliases may be invented for it.
	manifest := parserTestManifest(t, parser.AgentClaude, "claude:opaque-uuid", []rawsync.Entry{{
		Path: "session.jsonl", Type: "file", Length: object.Length,
		Objects: []rawsync.ObjectRef{object},
	}})
	paths := newStablePathMap(manifest, &Materialization{
		root: root, entries: map[string]string{"session.jsonl": session},
	})

	_, ok := paths.resolve("/srv/agent/projects/session.jsonl")
	assert.False(t, ok)
	assert.Equal(t, paths.prefix+"session.jsonl", paths.rewrite(session))
}

func TestProviderParserMatchesPlanEntriesAcrossEquivalentPathSpellings(t *testing.T) {
	t.Parallel()
	// Plan validation resolves symlinks while the materialization keeps its
	// original spelling, so the same regular file can carry two spellings.
	for _, tc := range []struct {
		name string
		// prepare builds one regular file reachable through an alternate
		// spelling and returns the materialization root, the manifest entry's
		// materialized path, and the plan-side path spelling.
		prepare func(t *testing.T, base string) (root, materializedPath, planPath string, ok bool)
	}{
		{
			name: "materialization root contains a symlinked directory",
			prepare: func(t *testing.T, base string) (string, string, string, bool) {
				t.Helper()

				realDir := filepath.Join(base, "real")
				if err := os.MkdirAll(realDir, 0o700); err != nil {
					return "", "", "", false
				}
				alias := filepath.Join(base, "alias")
				if err := os.Symlink(realDir, alias); err != nil {
					return "", "", "", false
				}
				materialized := filepath.Join(alias, "session.jsonl")
				if err := os.WriteFile(materialized, []byte("session"), 0o600); err != nil {
					return "", "", "", false
				}
				return alias, materialized, materialized, true
			},
		},
		{
			name: "plan entry reaches the materialized file through a symlink",
			prepare: func(t *testing.T, base string) (string, string, string, bool) {
				t.Helper()

				root := filepath.Join(base, "mat")
				if err := os.MkdirAll(root, 0o700); err != nil {
					return "", "", "", false
				}
				materialized := filepath.Join(root, "session.jsonl")
				if err := os.WriteFile(materialized, []byte("session"), 0o600); err != nil {
					return "", "", "", false
				}
				if err := os.Symlink(materialized, filepath.Join(root, "linked.jsonl")); err != nil {
					return "", "", "", false
				}
				return root, materialized, filepath.Join(root, "linked.jsonl"), true
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, materializedPath, planPath, ok := tc.prepare(t, t.TempDir())
			if !ok {
				t.Skipf("path aliasing unavailable on this platform")
			}
			stablePath := "/canonical/claude/session.jsonl"
			manifest := parserTestManifest(t, parser.AgentClaude, stablePath, []rawsync.Entry{{
				Path: "session.jsonl", Type: "file", Length: 7,
				Objects: []rawsync.ObjectRef{objectRefForBytes(t, []byte("session"))},
			}})
			provider := &providerParserFixture{
				root: root, localPath: materializedPath, planLocalPath: planPath,
			}
			dispatch, err := NewProviderParser(
				[]parser.ProviderFactory{&providerParserFixtureFactory{provider: provider}}, "hosted-worker",
			)
			require.NoError(t, err)

			parsed, err := dispatch.Parse(t.Context(), manifest, &Materialization{
				root: root, entries: map[string]string{"session.jsonl": materializedPath},
			})

			require.NoError(t, err,
				"the same regular file must match across equivalent path spellings")
			require.Len(t, parsed.Outcome.Results, 1)
			assert.Equal(t, stablePath, parsed.Outcome.Results[0].Result.Session.File.Path)
		})
	}
}

func TestProviderParserHostedParseMatchesLocalPersistedToolResults(t *testing.T) {
	t.Parallel()
	clientRoot := t.TempDir()
	projectDir := "demo-project"
	sessionID := "session-hosted"
	transcriptPath := filepath.Join(clientRoot, projectDir, sessionID+".jsonl")
	sidecarPath := filepath.Join(
		clientRoot, projectDir, sessionID, "tool-results", "r1.txt",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecarPath), 0o755))
	fullOutput := "hosted parity full output line 1\nhosted parity full output line 2\n"
	require.NoError(t, os.WriteFile(sidecarPath, []byte(fullOutput), 0o644))
	persistedNotice := "<persisted-output>\nOutput too large (48B). Full output saved to: " +
		sidecarPath + "\n</persisted-output>"
	transcript := strings.Join([]string{
		`{"type":"user","timestamp":"2026-08-13T12:00:00Z","uuid":"u1","sessionId":"` + sessionID + `","cwd":"/work/project","message":{"content":"run it"}}`,
		`{"type":"assistant","timestamp":"2026-08-13T12:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"` + sessionID + `","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make"}}]}}`,
		`{"type":"user","timestamp":"2026-08-13T12:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"` + sessionID + `","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + strconv.Quote(persistedNotice) + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + strconv.Quote(sidecarPath) + `,"persistedOutputSize":48}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(transcriptPath, []byte(transcript), 0o644))

	localProvider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots: []string{clientRoot}, Machine: "hosted-worker",
	})
	require.True(t, ok)
	sources, err := localProvider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	localOutcome, err := localProvider.Parse(t.Context(), parser.ParseRequest{
		Source: sources[0], Fingerprint: parser.SourceFingerprint{Key: transcriptPath},
		Machine: "hosted-worker",
	})
	require.NoError(t, err)
	require.Len(t, localOutcome.Results, 1)
	localMessages := localOutcome.Results[0].Result.Messages
	require.Len(t, localMessages, 3)
	localToolResults := localMessages[2].ToolResults
	require.Len(t, localToolResults, 1)
	assert.Equal(t, fullOutput, localToolResults[0].DecodedContent(),
		"local parse must resolve the persisted tool result from its sidecar")

	manifest, objects := manifestFromCapturePlan(t, parser.AgentClaude, localProvider, sources[0])
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: objects},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, hosted.Outcome.Results, 1)
	hostedMessages := hosted.Outcome.Results[0].Result.Messages
	require.Len(t, hostedMessages, 3)
	hostedToolResults := hostedMessages[2].ToolResults
	require.Len(t, hostedToolResults, 1)
	assert.Equal(t, localToolResults[0].ContentLength, hostedToolResults[0].ContentLength)
	assert.Equal(t, fullOutput, hostedToolResults[0].DecodedContent(),
		"materialized parse must resolve persisted tool results exactly like local parse")
	assert.Equal(t, localOutcome.Results[0].Result.Session.File.Path,
		hosted.Outcome.Results[0].Result.Session.File.Path,
		"the hosted session must keep the captured client path")
}

// manifestFromCapturePlan builds a canonical manifest from the provider-owned
// capture plan of one source, mirroring how the client producer materializes a
// generation: every planned file becomes one entry carrying its digest, size,
// and captured mod time.
func manifestFromCapturePlan(
	t *testing.T,
	agent parser.AgentType,
	provider parser.Provider,
	source parser.SourceRef,
) (rawsync.CanonicalManifest, map[rawsync.ObjectRef][]byte) {
	t.Helper()

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
	require.NoError(t, err)
	require.True(t, supported)
	return manifestFromPlan(t, agent, plan)
}

func manifestFromPlan(
	t *testing.T,
	agent parser.AgentType,
	plan parser.RawCapturePlan,
) (rawsync.CanonicalManifest, map[rawsync.ObjectRef][]byte) {
	t.Helper()

	entries := make([]rawsync.Entry, 0, len(plan.Entries))
	objects := make(map[rawsync.ObjectRef][]byte, len(plan.Entries))
	for _, entry := range plan.Entries {
		contents, err := os.ReadFile(entry.LocalPath)
		require.NoError(t, err)
		info, err := os.Stat(entry.LocalPath)
		require.NoError(t, err)
		object := objectRefForBytes(t, contents)
		objects[object] = contents
		entries = append(entries, rawsync.Entry{
			Path: entry.Path, Type: "file", Length: info.Size(),
			ModTimeNS: info.ModTime().UnixNano(),
			Objects:   []rawsync.ObjectRef{object},
		})
	}
	manifest := parserTestManifest(t, agent, plan.SourceKey, entries, plan.RootAliases)
	if plan.ParentOmitted {
		manifest = withParentOmitted(t, manifest)
	}
	return manifest, objects
}

func TestProviderParserHostedParseMatchesLocalBackgroundForkLineage(t *testing.T) {
	t.Parallel()
	clientRoot := t.TempDir()
	projectDir := filepath.Join(clientRoot, "demo-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	origLine := func(uuid, parent, ts, sessionID, kind, content string) string {
		parentJSON := "null"
		if parent != "" {
			parentJSON = strconv.Quote(parent)
		}
		kindField := ""
		if kind != "" {
			kindField = `"sessionKind":` + strconv.Quote(kind) + `,`
		}
		return `{"type":"user","uuid":` + strconv.Quote(uuid) + `,"parentUuid":` + parentJSON +
			`,"timestamp":"` + ts + `","sessionId":"` + sessionID + `",` + kindField +
			`"cwd":"/work/project","message":{"content":` + strconv.Quote(content) + `}}`
	}
	assistantLine := func(uuid, parent, ts, sessionID, kind, text string) string {
		kindField := ""
		if kind != "" {
			kindField = `"sessionKind":` + strconv.Quote(kind) + `,`
		}
		return `{"type":"assistant","uuid":` + strconv.Quote(uuid) + `,"parentUuid":` + strconv.Quote(parent) +
			`,"timestamp":"` + ts + `","sessionId":"` + sessionID + `",` + kindField +
			`"message":{"id":"msg_` + uuid + `","content":[{"type":"text","text":` + strconv.Quote(text) + `}]}}`
	}
	origContent := strings.Join([]string{
		origLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		assistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "first answer"),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		origLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		assistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "first answer"),
		origLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
		assistantLine("a2", "u2", "2026-01-01T11:00:05Z", "fork-2222", "bg", "continued answer"),
	}, "\n") + "\n"
	origPath := filepath.Join(projectDir, "orig-1111.jsonl")
	forkPath := filepath.Join(projectDir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(origPath, []byte(origContent), 0o644))
	require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o644))

	localProvider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots: []string{clientRoot}, Machine: "hosted-worker",
	})
	require.True(t, ok)
	sources, err := localProvider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	var forkSource parser.SourceRef
	for _, source := range sources {
		if strings.HasSuffix(source.Key, "fork-2222.jsonl") {
			forkSource = source
		}
	}
	require.NotEmpty(t, forkSource.Key)
	localOutcome, err := localProvider.Parse(t.Context(), parser.ParseRequest{
		Source: forkSource, Fingerprint: parser.SourceFingerprint{Key: forkPath},
		Machine: "hosted-worker",
	})
	require.NoError(t, err)
	require.Len(t, localOutcome.Results, 1)
	localSession := localOutcome.Results[0].Result.Session
	require.Equal(t, "orig-1111", localSession.ParentSessionID,
		"local parse must link the background fork to its parent")
	require.Len(t, localOutcome.Results[0].Result.Messages, 2,
		"local parse must trim the replayed prefix")

	manifest, objects := manifestFromCapturePlan(t, parser.AgentClaude, localProvider, forkSource)
	require.Len(t, manifest.Manifest.Entries, 2,
		"the fork generation must carry its lineage sibling transcript")
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: objects},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, hosted.Outcome.Results, 1)
	hostedResult := hosted.Outcome.Results[0].Result
	hostedSession := hostedResult.Session
	assert.Equal(t, localSession.ParentSessionID, hostedSession.ParentSessionID,
		"materialized parse must reproduce background-fork parent linkage")
	assert.Equal(t, localSession.RelationshipType, hostedSession.RelationshipType)
	assert.Equal(t, localSession.MessageCount, hostedSession.MessageCount)
	require.Len(t, hostedResult.Messages, 2,
		"materialized parse must trim the replayed prefix like local parse")
	for i := range hostedResult.Messages {
		assert.Equal(t, localOutcome.Results[0].Result.Messages[i].Content,
			hostedResult.Messages[i].Content)
		assert.Equal(t, localOutcome.Results[0].Result.Messages[i].Role,
			hostedResult.Messages[i].Role)
		assert.Equal(t, localOutcome.Results[0].Result.Messages[i].Timestamp,
			hostedResult.Messages[i].Timestamp)
	}
	assert.Equal(t, forkPath, hostedSession.File.Path,
		"the hosted session must keep the captured client path")
}

func TestProviderParserHostedParseMatchesLocalCodexForkLineage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		layout       string
		withIndex    bool
		parentLayout string
		shadowParent bool
		pageRootPath string
	}{
		{name: "sessions without session index", layout: "sessions"},
		{name: "sessions with session index", layout: "sessions", withIndex: true},
		{name: "archive without session index", layout: "archived_sessions"},
		{name: "archive with session index", layout: "archived_sessions", withIndex: true},
		{name: "parent in another home", layout: "sessions", parentLayout: "sessions", withIndex: true},
		{name: "parent in another archive", layout: "archived_sessions", parentLayout: "archived_sessions"},
		{name: "parent with custom roots", layout: "custom", parentLayout: "custom"},
		{name: "parent copies across roots", layout: "sessions", parentLayout: "sessions", shadowParent: true},
		{name: "page in nested root", layout: "sessions", pageRootPath: "other/custom", withIndex: true},
		{name: "page in nested sessions root", layout: "sessions", pageRootPath: "sessions/other/custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testProviderParserHostedCodexForkLineage(t, tc.layout, tc.withIndex, tc.parentLayout, tc.shadowParent, tc.pageRootPath)
		})
	}
}

func TestProviderParserHostedCodexAliasHomeMetadata(t *testing.T) {
	t.Parallel()
	const id = "11111111-1111-4111-8111-111111111111"
	type index struct {
		home   int
		id     string
		title  string
		minute int
	}
	for _, tc := range []struct {
		name    string
		indexes []index
		want    string
	}{
		{"newer alias", []index{{0, id, "Primary title", 1}, {1, id, "Alias title", 2}}, "Alias title"},
		{"newer primary", []index{{0, id, "Primary title", 2}, {1, id, "Alias title", 1}}, "Primary title"},
		{"merge indexes", []index{{0, id, "Primary title", 1}, {1, "other-session", "Unrelated title", 2}}, "Primary title"},
		{"sparse aliases with equal mtimes", []index{{2, id, "Earlier alias", 1}, {10, id, "Later alias", 1}}, "Later alias"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clientBase := t.TempDir()
			dirs := []string{filepath.Join(clientBase, "primary")}
			for i := 1; i <= tc.indexes[len(tc.indexes)-1].home; i++ {
				dirs = append(dirs, filepath.Join(clientBase, "alias-"+strconv.Itoa(i)))
			}
			root := filepath.Join(dirs[0], "sessions")
			rollout := filepath.Join(root, "2026", "09", "10", "rollout-2026-09-10T10-00-00-"+id+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(rollout), 0o700))
			require.NoError(t, os.WriteFile(rollout, []byte(testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(id, "/workspace/project", "codex_cli_rs", "2026-09-10T10:00:00Z"),
				testjsonl.CodexMsgJSON("user", "Session prompt", "2026-09-10T10:00:01Z"),
			)), 0o600))
			mtime := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(rollout, mtime, mtime))
			for _, idx := range tc.indexes {
				require.NoError(t, os.MkdirAll(dirs[idx.home], 0o700))
				indexPath := filepath.Join(dirs[idx.home], parser.CodexSessionIndexFilename)
				require.NoError(t, os.WriteFile(indexPath, []byte(fmt.Sprintf(
					"{\"id\":%q,\"thread_name\":%q}\n", idx.id, idx.title,
				)), 0o600))
				indexMtime := mtime.Add(time.Duration(idx.minute) * time.Minute)
				require.NoError(t, os.Chtimes(indexPath, indexMtime, indexMtime))
			}
			provider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{
				Roots: []string{root}, MetadataDirs: map[string][]string{root: dirs},
			})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			assert.Equal(t, tc.want, local.Results[0].Result.Session.SessionName)
			manifest, objects := manifestFromCapturePlan(t, parser.AgentCodex, provider, sources[0])
			materialized, err := (Materializer{
				Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
			}).Materialize(t.Context(), manifest)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
			dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
			require.NoError(t, err)

			hosted, err := dispatch.Parse(t.Context(), manifest, materialized)

			require.NoError(t, err)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, tc.want, hosted.Outcome.Results[0].Result.Session.SessionName)
			assert.Equal(t, local.Results[0].Result.Session.File.Mtime, hosted.Outcome.Results[0].Result.Session.File.Mtime)
		})
	}
}

func TestProviderParserHostedCodexOrphanPreservesHistory(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	path := filepath.Join(root, "2026", "01", "01", "rollout-2026-01-01T10-00-00-"+childID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	content := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/workspace/project", "codex_cli_rs", "2026-01-01T10:00:00Z"),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "child-turn", "2026-01-01T10:00:01Z"),
		testjsonl.CodexMsgJSON("user", "child task", "2026-01-01T10:00:01Z"),
		testjsonl.CodexMsgJSON("assistant", "child answer", "2026-01-01T10:00:02Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	provider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentCodex, provider, sources[0])
	materialized, err := (Materializer{
		Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)
	require.NoError(t, err)
	require.Len(t, hosted.Outcome.Results, 1)
	result := hosted.Outcome.Results[0]
	assert.Equal(t, parser.DataVersionNeedsRetry, result.DataVersion)
	require.Len(t, result.Result.Messages, 2)
	assert.Equal(t, "child task", result.Result.Messages[0].Content)
	assert.Equal(t, "child answer", result.Result.Messages[1].Content)
}

func testProviderParserHostedCodexForkLineage(
	t *testing.T,
	layout string,
	withIndex bool,
	parentLayout string,
	shadowParent bool,
	pageRootPath string,
) {
	t.Helper()

	clientBase := t.TempDir()
	clientRoot := filepath.Join(clientBase, layout)
	parentRoot := clientRoot
	roots := []string{clientRoot}
	if parentLayout != "" {
		parentRoot = filepath.Join(t.TempDir(), parentLayout)
		roots = append([]string{parentRoot}, roots...)
	} else {
		parentLayout = layout
	}
	const parentID = "11111111-1111-4111-8111-111111111111"
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentTurnID = "parent-turn"
	const pageID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const childTurnID = "child-turn"
	parentPath := filepath.Join(parentRoot,
		"rollout-2026-09-08T10-00-00-"+parentID+".jsonl")
	childPath := filepath.Join(clientRoot,
		"rollout-2026-09-09T10-00-00-"+childID+".jsonl")
	if parentLayout == "sessions" {
		parentPath = filepath.Join(parentRoot, "2026", "09", "08", filepath.Base(parentPath))
	}
	if layout == "sessions" {
		childPath = filepath.Join(clientRoot, "2026", "09", "09", filepath.Base(childPath))
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(parentPath), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(childPath), 0o755))
	require.NoError(t, os.WriteFile(parentPath, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/work/project", "codex_cli_rs", "2026-09-08T10:00:00Z"),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, "2026-09-08T10:00:01Z"),
	)), 0o600))
	pageRoot := parentRoot
	if shadowParent {
		pageRoot = clientRoot
	}
	if pageRootPath != "" {
		pageRoot = filepath.Join(clientBase, filepath.FromSlash(pageRootPath))
		roots = append(roots, pageRoot)
	}
	pagePath := filepath.Join(pageRoot,
		"rollout-2026-09-09T09-00-00-"+parentID+"_"+pageID+".jsonl")
	if parentLayout == "sessions" {
		pagePath = filepath.Join(pageRoot, "2026", "09", "09", filepath.Base(pagePath))
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(pagePath), 0o755))
	require.NoError(t, os.WriteFile(pagePath, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaWithFieldsJSON(parentID, "/work/project", "codex_cli_rs", "2026-09-09T09:00:00Z", map[string]any{
			"history_mode": "paginated",
			"history_base": map[string]any{"thread_id": parentID, "end_ordinal_exclusive": 3},
		}),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "page-turn", "2026-09-09T09:00:01Z"),
	)), 0o600))
	// An overlapping flat root must not capture the same page twice.
	roots = append(roots, filepath.Dir(pagePath))
	childLines := []string{
		testjsonl.CodexForkedSessionMetaJSON(
			childID, parentID, "/work/project", "codex_cli_rs", "2026-09-09T10:00:00Z",
		),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", parentTurnID, "2026-09-09T10:00:01Z"),
		testjsonl.CodexMsgJSON("user", "replayed parent task", "2026-09-09T10:00:02Z"),
		testjsonl.CodexMsgJSON("assistant", "replayed parent answer", "2026-09-09T10:00:03Z"),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "page-turn", "2026-09-09T10:00:04Z"),
		testjsonl.CodexMsgJSON("user", "replayed page task", "2026-09-09T10:00:05Z"),
		testjsonl.CodexMsgJSON("assistant", "replayed page answer", "2026-09-09T10:00:06Z"),
		testjsonl.CodexTokenCountJSON("2026-09-09T10:00:07Z", 50000, 9000, 0),
	}
	if shadowParent {
		// The child also replays the shadow parent copy's turn, so dropping
		// either copy from capture leaks replayed messages into the child.
		childLines = append(childLines,
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "other-parent-turn", "2026-09-09T10:00:08Z"),
			testjsonl.CodexMsgJSON("user", "replayed other parent task", "2026-09-09T10:00:09Z"),
			testjsonl.CodexMsgJSON("assistant", "replayed other parent answer", "2026-09-09T10:00:10Z"),
		)
	}
	childLines = append(childLines,
		testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", childTurnID, "2026-09-09T10:01:00Z"),
		testjsonl.CodexMsgJSON("user", "child task", "2026-09-09T10:01:01Z"),
		testjsonl.CodexMsgJSON("assistant", "child answer", "2026-09-09T10:01:02Z"),
		testjsonl.CodexTokenCountJSON("2026-09-09T10:01:03Z", 10000, 500, 0),
	)
	require.NoError(t, os.WriteFile(childPath, []byte(testjsonl.JoinJSONL(childLines...)), 0o600))
	if shadowParent {
		// The same parent filename in a later configured root carries different
		// turns. Capture must retain both copies, just like local parsing.
		shadowPath := filepath.Join(filepath.Dir(childPath), filepath.Base(parentPath))
		require.NoError(t, os.WriteFile(shadowPath, []byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(parentID, "/work/project", "codex_cli_rs", "2026-09-08T10:00:00Z"),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5.4", "other-parent-turn", "2026-09-08T10:00:01Z"),
		)), 0o600))
	}
	if withIndex {
		require.NoError(t, os.WriteFile(
			filepath.Join(clientBase, parser.CodexSessionIndexFilename),
			[]byte(`{"id":"`+childID+`","thread_name":"Hosted fork","updated_at":"2026-09-09T10:02:00Z"}`+"\n"),
			0o600,
		))
	}

	localProvider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: roots, Machine: "hosted-worker",
	})
	require.True(t, ok)
	childSource, found, err := localProvider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~codex:" + childID,
	})
	require.NoError(t, err)
	require.True(t, found)
	localOutcome, err := localProvider.Parse(t.Context(), parser.ParseRequest{Source: childSource})
	require.NoError(t, err)
	require.Len(t, localOutcome.Results, 1)
	require.Len(t, localOutcome.Results[0].Result.Messages, 2)
	assert.Equal(t, 500, localOutcome.Results[0].Result.Session.TotalOutputTokens)
	assert.Equal(t, parser.DataVersionCurrent, localOutcome.Results[0].DataVersion)

	manifest, objects := manifestFromCapturePlan(
		t, parser.AgentCodex, localProvider, childSource,
	)
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: objects},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, hosted.Outcome.Results, 1)
	hostedResult := hosted.Outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, hostedResult.DataVersion)
	assert.Empty(t, hostedResult.RetryReason)
	assert.Equal(t, localOutcome.Results[0].Result.Session.ParentSessionID,
		hostedResult.Result.Session.ParentSessionID,
	)
	assert.Equal(t, localOutcome.Results[0].Result.Session.SessionName,
		hostedResult.Result.Session.SessionName,
		"the parent-side session index must remain visible from the sessions root",
	)
	if withIndex {
		assert.Equal(t, "Hosted fork", hostedResult.Result.Session.SessionName)
	} else {
		assert.Empty(t, hostedResult.Result.Session.SessionName)
	}
	require.Len(t, hostedResult.Result.Messages, 2)
	assert.Equal(t, "child task", hostedResult.Result.Messages[0].Content)
	assert.Equal(t, "child answer", hostedResult.Result.Messages[1].Content)
	assert.Equal(t, 500, hostedResult.Result.Session.TotalOutputTokens)
}

func TestProviderParserRejectsMiskeyedCodexManifest(t *testing.T) {
	t.Parallel()
	clientRoot := t.TempDir()
	const sourceID = "11111111-1111-4111-8111-111111111111"
	const wrongID = "22222222-2222-4222-8222-222222222222"
	sourcePath := filepath.Join(clientRoot,
		"rollout-2026-09-09T10-00-00-"+sourceID+".jsonl")
	contents := []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(
		sourceID, "/work/project", "codex_cli_rs", "2026-09-09T10:00:00Z",
	)))
	require.NoError(t, os.WriteFile(sourcePath, contents, 0o600))
	provider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{clientRoot},
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentCodex, provider, sources[0])
	manifest = parserTestManifest(
		t, parser.AgentCodex, parser.CodexSourceKey(parser.AgentCodex, wrongID),
		manifest.Manifest.Entries,
	)
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: objects},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	_, err = dispatch.Parse(t.Context(), manifest, materialized)

	require.Error(t, err)
	require.ErrorIs(t, err, rawsync.ErrInvalid)
	assert.Contains(t, err.Error(), "manifest matched 0 provider sources")
	assert.NotContains(t, err.Error(), materialized.Root())
}

func TestProviderParserRejectsMiskeyedDatabaseManifest(t *testing.T) {
	t.Parallel()
	clientRoot := t.TempDir()
	contents := forgeSnapshotFixture(t, map[string]string{
		"conv-001": "2026-05-02 09:58:15",
	})
	require.NoError(t, os.WriteFile(
		filepath.Join(clientRoot, parser.ForgeDBFilename), contents, 0o600,
	))
	provider, ok := parser.NewProvider(parser.AgentForge, parser.ProviderConfig{
		Roots: []string{clientRoot},
	})
	require.True(t, ok)
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, discovery.Sources, 1)
	manifest, objects := manifestFromCapturePlan(
		t, parser.AgentForge, provider, discovery.Sources[0],
	)
	manifest = parserTestManifest(
		t, parser.AgentForge, parser.PiebaldDBFilename, manifest.Manifest.Entries,
	)
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: objects},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	_, err = dispatch.Parse(t.Context(), manifest, materialized)

	require.Error(t, err)
	require.ErrorIs(t, err, rawsync.ErrInvalid)
	assert.Contains(t, err.Error(), "manifest matched 0 provider sources")
	assert.NotContains(t, err.Error(), materialized.Root())
}

func TestProviderParserMatchSelectsPrimarySourceWhenSiblingPlansShareEntries(t *testing.T) {
	t.Parallel()
	clientRoot := t.TempDir()
	projectDir := filepath.Join(clientRoot, "demo-project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	line := func(kind, uuid, parent, ts, sessionID, mark, content string) string {
		parentJSON := "null"
		if parent != "" {
			parentJSON = strconv.Quote(parent)
		}
		markField := ""
		if mark != "" {
			markField = `"sessionKind":` + strconv.Quote(mark) + `,`
		}
		role := "user"
		body := `"message":{"content":` + strconv.Quote(content) + `}`
		if kind == "assistant" {
			role = "assistant"
			body = `"message":{"id":"msg_` + uuid + `","content":[{"type":"text","text":` +
				strconv.Quote(content) + `}]}`
		}
		return `{"type":"` + role + `","uuid":` + strconv.Quote(uuid) + `,"parentUuid":` + parentJSON +
			`,"timestamp":"` + ts + `","sessionId":"` + sessionID + `",` + markField + body + `}`
	}
	chain := func(sessionID string, ownQuestion, ownAnswer string) string {
		return strings.Join([]string{
			line("user", "u1", "", "2026-01-01T10:00:00Z", sessionID, "bg", "first question"),
			line("assistant", "a1", "u1", "2026-01-01T10:00:05Z", sessionID, "bg", "first answer"),
			line("user", "u2", "a1", "2026-01-01T11:00:00Z", sessionID, "bg", ownQuestion),
			line("assistant", "a2", "u2", "2026-01-01T11:00:05Z", sessionID, "bg", ownAnswer),
		}, "\n") + "\n"
	}
	// A chained background fork: fork-2222 and fork-3333 are both bg-marked
	// and share one root uuid, so each one's capture plan carries the other as
	// an appendable lineage input and both plans cover the same entry set.
	require.NoError(t, os.WriteFile(
		filepath.Join(projectDir, "fork-2222.jsonl"),
		[]byte(chain("fork-2222", "continued question", "continued answer")), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(projectDir, "fork-3333.jsonl"),
		[]byte(chain("fork-3333", "later question", "later answer")), 0o644,
	))

	localProvider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots: []string{clientRoot}, Machine: "hosted-worker",
	})
	require.True(t, ok)
	sources, err := localProvider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	var primary parser.SourceRef
	for _, source := range sources {
		if strings.HasSuffix(source.Key, "fork-2222.jsonl") {
			primary = source
		}
	}
	require.NotEmpty(t, primary.Key)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentClaude, localProvider, primary)
	require.Len(t, manifest.Manifest.Entries, 2)
	materialized, err := (Materializer{
		Store:   &materializerStore{objects: objects},
		BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err,
		"shared sibling entries must not make source matching ambiguous")
	require.Len(t, hosted.Outcome.Results, 1)
	assert.True(t, strings.HasSuffix(
		hosted.Outcome.Results[0].Result.Session.File.Path, "fork-2222.jsonl"),
		"the manifest's primary transcript must be the parsed source")
	assert.Equal(t, "fork-2222", hosted.Outcome.Results[0].Result.Session.ID)
}

// TestProviderParserRejectsProviderWithoutRawCaptureSupportBeforeDiscovery
// pins that a registered factory which does not advertise
// RawCapture.Support is rejected before the provider is constructed or its
// discovery runs: unsupported providers would otherwise fall back to their
// ordinary normalized discovery over untrusted materialized data.
func TestProviderParserRejectsProviderWithoutRawCaptureSupportBeforeDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	localPath := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("session"), 0o400))
	manifest := parserTestManifest(t, parser.AgentClaude, "/canonical/claude/session.jsonl", []rawsync.Entry{{
		Path: "session.jsonl", Type: "file", Length: 7,
		Objects: []rawsync.ObjectRef{objectRefForBytes(t, []byte("session"))},
	}})
	factory := &unsupportedRawCaptureFactory{provider: &unsupportedRawCaptureProvider{}}
	dispatch, err := NewProviderParser([]parser.ProviderFactory{factory}, "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, &Materialization{
		root: root, entries: map[string]string{"session.jsonl": localPath},
	})

	require.Error(t, err)
	require.ErrorIs(t, err, rawsync.ErrInvalid)
	assert.Contains(t, err.Error(), parser.ProviderFeatureRawCapture)
	assert.False(t, parsed.Tombstone)
	assert.Empty(t, parsed.Outcome.Results)
	assert.False(t, factory.constructed,
		"an unsupported provider must be rejected before construction")
	assert.False(t, factory.provider.discoverInvoked,
		"an unsupported provider must be rejected before discovery runs")
}

func TestProviderParserHandlesTombstoneWithoutInvokingProvider(t *testing.T) {
	t.Parallel()
	identity, err := rawsync.NewAuthIdentity("tenant-a", "device-a")
	require.NoError(t, err)
	manifest, err := rawsync.ValidateAndCanonicalize(identity, rawsync.Manifest{
		SchemaVersion:    rawsync.ManifestSchemaVersion,
		Provider:         parser.AgentClaude,
		ConfiguredRootID: "root-a",
		SourceKey:        "/canonical/claude/session.jsonl",
		CaptureID:        "capture-a",
		CapturedAt:       time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC),
		Kind:             rawsync.ManifestTombstone,
	}, rawsync.DefaultManifestLimits())
	require.NoError(t, err)
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, nil)
	require.NoError(t, err)
	assert.True(t, parsed.Tombstone)
	assert.Empty(t, parsed.Outcome.Results)
}

type providerParserFixtureFactory struct {
	provider *providerParserFixture
	config   parser.ProviderConfig
}

func (f *providerParserFixtureFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentClaude}
}

func (f *providerParserFixtureFactory) Capabilities() parser.Capabilities {
	return providerParserCapabilities()
}

func (f *providerParserFixtureFactory) NewProvider(config parser.ProviderConfig) parser.Provider {
	f.config = config
	return f.provider
}

type providerParserFixture struct {
	parser.Provider
	root          string
	localPath     string
	planLocalPath string
	request       parser.ParseRequest
}

func (p *providerParserFixture) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentClaude}
}

func (p *providerParserFixture) Capabilities() parser.Capabilities {
	return providerParserCapabilities()
}

func (p *providerParserFixture) Discover(context.Context) ([]parser.SourceRef, error) {
	return []parser.SourceRef{{
		Provider:       parser.AgentClaude,
		ConfiguredRoot: p.root,
		Key:            p.localPath,
		DisplayPath:    p.localPath,
		FingerprintKey: p.localPath,
	}}, nil
}

func (p *providerParserFixture) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(parser.SourceRef) error,
) (bool, error) {
	sources, err := p.Discover(ctx)
	if err != nil {
		return false, err
	}
	for _, source := range sources {
		if err := yield(source); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (p *providerParserFixture) PlanRawCapture(
	_ context.Context,
	_ parser.SourceRef,
) (parser.RawCapturePlan, error) {
	planPath := p.planLocalPath
	if planPath == "" {
		planPath = p.localPath
	}
	return parser.RawCapturePlan{
		ConfiguredRoot: p.root,
		CaptureRoot:    p.root,
		SourceKey:      p.localPath,
		Entries: []parser.RawCaptureEntry{{
			Path: "session.jsonl", LocalPath: planPath, Appendable: true,
		}},
	}, nil
}

func (p *providerParserFixture) Fingerprint(
	_ context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{Key: source.FingerprintKey, Size: 7}, nil
}

func (p *providerParserFixture) Parse(
	_ context.Context,
	request parser.ParseRequest,
) (parser.ParseOutcome, error) {
	p.request = request
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
			Session: parser.ParsedSession{File: parser.FileInfo{Path: p.localPath}},
		}}},
		ResultSetComplete: true,
	}, nil
}

func providerParserCapabilities() parser.Capabilities {
	return parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{
		Support:  parser.CapabilitySupported,
		Shape:    parser.RawCaptureShapeFiles,
		Append:   parser.RawCaptureAppendOne,
		Snapshot: parser.RawCaptureSnapshotNone,
	}}
}

// unsupportedRawCaptureFactory is registered for Claude but advertises no
// raw-capture support, recording whether construction ever happened.
type unsupportedRawCaptureFactory struct {
	provider    *unsupportedRawCaptureProvider
	constructed bool
}

func (f *unsupportedRawCaptureFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentClaude}
}

func (f *unsupportedRawCaptureFactory) Capabilities() parser.Capabilities {
	capabilities := providerParserCapabilities()
	capabilities.RawCapture.Support = parser.CapabilityUnsupported
	return capabilities
}

func (f *unsupportedRawCaptureFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	f.constructed = true
	return f.provider
}

// unsupportedRawCaptureProvider records any discovery invocation and fails
// if its unsupported discovery surface is ever reached.
type unsupportedRawCaptureProvider struct {
	parser.Provider
	discoverInvoked bool
}

func (p *unsupportedRawCaptureProvider) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentClaude}
}

func (p *unsupportedRawCaptureProvider) Capabilities() parser.Capabilities {
	return parser.Capabilities{}
}

func (p *unsupportedRawCaptureProvider) DiscoverRawCaptureSourcesEach(
	context.Context, func(parser.SourceRef) error,
) (bool, error) {
	p.discoverInvoked = true
	return false, errors.New("unsupported raw-capture discovery must never run")
}

type projectPolicyProbingFactory struct {
	provider *projectPolicyProbingFixture
}

func (f *projectPolicyProbingFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentClaude}
}

func (f *projectPolicyProbingFactory) Capabilities() parser.Capabilities {
	return providerParserCapabilities()
}

func (f *projectPolicyProbingFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	return f.provider
}

// projectPolicyProbingFixture answers project attribution through the same
// context-honoring helper providers use, at both hosted seams: raw-capture
// discovery and the parse itself.
type projectPolicyProbingFixture struct {
	parser.Provider
	root             string
	localPath        string
	hostileCwd       string
	discoveryProject string
	parseProject     string
}

func (p *projectPolicyProbingFixture) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentClaude}
}

func (p *projectPolicyProbingFixture) Capabilities() parser.Capabilities {
	return providerParserCapabilities()
}

func (p *projectPolicyProbingFixture) DiscoverRawCaptureSourcesEach(
	ctx context.Context,
	yield func(parser.SourceRef) error,
) (bool, error) {
	p.discoveryProject = parser.ExtractProjectFromCwdWithBranchContext(
		ctx, p.hostileCwd, "",
	)
	return true, yield(parser.SourceRef{
		Provider:       parser.AgentClaude,
		ConfiguredRoot: p.root,
		Key:            p.localPath,
		DisplayPath:    p.localPath,
		FingerprintKey: p.localPath,
	})
}

func (p *projectPolicyProbingFixture) PlanRawCapture(
	_ context.Context,
	_ parser.SourceRef,
) (parser.RawCapturePlan, error) {
	return parser.RawCapturePlan{
		ConfiguredRoot: p.root,
		CaptureRoot:    p.root,
		SourceKey:      p.localPath,
		Entries: []parser.RawCaptureEntry{{
			Path: "session.jsonl", LocalPath: p.localPath, Appendable: true,
		}},
	}, nil
}

func (p *projectPolicyProbingFixture) Fingerprint(
	_ context.Context,
	source parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{Key: source.FingerprintKey, Size: 7}, nil
}

func (p *projectPolicyProbingFixture) Parse(
	ctx context.Context,
	_ parser.ParseRequest,
) (parser.ParseOutcome, error) {
	p.parseProject = parser.ExtractProjectFromCwdWithBranchContext(
		ctx, p.hostileCwd, "",
	)
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
			Session: parser.ParsedSession{
				File:    parser.FileInfo{Path: p.localPath},
				Project: p.parseProject,
			},
		}}},
		ResultSetComplete: true,
	}, nil
}

// withParentOmitted re-canonicalizes manifest as a capture that recorded its
// transcript's parent as omitted.
func withParentOmitted(t *testing.T, manifest rawsync.CanonicalManifest) rawsync.CanonicalManifest {
	t.Helper()
	declared := manifest.Manifest
	declared.ParentOmitted = true
	declared.SchemaVersion = rawsync.ManifestVersionFor(declared.RootAliases, true)
	omitted, err := rawsync.ValidateAndCanonicalize(manifest.Identity, declared, rawsync.DefaultManifestLimits())
	require.NoError(t, err)
	return omitted
}

func parserTestManifest(
	t *testing.T,
	provider parser.AgentType,
	sourceKey string,
	entries []rawsync.Entry,
	rootAliases ...[]string,
) rawsync.CanonicalManifest {
	t.Helper()
	var aliases []string
	if len(rootAliases) != 0 {
		aliases = rootAliases[0]
	}
	identity, err := rawsync.NewAuthIdentity("tenant-a", "device-a")
	require.NoError(t, err)
	manifest, err := rawsync.ValidateAndCanonicalize(identity, rawsync.Manifest{
		SchemaVersion:    rawsync.ManifestVersionFor(aliases, false),
		Provider:         provider,
		ConfiguredRootID: "root-a",
		SourceKey:        sourceKey,
		CaptureID:        "capture-a",
		CapturedAt:       time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC),
		Kind:             rawsync.ManifestSnapshot,
		Entries:          entries,
		RootAliases:      aliases,
	}, rawsync.DefaultManifestLimits())
	require.NoError(t, err)
	return manifest
}

func TestProviderParserParsesEveryForgeSessionFromMaterializedSnapshot(t *testing.T) {
	t.Parallel()
	dbBytes := forgeSnapshotFixture(t, map[string]string{
		"conv-001": "2026-05-02 09:58:15",
		"conv-002": "2026-05-03 09:58:15",
	})
	dbRef := objectRefForBytes(t, dbBytes)
	sourceModTime := time.Date(2026, 8, 13, 11, 0, 0, 987654321, time.UTC)
	manifest := parserTestManifest(t, parser.AgentForge, parser.ForgeDBFilename, []rawsync.Entry{{
		Path:      parser.ForgeDBFilename,
		Type:      "file",
		Length:    int64(len(dbBytes)),
		ModTimeNS: sourceModTime.UnixNano(),
		Objects:   []rawsync.ObjectRef{dbRef},
	}})
	store := &materializerStore{objects: map[rawsync.ObjectRef][]byte{dbRef: dbBytes}}
	materializationBase := filepath.Join(t.TempDir(), "hosted#worker")
	require.NoError(t, os.Mkdir(materializationBase, 0o700))
	materialized, err := (Materializer{
		Store: store, BaseDir: materializationBase, MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	defer func() { require.NoError(t, materialized.Cleanup()) }()
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	assert.False(t, parsed.Tombstone)
	require.Len(t, parsed.Outcome.Results, 2)
	assert.True(t, parsed.Outcome.ResultSetComplete)
	assert.True(t, parsed.Outcome.ForceReplace)
	assert.Empty(t, parsed.Outcome.SourceErrors)
	first := parsed.Outcome.Results[0].Result
	second := parsed.Outcome.Results[1].Result
	assert.Equal(t, "forge:conv-001", first.Session.ID)
	assert.Equal(t, "forge:conv-002", second.Session.ID)
	assert.Equal(t, parser.AgentForge, first.Session.Agent)
	assert.Equal(t, parser.ForgeDBFilename+"#conv-001", first.Session.File.Path,
		"each logical session must keep a stable per-session virtual identity")
	assert.Equal(t, parser.ForgeDBFilename+"#conv-002", second.Session.File.Path)
	assert.NotContains(t, first.Session.File.Path, materialized.Root())
	assert.Equal(t, int(2), first.Session.MessageCount)
	assert.Equal(t, int(2), second.Session.MessageCount)
	assert.Equal(t, time.Date(2026, 5, 2, 10, 0, 16, 848497543, time.UTC).UnixNano(),
		first.Session.File.Mtime,
		"database-derived session timestamps must stay source-derived")
	assert.Equal(t, time.Date(2026, 5, 3, 10, 0o0, 16, 848497543, time.UTC).UnixNano(),
		second.Session.File.Mtime)
	assert.NotEqual(t, sourceModTime.UnixNano(), first.Session.File.Mtime)
}

func TestProviderParserHandlesEmptyForgeSnapshot(t *testing.T) {
	t.Parallel()
	dbBytes := forgeSnapshotFixture(t, nil)
	dbRef := objectRefForBytes(t, dbBytes)
	manifest := parserTestManifest(t, parser.AgentForge, parser.ForgeDBFilename, []rawsync.Entry{{
		Path:    parser.ForgeDBFilename,
		Type:    "file",
		Length:  int64(len(dbBytes)),
		Objects: []rawsync.ObjectRef{dbRef},
	}})
	store := &materializerStore{objects: map[rawsync.ObjectRef][]byte{dbRef: dbBytes}}
	materialized, err := (Materializer{
		Store: store, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	defer func() { require.NoError(t, materialized.Cleanup()) }()
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	parsed, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	assert.False(t, parsed.Tombstone)
	assert.Empty(t, parsed.Outcome.Results)
	assert.True(t, parsed.Outcome.ResultSetComplete)
	assert.True(t, parsed.Outcome.ForceReplace)
	assert.Equal(t, parser.SkipNoSession, parsed.Outcome.SkipReason)
}

func TestProviderParserPreservesCrushProjectAndArchivePolicy(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "external-crush-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	dbPath := filepath.Join(dataDir, parser.CrushDBName)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY, parent_session_id TEXT, title TEXT NOT NULL,
			message_count INTEGER NOT NULL DEFAULT 0,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			cost REAL NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL, created_at INTEGER NOT NULL
		);
		CREATE TABLE messages (
			id TEXT PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL,
			parts TEXT NOT NULL DEFAULT '[]', model TEXT,
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
		);
		INSERT INTO sessions (id, title, updated_at, created_at)
		VALUES ('session-1', 'Hosted Crush', 1789093626, 1789093626);
		INSERT INTO messages (id, session_id, role, parts, created_at, updated_at)
		VALUES ('message-1', 'session-1', 'user',
			'[{"type":"text","data":{"text":"hello"}}]', 1789093626, 1789093626);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	projectDir := filepath.Join(t.TempDir(), "client-project")
	registryDir := t.TempDir()
	registry := fmt.Sprintf(`{"projects":[{"path":%q,"data_dir":%q}]}`,
		filepath.ToSlash(projectDir), filepath.ToSlash(dataDir))
	require.NoError(t, os.WriteFile(
		filepath.Join(registryDir, parser.CrushProjectsFileName),
		[]byte(registry), 0o600,
	))
	provider, ok := parser.NewProvider(parser.AgentCrush, parser.ProviderConfig{
		Roots: []string{registryDir}, Machine: "hosted-worker",
	})
	require.True(t, ok)
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, discovery.Sources, 1)
	manifest, objects := manifestFromCapturePlan(
		t, parser.AgentCrush, provider, discovery.Sources[0],
	)
	materialized, err := (Materializer{
		Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(),
		MaxTotalBytes: 1 << 20,
	}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)

	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)

	require.NoError(t, err)
	require.Len(t, hosted.Outcome.Results, 1)
	session := hosted.Outcome.Results[0].Result.Session
	assert.Equal(t, projectDir, session.Cwd)
	assert.Equal(t, "client_project", session.Project)
	assert.NotContains(t, session.Cwd, materialized.Root())
	assert.False(t, hosted.Outcome.ForceReplace,
		"a Crush snapshot must not replace archived session membership")
	assert.True(t, hosted.ReplaceSessionContent)

	// Crush's session service physically deletes messages and the session row.
	// Recapture that source, including the final empty database.
	db, err = sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `INSERT INTO sessions (id, title, updated_at, created_at)
		VALUES ('session-2', 'Second session', 1789093626, 1789093626)`)
	require.NoError(t, err)
	for _, remaining := range []int{2, 1, 0} {
		if remaining < 2 {
			id := fmt.Sprintf("session-%d", remaining+1)
			_, err = db.ExecContext(t.Context(), "DELETE FROM messages WHERE session_id = ?", id)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "DELETE FROM sessions WHERE id = ?", id)
			require.NoError(t, err)
		}
		if remaining == 1 {
			_, err = db.ExecContext(t.Context(), `UPDATE messages SET parts =
				'[{"type":"text","data":{"text":"updated"}}]' WHERE id = 'message-1'`)
			require.NoError(t, err)
		}
		manifest, objects := manifestFromCapturePlan(t, parser.AgentCrush, provider, discovery.Sources[0])
		snapshot, err := (Materializer{
			Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(),
			MaxTotalBytes: 1 << 20,
		}).Materialize(t.Context(), manifest)
		require.NoError(t, err)
		parsed, err := dispatch.Parse(t.Context(), manifest, snapshot)
		require.NoError(t, err)
		require.Len(t, parsed.Outcome.Results, remaining)
		assert.False(t, parsed.Tombstone)
		assert.True(t, parsed.Outcome.ResultSetComplete)
		assert.False(t, parsed.Outcome.ForceReplace,
			"missing source sessions must not request archive deletion")
		assert.Equal(t, remaining > 0, parsed.ReplaceSessionContent)
		if remaining > 0 {
			assert.Equal(t, "crush:session-1", parsed.Outcome.Results[0].Result.Session.ID)
			wantContent := "hello"
			if remaining == 1 {
				wantContent = "updated"
			}
			require.Len(t, parsed.Outcome.Results[0].Result.Messages, 1)
			assert.Equal(t, wantContent, parsed.Outcome.Results[0].Result.Messages[0].Content)
		}
		require.NoError(t, snapshot.Cleanup())
	}
}

// forgeSnapshotFixture writes a real Forge SQLite store carrying one
// conversation per supplied session ID mapped to its created_at timestamp.
func forgeSnapshotFixture(t *testing.T, conversations map[string]string) []byte {
	t.Helper()
	return forgeSnapshotFixtureWithCwd(t, conversations, "/srv/agent/project")
}

// forgeSnapshotFixtureWithCwd writes a real Forge SQLite store whose recorded
// system working directory is cwd.
func forgeSnapshotFixtureWithCwd(
	t *testing.T, conversations map[string]string, cwd string,
) []byte {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), parser.ForgeDBFilename)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE conversations (
		conversation_id TEXT PRIMARY KEY NOT NULL,
		title TEXT,
		workspace_id BIGINT NOT NULL,
		context TEXT,
		created_at TIMESTAMP NOT NULL,
		updated_at TIMESTAMP,
		metrics TEXT
	)`)
	require.NoError(t, err)
	ids := make([]string, 0, len(conversations))
	for id := range conversations {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		updatedAt := strings.Replace(conversations[id], "09:58:15", "10:00:16.848497543", 1)
		systemInformation := "<system_information>\n<current_working_directory>" +
			cwd + "</current_working_directory>\n</system_information>"
		context := fmt.Sprintf(`{
			"conversation_id": %q,
			"messages": [
				{
					"message": {"text": {
						"role": "System",
						"content": %s,
						"model": "gpt-5.4",
						"timestamp": "2026-05-02T09:58:15.741021507Z"
					}}
				},
				{
					"message": {"text": {
						"role": "User",
						"content": "Summarize the repository.",
						"model": "gpt-5.4",
						"timestamp": "2026-05-02T09:58:16.000000000Z"
					}}
				},
				{
					"message": {"text": {
						"role": "Assistant",
						"content": "It syncs agent sessions.",
						"model": "gpt-5.4",
						"timestamp": "2026-05-02T09:58:18.000000000Z"
					}}
				}
			]
		}`, id, strconv.Quote(systemInformation))
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO conversations
			 (conversation_id, title, workspace_id, context, created_at, updated_at, metrics)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, "Forge Session", int64(1), context,
			conversations[id], updatedAt, "",
		)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	contents, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	return contents
}

func TestProviderParserHostedEvenerMatchesLocal(t *testing.T) {
	for _, directSessionsRoot := range []bool{false, true} {
		for _, parentState := range []string{"missing", "present", "invalid_metadata"} {
			t.Run(fmt.Sprintf("direct_sessions_root_%t/parent_%s", directSessionsRoot, parentState), func(t *testing.T) {
				root := t.TempDir()
				sessions := filepath.Join(root, "sessions")
				require.NoError(t, os.MkdirAll(sessions, 0o700))
				header := `{"kind":"header","format_version":2,"session_id":"session","created_at":"2026-01-01T00:00:00Z","working_dir":"/work/project"}` + "\n"
				replayed := `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","timestamp":"2026-01-01T00:01:00Z","message":{"role":"user","content":[{"kind":"text","text":"Shared history"}]}}}` + "\n"
				child := `{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","timestamp":"2026-01-01T00:02:00Z","message":{"role":"user","content":[{"kind":"text","text":"Hello"}]}}}` + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(sessions, "session.transcript.jsonl"), []byte(header+replayed+child), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(sessions, "session.meta.json"), []byte(`{"id":"session","name":"Child session","parent_session_id":"parent","divergence_turn":2}`), 0o600))
				if parentState != "missing" {
					parentHeader := strings.Replace(header, `"session_id":"session"`, `"session_id":"parent"`, 1)
					require.NoError(t, os.WriteFile(filepath.Join(sessions, "parent.transcript.jsonl"), []byte(parentHeader+replayed), 0o600))
					parentMeta := `{"id":"parent","name":"Parent session"}`
					if parentState == "invalid_metadata" {
						parentMeta = `{"id":"different-parent"}`
					}
					require.NoError(t, os.WriteFile(filepath.Join(sessions, "parent.meta.json"), []byte(parentMeta), 0o600))
				}
				if directSessionsRoot {
					root = sessions
				}
				provider, ok := parser.NewProvider(parser.AgentEvener, parser.ProviderConfig{Roots: []string{root}})
				require.True(t, ok)
				source, found, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: "session"})
				require.NoError(t, err)
				require.True(t, found)
				local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
				require.NoError(t, err)
				require.Len(t, local.Results, 1)
				if parentState == "present" {
					require.Len(t, local.Results[0].Result.Messages, 1)
					assert.Equal(t, "Hello", local.Results[0].Result.Messages[0].Content)
				} else {
					require.Len(t, local.Results[0].Result.Messages, 2)
					assert.Equal(t, "Shared history", local.Results[0].Result.Messages[0].Content)
				}
				manifest, objects := manifestFromCapturePlan(t, parser.AgentEvener, provider, source)
				materialized, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
				dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
				require.NoError(t, err)
				hosted, err := dispatch.Parse(t.Context(), manifest, materialized)
				require.NoError(t, err)
				require.Len(t, hosted.Outcome.Results, 1)
				assert.Equal(t, local.Results[0].Result.Messages, hosted.Outcome.Results[0].Result.Messages)
				assert.Equal(t, source.DisplayPath, hosted.Outcome.Results[0].Result.Session.File.Path)
				assert.Equal(t, "Child session", hosted.Outcome.Results[0].Result.Session.SessionName)
				assert.Equal(t, "evener:parent", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
			})
		}
	}
}

func TestProviderParserHostedCodexSkillNameStaysLexical(t *testing.T) {
	serverDir := filepath.Join(t.TempDir(), "visible-folder")
	require.NoError(t, os.MkdirAll(serverDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(serverDir, "SKILL.md"), []byte("---\nname: server-only-frontmatter-name\n---\n"), 0o600))
	root := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	const id = "11111111-1111-4111-8111-111111111111"
	args := `{"cmd":"cat SKILL.md"}`
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, serverDir, "codex_cli_rs", "2026-09-08T10:00:00Z"),
		`{"type":"response_item","timestamp":"2026-09-08T10:00:01Z","payload":{"type":"function_call","name":"exec_command","call_id":"call-1","arguments":`+strconv.Quote(args)+`}}`,
	)
	require.NoError(t, os.WriteFile(filepath.Join(root, "rollout-2026-09-08T10-00-00-"+id+".jsonl"), []byte(content), 0o600))
	provider, ok := parser.NewProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, discovery.Sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: discovery.Sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	require.Len(t, local.Results[0].Result.Messages, 1)
	assert.Equal(t, "server-only-frontmatter-name", local.Results[0].Result.Messages[0].ToolCalls[0].SkillName)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentCodex, provider, discovery.Sources[0])
	materialized, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)
	out, err := dispatch.Parse(t.Context(), manifest, materialized)
	require.NoError(t, err)
	require.Len(t, out.Outcome.Results, 1)
	require.Len(t, out.Outcome.Results[0].Result.Messages, 1)
	require.Len(t, out.Outcome.Results[0].Result.Messages[0].ToolCalls, 1)
	assert.Empty(t, out.Outcome.Results[0].Result.Messages[0].ToolCalls[0].SkillName)
}
