package sourceset

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// newShapeOnlyTestSingleFileSourceSet builds a single-file source set whose
// ClassifyPath accepts a stored path by SHAPE alone (no on-disk check, as
// Reasonix and Cowork do) and whose findFile re-resolves a raw ID to the live
// file. Only the FindSource-relevant hooks carry real behavior; the rest are
// inert stubs required by the constructor.
func newShapeOnlyTestSingleFileSourceSet(root, livePath string) SingleFileSourceSet {
	return NewSingleFileSourceSet(
		parser.AgentReasonix,
		[]string{root},
		WithFileDiscovery(func(string) []SingleFileMatch { return nil }),
		WithFileWatchRoots(func([]string) []parser.WatchRoot { return nil }),
		WithFileChangedPathClassifier(
			func(_, path string, _ bool) (SingleFileMatch, bool) {
				if path == "" {
					return SingleFileMatch{}, false
				}
				return SingleFileMatch{Path: path}, true
			},
		),
		WithFileLookup(func(_ context.Context, _, rawID string) (SingleFileMatch, bool) {
			if rawID != "" && parser.IsRegularFile(livePath) {
				return SingleFileMatch{Path: livePath}, true
			}
			return SingleFileMatch{}, false
		}),
		WithFileFingerprint(
			func(context.Context, SingleFileSource) (parser.SourceFingerprint, error) {
				return parser.SourceFingerprint{}, nil
			},
		),
		WithFileParse(
			func(context.Context, SingleFileSource, parser.ParseRequest) ([]parser.ParseResult, []string, error) {
				return nil, nil, nil
			},
		),
	)
}

// TestSingleFileFindSourceRejectsStaleStoredPath verifies the fresh-source guard
// in SingleFileSourceSet.FindSource: a stored path that classifies by shape but
// no longer exists must not be returned under RequireFreshSource; the lookup
// falls through to raw-ID re-resolution to the live file. Without
// RequireFreshSource the stored path is honored, preserving prior behavior.
func TestSingleFileFindSourceRejectsStaleStoredPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	livePath := filepath.Join(root, "archive", "sess.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(livePath), 0o755))
	require.NoError(t, os.WriteFile(livePath, []byte("{}\n"), 0o644))
	stalePath := filepath.Join(root, "sessions", "sess.jsonl") // never created

	s := newShapeOnlyTestSingleFileSourceSet(root, livePath)

	src, ok, err := s.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     stalePath,
		FingerprintKey:     stalePath,
		RawSessionID:       "sess",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok, "raw-ID re-resolution should still find the live file")
	assert.Equal(t, livePath, src.DisplayPath,
		"a stale stored path must re-resolve to the live file under RequireFreshSource")

	src2, ok2, err := s.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath: stalePath,
		FingerprintKey: stalePath,
		RawSessionID:   "sess",
	})
	require.NoError(t, err)
	require.True(t, ok2)
	assert.Equal(t, stalePath, src2.DisplayPath,
		"without RequireFreshSource the stored-path hint is honored unchanged")
}

func TestSingleFileWatchRootsDropsParserOnlyGlobs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	want := parser.WatchRoot{
		Path:        filepath.Join(root, "sessions"),
		Recursive:   true,
		DebounceKey: "reasonix:sessions",
	}
	set := NewSingleFileSourceSet(
		parser.AgentReasonix,
		[]string{root},
		WithFileDiscovery(func(string) []SingleFileMatch { return nil }),
		WithFileWatchRoots(func([]string) []parser.WatchRoot {
			withParserGlobs := want
			withParserGlobs.IncludeGlobs = []string{"*.jsonl", "*.meta"}
			withParserGlobs.ExcludeGlobs = []string{"*.tmp"}
			return []parser.WatchRoot{withParserGlobs}
		}),
		WithFileChangedPathClassifier(
			func(string, string, bool) (SingleFileMatch, bool) {
				return SingleFileMatch{}, false
			},
		),
		WithFileLookup(func(context.Context, string, string) (SingleFileMatch, bool) {
			return SingleFileMatch{}, false
		}),
		WithFileFingerprint(func(context.Context, SingleFileSource) (parser.SourceFingerprint, error) {
			return parser.SourceFingerprint{}, nil
		}),
		WithFileParse(func(context.Context, SingleFileSource, parser.ParseRequest) ([]parser.ParseResult, []string, error) {
			return nil, nil, nil
		}),
	)

	roots, err := set.WatchRoots(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []parser.WatchRoot{want}, roots)

	plan, err := set.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, []string{"*.jsonl", "*.meta"}, plan.Roots[0].IncludeGlobs,
		"parser callers must retain the existing include globs")
	assert.Equal(t, []string{"*.tmp"}, plan.Roots[0].ExcludeGlobs)
}
