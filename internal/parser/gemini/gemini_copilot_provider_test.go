package gemini

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestGeminiProviderSourceMethods(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "gemini-provider"
	sourcePath := filepath.Join(
		root,
		"tmp",
		"my-project",
		geminiChatsDir,
		"session-2026-06-19T12-00-gemini-provider.json",
	)
	testkit.WriteSourceFile(t, sourcePath, testjsonl.GeminiSessionJSON(
		sessionID,
		"my-project",
		testkit.TimeEarly,
		testkit.TimeEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg("u1", testkit.TimeEarly, "hello gemini"),
			testjsonl.GeminiAssistantMsg("a1", testkit.TimeEarlyS5, "hi", nil),
		},
	))

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 2)
	assert.Equal(t, filepath.Join(root, "tmp"), plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"session-*.json", "*.jsonl"}, plan.Roots[0].IncludeGlobs)
	assert.Equal(t, root, plan.Roots[1].Path)
	assert.False(t, plan.Roots[1].Recursive)
	assert.Equal(t, []string{"projects.json", "trustedFolders.json"}, plan.Roots[1].IncludeGlobs)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, sourcePath, discovered[0].DisplayPath)
	assert.Equal(t, "my_project", discovered[0].ProjectHint)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~gemini:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, sourcePath, found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "write", WatchRoot: filepath.Join(root, "tmp")},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)

	require.NoError(t, os.Remove(sourcePath))
	changed, err = provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: sourcePath, EventKind: "remove", WatchRoot: filepath.Join(root, "tmp")},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
	assert.Equal(t, "my_project", changed[0].ProjectHint)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.Error(t, err)
	require.Empty(t, fingerprint)
}

func TestGeminiProviderDiscoverEmptyRootSkipsProjectMap(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "tmp", "unused-project", geminiChatsDir),
		0o755,
	))
	testkit.WriteSourceFile(t, filepath.Join(root, "projects.json"),
		`{"projects":{"/projects/unused":"unused-project"}}`)

	projectMapBuilds := 0
	orig := buildGeminiProjectMap
	buildGeminiProjectMap = func(string) map[string]GeminiProject {
		projectMapBuilds++
		return map[string]GeminiProject{}
	}
	t.Cleanup(func() { buildGeminiProjectMap = orig })

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, discovered)
	assert.Zero(t, projectMapBuilds)
}

func TestGeminiProviderDiscoverEachEmptyRootSkipsProjectMap(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(
		filepath.Join(root, "tmp", "unused-project", geminiChatsDir),
		0o755,
	))
	testkit.WriteSourceFile(t, filepath.Join(root, "trustedFolders.json"),
		`{"trustedFolders":["/projects/unused"]}`)

	diskMapBuilds := 0
	orig := newGeminiDiscoveryMap
	newGeminiDiscoveryMap = func(ctx context.Context) (*parser.DiscoveryDiskMap, error) {
		diskMapBuilds++
		return parser.NewDiscoveryDiskMapForContext(ctx)
	}
	t.Cleanup(func() { newGeminiDiscoveryMap = orig })

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	var discovered []parser.SourceRef
	err := discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		discovered = append(discovered, source)
		return nil
	})
	require.NoError(t, err)
	assert.Empty(t, discovered)
	assert.Zero(t, diskMapBuilds)
}

func TestGeminiProviderDiscoverEachBuildsOneProjectMapForSessions(t *testing.T) {
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "projects.json"),
		`{"projects":{"/projects/used":"used-project"}}`)
	for _, name := range []string{
		"session-2026-06-19T12-00-first.json",
		"session-2026-06-19T12-01-second.jsonl",
	} {
		testkit.WriteSourceFile(t, filepath.Join(root, "tmp", "used-project", geminiChatsDir, name), "{}")
	}

	diskMapBuilds := 0
	orig := newGeminiDiscoveryMap
	newGeminiDiscoveryMap = func(ctx context.Context) (*parser.DiscoveryDiskMap, error) {
		diskMapBuilds++
		return parser.NewDiscoveryDiskMapForContext(ctx)
	}
	t.Cleanup(func() { newGeminiDiscoveryMap = orig })

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	var discovered []parser.SourceRef
	err := discoverer.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		discovered = append(discovered, source)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, "used", discovered[0].ProjectHint)
	assert.Equal(t, "used", discovered[1].ProjectHint)
	assert.Equal(t, 1, diskMapBuilds)
}

func TestGeminiProviderReconciliationProjectMapWorkIsArchiveBounded(t *testing.T) {
	var projectMapBuilds int
	orig := buildGeminiProjectMap
	buildGeminiProjectMap = func(string) map[string]GeminiProject {
		projectMapBuilds++
		return map[string]GeminiProject{}
	}
	t.Cleanup(func() { buildGeminiProjectMap = orig })

	for _, sourceCount := range []int{1, 64} {
		t.Run(fmt.Sprintf("sources_%d", sourceCount), func(t *testing.T) {
			root := t.TempDir()
			sourcePaths := make([]string, sourceCount)
			for i := range sourcePaths {
				sourcePaths[i] = filepath.Join(
					root,
					"tmp",
					fmt.Sprintf("project-hash-%03d", i),
					geminiChatsDir,
					fmt.Sprintf("session-2026-06-19T12-%02d-source.json", i),
				)
				testkit.WriteSourceFile(t, sourcePaths[i], "{}")
			}

			provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{
				Roots: []string{root},
			})
			require.True(t, ok)
			resolver, ok := provider.(parser.ReconciliationSourceResolver)
			require.True(t, ok)

			projectMapBuilds = 0
			for i, path := range sourcePaths {
				project := fmt.Sprintf("spooled_project_%d", i)
				source, found, err := resolver.SourceForReconciliation(
					t.Context(), path, project,
				)
				require.NoError(t, err)
				require.True(t, found)
				assert.Equal(t, path, source.DisplayPath)
				assert.Equal(t, path, source.FingerprintKey)
				assert.Equal(t, project, source.ProjectHint)
			}
			assert.Zero(t, projectMapBuilds,
				"exact reconciliation must not rebuild root-wide metadata per source")
		})
	}
}

func TestGeminiProviderProjectMetadataChangesClassifyAndFingerprint(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "gemini-project-metadata"
	projectsPath := filepath.Join(root, "projects.json")
	testkit.WriteSourceFile(t, projectsPath, `{"projects":{"/Users/alice/code/one":"alias"}}`)
	sourcePath := filepath.Join(
		root,
		"tmp",
		"alias",
		geminiChatsDir,
		"session-2026-06-19T12-00-gemini-project-metadata.json",
	)
	testkit.WriteSourceFile(t, sourcePath, testjsonl.GeminiSessionJSON(
		sessionID,
		"alias",
		testkit.TimeEarly,
		testkit.TimeEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg("u1", testkit.TimeEarly, "hello gemini"),
			testjsonl.GeminiAssistantMsg("a1", testkit.TimeEarlyS5, "hi", nil),
		},
	))

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~gemini:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "one", found.ProjectHint)

	fingerprintOne, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)

	testkit.WriteSourceFile(t, projectsPath, `{"projects":{"/Users/alice/code/two":"alias"}}`)
	changed, err := provider.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: projectsPath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, sourcePath, changed[0].DisplayPath)
	assert.Equal(t, "two", changed[0].ProjectHint)

	fingerprintTwo, err := provider.Fingerprint(t.Context(), changed[0])
	require.NoError(t, err)
	assert.NotEqual(t, fingerprintOne.Hash, fingerprintTwo.Hash)

	source := changed[0]

	// Adding an entry that does not change this session's resolution
	// must NOT change its fingerprint. Cover both metadata files:
	// an unrelated projects.json alias, and an unrelated
	// trustedFolders.json path.
	writeUnrelatedProjectsEntry(t, root)
	fingerprintThree := fingerprintSource(t, provider, source)
	assert.Equal(t, fingerprintTwo.Hash, fingerprintThree.Hash,
		"unrelated projects.json entries must not invalidate the session")
	writeUnrelatedTrustedFolder(t, root)
	fingerprintFour := fingerprintSource(t, provider, source)
	assert.Equal(t, fingerprintTwo.Hash, fingerprintFour.Hash,
		"unrelated trustedFolders.json entries must not invalidate the session")

	// A trustedFolders.json entry that DOES change this session's resolved
	// project (an old-layout hash directory that only trustedFolders.json,
	// not projects.json, ever resolves) must invalidate the fingerprint.
	hashSessionID := "gemini-hash-project"
	hashProjectPath := "/Users/erin/code/hash-project"
	hashDirName := parser.GeminiPathHash(hashProjectPath)
	hashSourcePath := filepath.Join(
		root,
		"tmp",
		hashDirName,
		geminiChatsDir,
		"session-2026-06-19T12-00-gemini-hash-project.json",
	)
	testkit.WriteSourceFile(t, hashSourcePath, testjsonl.GeminiSessionJSON(
		hashSessionID,
		"hash-project",
		testkit.TimeEarly,
		testkit.TimeEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg("u1", testkit.TimeEarly, "hello gemini"),
			testjsonl.GeminiAssistantMsg("a1", testkit.TimeEarlyS5, "hi", nil),
		},
	))

	hashFoundBefore, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~gemini:" + hashSessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "unknown", hashFoundBefore.ProjectHint)
	fingerprintHashBefore := fingerprintSource(t, provider, hashFoundBefore)

	testkit.WriteSourceFile(t, filepath.Join(root, "trustedFolders.json"),
		fmt.Sprintf(`{"trustedFolders":["%s"]}`, hashProjectPath))

	hashFoundAfter, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~gemini:" + hashSessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "hash_project", hashFoundAfter.ProjectHint)
	fingerprintHashAfter := fingerprintSource(t, provider, hashFoundAfter)
	assert.NotEqual(t, fingerprintHashBefore.Hash, fingerprintHashAfter.Hash,
		"a trustedFolders.json entry that changes this session's resolution must invalidate it")
}

// writeUnrelatedProjectsEntry rewrites projects.json to keep the existing
// "alias" -> two resolution while adding an entry under a different alias
// name. It must not affect any session resolved via the "alias" directory.
func writeUnrelatedProjectsEntry(t *testing.T, root string) {
	t.Helper()

	testkit.WriteSourceFile(t, filepath.Join(root, "projects.json"),
		`{"projects":{"/Users/alice/code/two":"alias","/Users/carol/code/three":"other-alias"}}`)
}

// writeUnrelatedTrustedFolder writes trustedFolders.json with a path whose
// hash does not match any session directory used in this test, so it must
// not affect existing resolutions.
func writeUnrelatedTrustedFolder(t *testing.T, root string) {
	t.Helper()

	testkit.WriteSourceFile(t, filepath.Join(root, "trustedFolders.json"),
		`{"trustedFolders":["/Users/dave/code/unrelated"]}`)
}

// fingerprintSource fingerprints source via provider, failing the test on error.
func fingerprintSource(t *testing.T, provider parser.Provider, source parser.SourceRef) parser.SourceFingerprint {
	t.Helper()

	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	return fingerprint
}

// TestGeminiProviderFingerprintMatchesReconstructedSource verifies that
// Fingerprint produces the same hash whether it is called with the
// discovery-built SourceRef (ProjectHint already populated) or with a bare
// SourceRef reconstructed from just a path (as happens when a caller looks
// up a source by stored file path without going through discovery). Both
// must resolve the same on-disk project so a metadata-scoped fingerprint
// cannot drift between the two callers.
func TestGeminiProviderFingerprintMatchesReconstructedSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "gemini-reconstructed"
	testkit.WriteSourceFile(t, filepath.Join(root, "projects.json"),
		`{"projects":{"/Users/alice/code/reconstructed":"alias"}}`)
	sourcePath := filepath.Join(
		root,
		"tmp",
		"alias",
		geminiChatsDir,
		"session-2026-06-19T12-00-gemini-reconstructed.json",
	)
	testkit.WriteSourceFile(t, sourcePath, testjsonl.GeminiSessionJSON(
		sessionID,
		"alias",
		testkit.TimeEarly,
		testkit.TimeEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg("u1", testkit.TimeEarly, "hello gemini"),
			testjsonl.GeminiAssistantMsg("a1", testkit.TimeEarlyS5, "hi", nil),
		},
	))

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~gemini:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "reconstructed", discovered.ProjectHint)
	discoveredFingerprint := fingerprintSource(t, provider, discovered)

	// A bare SourceRef with no Opaque and no ProjectHint, as a caller would
	// build from only a stored file path.
	reconstructed := parser.SourceRef{
		Provider:       parser.AgentGemini,
		Key:            sourcePath,
		DisplayPath:    sourcePath,
		FingerprintKey: sourcePath,
	}
	reconstructedFingerprint := fingerprintSource(t, provider, reconstructed)

	assert.Equal(t, discoveredFingerprint.Hash, reconstructedFingerprint.Hash,
		"discovery-built and reconstructed sources must resolve the same project")
}

func TestGeminiProviderParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := "gemini-provider"
	sourcePath := filepath.Join(
		root,
		"tmp",
		"my-project",
		geminiChatsDir,
		"session-2026-06-19T12-00-gemini-provider.json",
	)
	testkit.WriteSourceFile(t, sourcePath, testjsonl.GeminiSessionJSON(
		sessionID,
		"my-project",
		testkit.TimeEarly,
		testkit.TimeEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg("u1", testkit.TimeEarly, "hello gemini"),
			testjsonl.GeminiAssistantMsg("a1", testkit.TimeEarlyS5, "hi", nil),
		},
	))

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~gemini:" + sessionID,
	})
	require.NoError(t, err)
	require.True(t, ok)

	fingerprint, err := provider.Fingerprint(t.Context(), found)
	require.NoError(t, err)
	assert.Equal(t, sourcePath, fingerprint.Key)
	assert.Positive(t, fingerprint.Size)
	assert.Positive(t, fingerprint.MTimeNS)
	assert.NotEmpty(t, fingerprint.Hash)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source:      found,
		Fingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "gemini:"+sessionID, result.Result.Session.ID)
	assert.Equal(t, parser.AgentGemini, result.Result.Session.Agent)
	assert.Equal(t, "my_project", result.Result.Session.Project)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Equal(t, fingerprint.Hash, result.Result.Session.File.Hash)
	assert.Len(t, result.Result.Messages, 2)
}

// A followed project-directory symlink whose target cannot be resolved must
// surface incomplete streaming discovery rather than reading as absent:
// reconciliation treats a clean DiscoverEach as authoritative and would
// tombstone every session beneath the symlink.
func TestGeminiProviderStreamingDiscoveryPropagatesProjectSymlinkErrors(t *testing.T) {
	writeGeminiSession := func(t *testing.T, root, dir, id string) {
		t.Helper()
		path := filepath.Join(
			root, "tmp", dir, geminiChatsDir,
			"session-2026-06-19T12-00-"+id+".json",
		)
		testkit.WriteSourceFile(t, path, testjsonl.GeminiSessionJSON(
			id, dir, testkit.TimeEarly, testkit.TimeEarlyS5,
			[]map[string]any{
				testjsonl.GeminiUserMsg("u1", testkit.TimeEarly, "hello gemini"),
			},
		))
	}
	discoverEach := func(t *testing.T, root string) ([]string, error) {
		t.Helper()
		provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{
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

	t.Run("dangling project symlink", func(t *testing.T) {
		root := t.TempDir()
		writeGeminiSession(t, root, "healthy-project", "healthy")
		target := filepath.Join(t.TempDir(), "linked-project")
		require.NoError(t, os.MkdirAll(target, 0o755))
		link := filepath.Join(root, "tmp", "linked")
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
		assert.Len(t, yielded, 1)
	})

	t.Run("unstatable project symlink target", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory read permissions are not enforced on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		root := t.TempDir()
		writeGeminiSession(t, root, "healthy-project", "healthy")
		targetParent := t.TempDir()
		target := filepath.Join(targetParent, "linked-project")
		require.NoError(t, os.MkdirAll(target, 0o755))
		if err := os.Symlink(target, filepath.Join(root, "tmp", "linked")); err != nil {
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
		assert.Len(t, yielded, 1)
	})
}

func TestGeminiSubagentSources(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tmp", "atlas", "chats", "parent01")
	path := filepath.Join(dir, "worker01.jsonl")
	testkit.WriteSourceFile(t, path, `{"sessionId":"worker01","projectHash":"atlas","startTime":"2026-12-20T13:30:00Z"}
{"id":"u1","timestamp":"2026-12-20T13:30:01Z","type":"user","content":"Read the file"}
`)
	for _, name := range []string{"notes.json", "worker02/deeper.jsonl"} {
		testkit.WriteSourceFile(t, filepath.Join(dir, name), "{}\n")
	}
	s := newGeminiSourceSet([]string{root})
	refs, err := s.Discover(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{path}, parsertest.SourceDisplayPaths(refs))
	var streamed []string
	err = s.DiscoverEach(t.Context(), func(ref parser.SourceRef) error { streamed = append(streamed, ref.DisplayPath); return nil })
	require.NoError(t, err)
	assert.Equal(t, []string{path}, streamed)
	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	out, err := provider.Parse(t.Context(), parser.ParseRequest{Source: refs[0]})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	sess := out.Results[0].Result.Session
	assert.Equal(t, "gemini:parent01", sess.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, sess.RelationshipType)
	assert.Equal(t, "atlas", sess.Project)
	require.NoError(t, os.Remove(path))
	changed, err := s.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: path, EventKind: "remove", WatchRoot: root})
	require.NoError(t, err)
	assert.Equal(t, []string{path}, parsertest.SourceDisplayPaths(changed))
}

func TestGeminiProviderCwd(t *testing.T) {
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "projects.json"), `{"projects":{"/projects/shop":"named"}}`)
	testkit.WriteSourceFile(t, filepath.Join(root, "trustedFolders.json"), `{"trustedFolders":["/projects/docs"]}`)
	folders := map[string]string{"named": "/projects/shop", parser.GeminiPathHash("/projects/shop"): "/projects/shop", parser.GeminiPathHash("/projects/docs"): "/projects/docs", "unmapped": ""}
	for dir := range folders {
		testkit.WriteSourceFile(t, filepath.Join(root, "tmp", dir, geminiChatsDir, "session-2026-06-19T12-00-test.json"), `{"sessionId":"test","messages":[{"type":"user","content":"hello"}]}`)
	}
	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	p := provider.(*geminiProvider)
	ctx := t.Context()
	check := func(source parser.SourceRef) string {
		dir := filepath.Base(filepath.Dir(filepath.Dir(source.DisplayPath)))
		require.Contains(t, folders, dir)
		outcome, err := p.Parse(ctx, parser.ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		assert.Equal(t, folders[dir], outcome.Results[0].Result.Session.Cwd, dir)
		return dir
	}
	sources, err := p.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, len(folders))
	for _, src := range sources {
		check(src)
	}
	count := 0
	err = p.DiscoverEach(ctx, func(src parser.SourceRef) error {
		count++
		dir := check(src)
		state, hasState := p.ReconciliationSourceState(ctx, src)
		assert.Equal(t, folders[dir] != "", hasState)
		restored, ok, err := p.SourceForReconciliation(ctx, src.DisplayPath, src.ProjectHint)
		require.NoError(t, err)
		require.True(t, ok)
		if hasState {
			require.NoError(t, p.ApplyReconciliationSourceState(ctx, &restored, state))
		}
		check(restored)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, len(folders), count)
}

func TestGeminiProjectMetadataRejectsDuplicateKeys(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "projects.json"), `{"projects":{"/workspace/excluded":"secret","/workspace/excluded":"allowed"}}`)
	assert.Empty(t, BuildGeminiProjectMap(root))

	provider, ok := newTestProvider(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	testkit.WriteSourceFile(t, filepath.Join(root, "tmp", "allowed", geminiChatsDir, "session-2026-06-19T12-00-test.json"), `{"sessionId":"test","messages":[{"type":"user","content":"hello"}]}`)
	err := provider.(*geminiProvider).DiscoverEach(t.Context(), func(parser.SourceRef) error { return nil })
	require.Error(t, err)
}
