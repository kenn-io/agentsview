package sourceset

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/parsertest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestJSONLSourceSetDiscoverRecursiveStableSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "b.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "a.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "nested", "c.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "nested", "ignored.txt"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "nested", "upper.JSONL"), "{}\n")

	roots := []string{root}
	sources := NewJSONLSourceSet(parser.AgentCodex, roots,
		WithRecursive(),
		WithKey(func(root, path string) string {
			return mustRelSlash(t, root, path)
		}),
		WithProjectHint(func(root, path string) string {
			rel := mustRelSlash(t, root, filepath.Dir(path))
			if rel == "." {
				return ""
			}
			return rel
		}),
	)
	roots[0] = filepath.Join(root, "mutated")

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 3)

	assert.Equal(t, []string{
		"a.jsonl",
		"b.jsonl",
		"nested/c.jsonl",
	}, parsertest.SourceKeys(discovered))
	assert.Equal(t, []string{"", "", "nested"}, parsertest.SourceProjects(discovered))
	for _, source := range discovered {
		assert.Equal(t, parser.AgentCodex, source.Provider)
		assert.Equal(t, source.DisplayPath, source.FingerprintKey)
		assert.NotEmpty(t, source.DisplayPath)
		assert.IsType(t, JSONLSource{}, source.Opaque)
	}
}

func TestJSONLSourceSetStreamingDiscoveryPropagatesTraversalErrors(t *testing.T) {
	t.Run("configured root is not a directory", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "root.jsonl")
		testkit.WriteSourceFile(t, root, "{}\n")
		set := NewJSONLSourceSet(parser.AgentCodex, []string{root})

		err := set.DiscoverEach(t.Context(), func(parser.SourceRef) error { return nil })

		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a directory")
	})

	t.Run("followed source stat", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.Symlink(
			filepath.Join(root, "missing-target"), filepath.Join(root, "a-broken.jsonl"),
		))
		testkit.WriteSourceFile(t, filepath.Join(root, "z-healthy.jsonl"), "{}\n")
		set := NewJSONLSourceSet(
			parser.AgentCodex, []string{root}, WithFollowSymlinkFiles(),
		)
		var yielded []string

		err := set.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
			yielded = append(yielded, source.DisplayPath)
			return nil
		})

		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrNotExist)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		assert.Equal(t, []string{filepath.Join(root, "z-healthy.jsonl")}, yielded)
	})

	t.Run("followed directory symlink stat", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "linked-dir")
		require.NoError(t, os.MkdirAll(target, 0o755))
		link := filepath.Join(root, "a-linked")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		require.NoError(t, os.RemoveAll(target))
		testkit.WriteSourceFile(t, filepath.Join(root, "z-healthy.jsonl"), "{}\n")
		// No exported option follows directory symlinks without also
		// following file symlinks, whose own stat failure would mask
		// the directory-descent path under test; build the
		// directory-only configuration directly.
		set := jsonlSourceSetFromOptions(parser.AgentCodex, []string{root},
			JSONLSourceSetOptions{Recursive: true, FollowSymlinkDirs: true})
		var yielded []string

		err := set.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
			yielded = append(yielded, source.DisplayPath)
			return nil
		})

		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrNotExist)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		assert.Equal(t, []string{filepath.Join(root, "z-healthy.jsonl")}, yielded)
	})

	t.Run("entry info race continues healthy sibling", func(t *testing.T) {
		root := t.TempDir()
		healthy := filepath.Join(root, "z-healthy.jsonl")
		testkit.WriteSourceFile(t, healthy, "{}\n")
		ctx := parser.WithStreamingDirectoryReader(t.Context(), func(
			_ context.Context, _ string, yield func(os.DirEntry) error,
		) error {
			if err := yield(testkit.FailingInfoDirEntry{
				Entry: "a-vanished.jsonl", Err: os.ErrNotExist,
			}); err != nil {
				return err
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				return err
			}
			return yield(entries[0])
		})
		set := NewJSONLSourceSet(parser.AgentCodex, []string{root})
		var yielded []string

		err := set.DiscoverEach(ctx, func(source parser.SourceRef) error {
			yielded = append(yielded, source.DisplayPath)
			return nil
		})

		require.ErrorIs(t, err, os.ErrNotExist)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		assert.Equal(t, []string{healthy}, yielded)
	})

	t.Run("nested directory read continues healthy sibling", func(t *testing.T) {
		root := t.TempDir()
		nested := filepath.Join(root, "a-nested")
		require.NoError(t, os.Mkdir(nested, 0o755))
		healthy := filepath.Join(root, "z-healthy.jsonl")
		testkit.WriteSourceFile(t, healthy, "{}\n")
		injected := errors.New("nested directory read failed")
		ctx := parser.WithStreamingDirectoryReader(t.Context(), func(
			ctx context.Context, dir string, yield func(os.DirEntry) error,
		) error {
			if parser.SamePath(dir, nested) {
				return injected
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if err := yield(entry); err != nil {
					return err
				}
			}
			return nil
		})
		set := NewJSONLSourceSet(parser.AgentCodex, []string{root}, WithRecursive())
		var yielded []string

		err := set.DiscoverEach(ctx, func(source parser.SourceRef) error {
			yielded = append(yielded, source.DisplayPath)
			return nil
		})

		require.ErrorIs(t, err, injected)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		assert.Equal(t, []string{healthy}, yielded)
	})

	t.Run("yield error aborts immediately", func(t *testing.T) {
		root := t.TempDir()
		testkit.WriteSourceFile(t, filepath.Join(root, "a.jsonl"), "{}\n")
		testkit.WriteSourceFile(t, filepath.Join(root, "b.jsonl"), "{}\n")
		set := NewJSONLSourceSet(parser.AgentCodex, []string{root})
		injected := errors.New("stop consumer")
		calls := 0

		err := set.DiscoverEach(t.Context(), func(parser.SourceRef) error {
			calls++
			return injected
		})

		require.ErrorIs(t, err, injected)
		assert.Equal(t, 1, calls)
	})
}

func TestJSONLScopedDiscoveryRetainsConfiguredSourceIdentity(t *testing.T) {
	root := t.TempDir()
	requested := filepath.Join(root, "project", "child")
	path := filepath.Join(requested, "session.jsonl")
	testkit.WriteSourceFile(t, path, "{}\n")
	unrelated := filepath.Join(root, "unrelated")
	require.NoError(t, os.Mkdir(unrelated, 0o755))
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(unrelated, "broken")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	set := NewJSONLSourceSet(parser.AgentType("filesystem"), []string{root}, WithRecursive(), WithSymlinkFollowing(),
		WithKey(func(root, path string) string { return mustRelSlash(t, root, path) }),
	)
	var sources []parser.SourceRef
	err := set.DiscoverScopesEach(t.Context(), []parser.ReconciliationScope{{
		TraversalRoots: []string{root}, PhysicalProofScopes: []parser.StoredSourceHintScope{
			{Path: requested}, {Path: filepath.Join(root, "project")},
		},
	}}, func(source parser.SourceRef) error {
		sources = append(sources, source)
		return nil
	})
	require.NoError(t, err, "an inaccessible unrequested sibling must not affect the scoped stream")
	assert.Equal(t, []parser.SourceRef{{
		Provider: parser.AgentType("filesystem"), Key: "project/child/session.jsonl",
		DisplayPath: path, FingerprintKey: path,
		Opaque: JSONLSource{Root: root, Path: path, RelPath: "project/child/session.jsonl"},
	}}, sources)
}

func TestJSONLScopedDiscoveryPreservesSymlinkPolicy(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(target, "session.jsonl"), "{}\n")
	link := filepath.Join(root, "linked")
	file := filepath.Join(root, "copy.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join(target, "session.jsonl"), file))
	for _, tc := range []struct {
		name        string
		dirs, files bool
		want        []string
	}{
		{name: "neither"},
		{name: "files", files: true, want: []string{file}},
		{name: "directories", dirs: true, want: []string{filepath.Join(link, "session.jsonl")}},
		{name: "both", dirs: true, files: true, want: []string{file, filepath.Join(link, "session.jsonl")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := jsonlSourceSetFromOptions(parser.AgentType("filesystem"), []string{root}, JSONLSourceSetOptions{
				Recursive: true, FollowSymlinkDirs: tc.dirs, FollowSymlinkFiles: tc.files,
			})
			var paths []string
			err := set.DiscoverScopesEach(t.Context(), []parser.ReconciliationScope{{
				TraversalRoots: []string{root}, PhysicalProofScopes: []parser.StoredSourceHintScope{
					{Path: file}, {Path: filepath.Join(link, "session.jsonl")},
				},
			}}, func(source parser.SourceRef) error {
				paths = append(paths, source.DisplayPath)
				return nil
			})
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, paths)
		})
	}
}

func TestJSONLSourceSetShallowDiscoveryAndFilters(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "keep.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "keep.ndjson"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "drop.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "nested", "skip.jsonl"), "{}\n")

	sources := NewJSONLSourceSet(parser.AgentGptme, []string{root},
		WithExtensions(".jsonl", ".ndjson"),
		WithInclude(func(path string, _ os.FileInfo) bool {
			return filepath.Base(path) != "drop.jsonl"
		}),
	)

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []string{
		filepath.Join(root, "keep.jsonl"),
		filepath.Join(root, "keep.ndjson"),
	}, parsertest.SourceDisplayPaths(discovered))
}

func TestJSONLSourceSetWatchChangedPathFindAndFingerprint(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "nested", "session-1.jsonl")
	content := "{\"role\":\"user\"}\n"
	testkit.WriteSourceFile(t, path, content)
	testkit.WriteSourceFile(t, filepath.Join(root, "nested", "notes.txt"), "{}\n")

	sources := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithRecursive(),
		WithContentHashing(),
	)

	plan, err := sources.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.True(t, plan.Roots[0].Recursive)
	assert.Equal(t, []string{"*.jsonl"}, plan.Roots[0].IncludeGlobs)
	assert.NotEmpty(t, plan.Roots[0].DebounceKey)

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: path, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, path, changed[0].Key)
	assert.Equal(t, path, changed[0].DisplayPath)
	assert.Equal(t, path, changed[0].FingerprintKey)

	ignored, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "nested", "notes.txt"),
			EventKind: "write",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, ignored)

	outside, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(t.TempDir(), "session-1.jsonl"),
			EventKind: "write",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, outside)

	found, ok, err := sources.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: path,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, path, found.DisplayPath)

	foundByID, ok, err := sources.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "session-1",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, found.DisplayPath, foundByID.DisplayPath)

	withoutOpaque := found
	withoutOpaque.Opaque = nil
	fingerprint, err := sources.Fingerprint(t.Context(), withoutOpaque)
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, path, fingerprint.Key)
	assert.Equal(t, info.Size(), fingerprint.Size)
	assert.Equal(t, info.ModTime().UnixNano(), fingerprint.MTimeNS)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(content))), fingerprint.Hash)
}

func TestJSONLSourceSetWatchRootsReturnsBoundedMetadata(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	otherRoot := filepath.Join(t.TempDir(), "sessions")
	companionCalls := 0
	sources := NewJSONLSourceSet(
		parser.AgentCodex,
		[]string{root, otherRoot},
		WithRecursive(),
		WithCompanionFiles(func(transcriptPath string) []string {
			companionCalls++
			return []string{transcriptPath + ".meta"}
		}),
	)

	roots, err := sources.WatchRoots(t.Context())
	require.NoError(t, err)
	require.Len(t, roots, 2)
	assert.Equal(t, parser.WatchRoot{
		Path:        root,
		Recursive:   true,
		DebounceKey: string(parser.AgentCodex) + ":jsonl:" + root,
	}, roots[0])
	assert.Equal(t, parser.WatchRoot{
		Path:        otherRoot,
		Recursive:   true,
		DebounceKey: string(parser.AgentCodex) + ":jsonl:" + otherRoot,
	}, roots[1])
	assert.Zero(t, companionCalls,
		"root scheduling must not enumerate transcripts or companions")
}

func TestJSONLSourceSetChangedPathClassifiesDeletedFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "nested", "deleted.jsonl")
	sources := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithRecursive(),
	)

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: path, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, path, changed[0].Key)
	assert.Equal(t, path, changed[0].DisplayPath)
	assert.Equal(t, path, changed[0].FingerprintKey)
	assert.Equal(t, "nested/deleted.jsonl", changed[0].Opaque.(JSONLSource).RelPath)

	shallowPath := filepath.Join(root, "nested", "ignored.jsonl")
	shallowSources := NewJSONLSourceSet(parser.AgentCodex, []string{root})
	changed, err = shallowSources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: shallowPath, EventKind: "remove", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestJSONLSourceSetChangedPathRejectsExistingNonRegularPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "nested", "not-a-source.jsonl")
	require.NoError(t, os.MkdirAll(path, 0o755))

	sources := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithRecursive(),
	)

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: path, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestJSONLSourceSetChangedPathUsesPathOnlyFilterForDeletedFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sources := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithRecursive(),
		WithIncludePath(func(root, path string) bool {
			return filepath.Base(path) == "events.jsonl"
		}),
	)

	ignored, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "session", "notes.jsonl"),
			EventKind: "remove",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, ignored)

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "session", "events.jsonl"),
			EventKind: "remove",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, filepath.Join(root, "session", "events.jsonl"), changed[0].DisplayPath)
}

func TestJSONLSourceSetDescendPathPrunesSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	keepPath := filepath.Join(root, "keep", "session.jsonl")
	skipPath := filepath.Join(root, "skip", "session.jsonl")
	testkit.WriteSourceFile(t, keepPath, "{}\n")
	testkit.WriteSourceFile(t, skipPath, "{}\n")

	sources := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithRecursive(),
		WithDescendPath(func(root, path string) bool {
			return filepath.Base(path) != "skip"
		}),
	)

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, keepPath, discovered[0].DisplayPath)

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{Path: skipPath, EventKind: "write", WatchRoot: root},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)

	removed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "skip", "removed.jsonl"),
			EventKind: "remove",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, removed)
}

func TestJSONLSourceSetDuplicateKeysKeepFirstConfiguredRoot(t *testing.T) {
	t.Parallel()
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	firstPath := filepath.Join(firstRoot, "session.jsonl")
	secondPath := filepath.Join(secondRoot, "session.jsonl")
	testkit.WriteSourceFile(t, firstPath, "{}\n")
	testkit.WriteSourceFile(t, secondPath, "{}\n")

	sources := NewJSONLSourceSet(parser.AgentCodex, []string{firstRoot, secondRoot},
		WithKey(func(_, path string) string {
			return filepath.Base(path)
		}),
	)

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, firstPath, discovered[0].DisplayPath)

	found, ok, err := sources.FindSource(
		t.Context(),
		parser.FindSourceRequest{StoredFilePath: secondPath},
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, firstPath, found.DisplayPath)

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      secondPath,
			EventKind: "write",
			WatchRoot: secondRoot,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestJSONLSourceSetFindSourceNormalizesRawSessionID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "session-1.jsonl")
	testkit.WriteSourceFile(t, path, "{}\n")

	// LookupIDValid rejects the raw, un-normalized form, so a lookup only
	// succeeds when RawSessionIDForLookup runs before the validity gate and
	// before the SessionIDFromPath comparison in the discovery loop. The
	// on-disk session ID is "session-1" (base name without extension), which
	// the raw "raw:session-1" only matches once normalized.
	rejectsRaw := func(rawID string) bool {
		return rawID != "" && !strings.HasPrefix(rawID, "raw:")
	}

	normalizing := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithRawSessionIDForLookup(func(rawID string) string {
			return strings.TrimPrefix(rawID, "raw:")
		}),
		WithLookupIDValid(rejectsRaw),
	)

	found, ok, err := normalizing.FindSource(
		t.Context(),
		parser.FindSourceRequest{RawSessionID: "raw:session-1"},
	)
	require.NoError(t, err)
	require.True(t, ok, "normalized raw session ID must resolve its source")
	assert.Equal(t, path, found.DisplayPath)

	// Without the normalizer the identical request is gated out: the raw form
	// fails LookupIDValid and never matches the on-disk session ID. This locks
	// in that the normalization step is what enables both checks.
	unnormalized := NewJSONLSourceSet(parser.AgentCodex, []string{root},
		WithLookupIDValid(rejectsRaw),
	)

	_, ok, err = unnormalized.FindSource(
		t.Context(),
		parser.FindSourceRequest{RawSessionID: "raw:session-1"},
	)
	require.NoError(t, err)
	assert.False(t, ok, "un-normalized raw session ID must not resolve")
}

func TestJSONLSourceSetMissingRootAndInvalidLookupAreNoops(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sources := NewJSONLSourceSet(parser.AgentCodex, []string{
		filepath.Join(root, "missing"),
	})

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)
	assert.Empty(t, discovered)

	found, ok, err := sources.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "../session",
	})
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, found)
}

func mustRelSlash(t *testing.T, root, path string) string {
	t.Helper()

	rel, err := filepath.Rel(root, path)
	require.NoError(t, err)
	return filepath.ToSlash(rel)
}

func TestCleanJSONLRootsPreservesS3Scheme(t *testing.T) {
	tests := []struct {
		name  string
		roots []string
		want  []string
	}{
		{
			name:  "s3 root kept verbatim",
			roots: []string{"s3://bucket/laptop/raw/claude"},
			want:  []string{"s3://bucket/laptop/raw/claude"},
		},
		{
			name:  "s3 root with trailing slash kept verbatim",
			roots: []string{"s3://bucket/laptop/raw/claude/"},
			want:  []string{"s3://bucket/laptop/raw/claude/"},
		},
		{
			name:  "local roots still cleaned",
			roots: []string{"/tmp/foo/../bar", "/tmp/baz/"},
			// filepath.Clean yields OS-native separators (backslashes on
			// Windows), so build the expectation with FromSlash rather than
			// hard-coding forward slashes.
			want: []string{filepath.FromSlash("/tmp/bar"), filepath.FromSlash("/tmp/baz")},
		},
		{
			name:  "empty roots dropped",
			roots: []string{"", "s3://bucket/x", ""},
			want:  []string{"s3://bucket/x"},
		},
		{
			name:  "mixed local and s3",
			roots: []string{"/tmp/a/./b", "s3://bucket/y/"},
			want:  []string{filepath.FromSlash("/tmp/a/b"), "s3://bucket/y/"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// filepath.Clean would collapse "s3://" to "s3:/", which defeats the
			// HasPrefix("s3://") checks that route discovery to the object store.
			assert.Equal(t, tt.want, CleanJSONLRoots(tt.roots))
		})
	}
}
