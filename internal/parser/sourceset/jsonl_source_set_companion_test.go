package sourceset

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// companionFor maps a transcript path to its sibling ".meta" companion. It is
// the shape a provider passes to WithCompanionFiles.
func companionFor(transcriptPath string) []string {
	return []string{transcriptPath + ".meta"}
}

func writeFile(tb testing.TB, path, contents string) {
	tb.Helper()
	require.NoError(tb, os.WriteFile(path, []byte(contents), 0o644))
}

func TestJSONLSourceSetCompanionFingerprintReflectsCompanionChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	transcript := filepath.Join(root, "session.jsonl")
	companion := transcript + ".meta"
	writeFile(t, transcript, `{"line":1}`+"\n")
	writeFile(t, companion, "v1")

	set := NewJSONLSourceSet(
		parser.AgentClaude,
		[]string{root},
		WithCompanionFiles(companionFor),
	)

	sources, err := set.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	source := sources[0]

	before, err := set.Fingerprint(ctx, source)
	require.NoError(t, err)

	// Changing only the companion must change the source fingerprint, since the
	// companion size/mtime are folded into the transcript's freshness identity.
	writeFile(t, companion, "v2-larger-contents")
	after, err := set.Fingerprint(ctx, source)
	require.NoError(t, err)

	assert.NotEqual(t, before.Size, after.Size,
		"companion size should be folded into the fingerprint size")
	assert.NotEqual(t, before, after,
		"a companion change must alter the source fingerprint")
}

func TestJSONLSourceSetCompanionFingerprintHashChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	transcript := filepath.Join(root, "session.jsonl")
	companion := transcript + ".meta"
	writeFile(t, transcript, `{"line":1}`+"\n")
	writeFile(t, companion, "v1")

	set := NewJSONLSourceSet(
		parser.AgentClaude,
		[]string{root},
		WithContentHashing(),
		WithCompanionFiles(companionFor),
	)
	sources, err := set.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)

	before, err := set.Fingerprint(ctx, sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, before.Hash)

	// Rewrite the companion to the same length so size and mtime resolution are
	// not the only signals; the content hash must still change.
	writeFile(t, companion, "v2")
	after, err := set.Fingerprint(ctx, sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, before.Hash, after.Hash,
		"companion content must be mixed into the fingerprint hash")
}

func TestJSONLSourceSetOptionalCompanionUnreadable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcript := filepath.Join(root, "session.jsonl")
	usage := filepath.Join(root, "usage-v2.json")
	writeFile(t, transcript, `{"line":1}`)
	set := NewJSONLSourceSet(parser.AgentFx, []string{root}, WithContentHashing(),
		WithCompanionFiles(func(string) []string { return []string{usage} }),
		WithOptionalCompanion(func(path string) bool { return path == usage }),
	)
	sources, err := set.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	missing, err := set.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(usage, 0o755))
	unreadable, err := set.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, missing.Hash, unreadable.Hash)
	entry := filepath.Join(usage, "entry")
	writeFile(t, entry, "ignored")
	repeated, err := set.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.Equal(t, unreadable.Hash, repeated.Hash)
	require.NoError(t, os.Remove(entry))
	require.NoError(t, os.Remove(usage))
	writeFile(t, usage, `{"snapshot":{"models":[]}}`)
	readable, err := set.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, unreadable.Hash, readable.Hash)
}

func TestJSONLSourceSetCompanionSymlinkPolicy(t *testing.T) {
	tests := []struct {
		name   string
		strict bool
	}{
		{name: "legacy follow", strict: false},
		{name: "strict reject", strict: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			transcript := filepath.Join(root, "session.jsonl")
			target := filepath.Join(t.TempDir(), "session.meta")
			companion := transcript + ".meta"
			writeFile(t, transcript, `{"line":1}`+"\n")
			writeFile(t, target, "v1")
			testkit.SymlinkOrSkip(t, target, companion)

			opts := []JSONLOption{
				WithContentHashing(),
				WithCompanionFiles(companionFor),
			}
			if tc.strict {
				opts = append(opts, WithRejectSymlinkCompanions())
			}
			set := NewJSONLSourceSet(parser.AgentClaude, []string{root}, opts...)
			sources, err := set.Discover(ctx)
			require.NoError(t, err)
			require.Len(t, sources, 1)

			before, err := set.Fingerprint(ctx, sources[0])
			require.NoError(t, err)
			writeFile(t, target, "v2")
			after, err := set.Fingerprint(ctx, sources[0])
			require.NoError(t, err)

			if tc.strict {
				assert.Equal(t, before, after,
					"strict mode must exclude symlinked companion content")
			} else {
				assert.NotEqual(t, before.Hash, after.Hash,
					"legacy mode must follow symlinked companion content")
			}
		})
	}
}

func TestJSONLSourceSetCompanionChangedPathMapsToTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	transcript := filepath.Join(root, "session.jsonl")
	companion := transcript + ".meta"
	writeFile(t, transcript, `{"line":1}`+"\n")
	writeFile(t, companion, "meta")

	set := NewJSONLSourceSet(
		parser.AgentClaude,
		[]string{root},
		WithCompanionFiles(companionFor),
	)

	changed, err := set.SourcesForChangedPath(ctx, parser.ChangedPathRequest{
		Path:      companion,
		EventKind: "write",
		WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, changed, 1,
		"a companion change must map back to its owning transcript")

	src, ok := changed[0].Opaque.(JSONLSource)
	require.True(t, ok)
	assert.Equal(t, transcript, src.Path)
}

func setupJSONLCompanionWatchRootSet(tb testing.TB, transcriptCount int) JSONLSourceSet {
	tb.Helper()
	root := tb.TempDir()
	for i := range transcriptCount {
		transcript := filepath.Join(root, fmt.Sprintf("session-%04d.jsonl", i))
		writeFile(tb, transcript, "{}\n")
		writeFile(tb, transcript+".meta", "meta")
	}
	return NewJSONLSourceSet(
		parser.AgentClaude,
		[]string{root},
		WithCompanionFiles(companionFor),
	)
}

func TestJSONLSourceSetCompanionWatchRootsStayBoundedByConfiguredRoots(t *testing.T) {
	t.Parallel()
	smallSet := setupJSONLCompanionWatchRootSet(t, 1)
	largeSet := setupJSONLCompanionWatchRootSet(t, 8)
	smallRoots, err := smallSet.WatchRoots(t.Context())
	require.NoError(t, err)
	largeRoots, err := largeSet.WatchRoots(t.Context())
	require.NoError(t, err)
	require.Len(t, smallRoots, 1)
	assert.Len(t, largeRoots, 1,
		"root-plan cardinality must depend on configured roots, not transcripts")
}

func BenchmarkJSONLSourceSetCompanionWatchRoots(b *testing.B) {
	for _, transcriptCount := range []int{1, 500} {
		b.Run(fmt.Sprintf("transcripts_%d", transcriptCount), func(b *testing.B) {
			set := setupJSONLCompanionWatchRootSet(b, transcriptCount)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				roots, err := set.WatchRoots(b.Context())
				require.NoError(b, err)
				require.Len(b, roots, 1)
			}
		})
	}
}

func TestJSONLSourceSetCompanionWatchPlanIncludesCompanionGlob(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	transcript := filepath.Join(root, "session.jsonl")
	writeFile(t, transcript, `{"line":1}`+"\n")
	writeFile(t, transcript+".meta", "meta")

	set := NewJSONLSourceSet(
		parser.AgentClaude,
		[]string{root},
		WithCompanionFiles(companionFor),
	)

	plan, err := set.WatchPlan(ctx)
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Contains(t, plan.Roots[0].IncludeGlobs, "session.jsonl.meta")
	assert.Contains(t, plan.Roots[0].IncludeGlobs, "*.jsonl")
}

func TestJSONLSourceSetWithoutCompanionsUnaffected(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	transcript := filepath.Join(root, "session.jsonl")
	writeFile(t, transcript, `{"line":1}`+"\n")

	set := NewJSONLSourceSet(parser.AgentClaude, []string{root})
	sources, err := set.Discover(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)

	fp, err := set.Fingerprint(ctx, sources[0])
	require.NoError(t, err)

	info, err := os.Stat(transcript)
	require.NoError(t, err)
	// Without a companion hook the fingerprint size is exactly the transcript
	// size, confirming the companion folding is inert when unconfigured.
	assert.Equal(t, info.Size(), fp.Size)
}

// A companion event must resolve its owning transcript by inverse path
// derivation, not by scanning every discovered transcript's companion list —
// per-event work must stay bounded by the changed batch, not archive size.
func TestJSONLSourceSetCompanionChangedPathSkipsForwardScan(t *testing.T) {
	t.Parallel()
	measure := func(t *testing.T, transcriptCount int) int {
		t.Helper()

		root := t.TempDir()
		for i := range transcriptCount {
			transcript := filepath.Join(root, fmt.Sprintf("session-%04d.jsonl", i))
			writeFile(t, transcript, "{}\n")
			writeFile(t, transcript+".meta", "meta")
		}
		forwardCalls := 0
		set := NewJSONLSourceSet(
			parser.AgentClaude,
			[]string{root},
			WithCompanionFiles(func(transcriptPath string) []string {
				forwardCalls++
				return companionFor(transcriptPath)
			}),
			WithCompanionTranscript(func(companionPath string) (string, bool) {
				transcript, ok := strings.CutSuffix(companionPath, ".meta")
				return transcript, ok
			}),
		)

		companion := filepath.Join(root, "session-0000.jsonl.meta")
		changed, err := set.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
			Path:      companion,
			EventKind: "write",
			WatchRoot: root,
		})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		src, ok := changed[0].Opaque.(JSONLSource)
		require.True(t, ok)
		assert.Equal(t, filepath.Join(root, "session-0000.jsonl"), src.Path)
		return forwardCalls
	}

	small := measure(t, 2)
	large := measure(t, 40)
	assert.Equal(t, small, large,
		"companion mapping must not fan the forward hook out over the archive")
	assert.LessOrEqual(t, small, 1,
		"the forward hook is at most a single consistency check per event")
}

// Changed-path resolution must not materialize the archive: with the default
// path-derived keys, the discovered set cannot hold a different preferred ref
// for a candidate, so per-event work stays bounded by the changed path for
// both transcript and companion events.
func TestJSONLSourceSetChangedPathSkipsArchiveDiscovery(t *testing.T) {
	t.Parallel()
	measure := func(t *testing.T, transcriptCount int) (int, int) {
		t.Helper()
		root := t.TempDir()
		for i := range transcriptCount {
			transcript := filepath.Join(root, fmt.Sprintf("session-%04d.jsonl", i))
			writeFile(t, transcript, "{}\n")
			writeFile(t, transcript+".meta", "meta")
		}
		includeChecks := 0
		set := NewJSONLSourceSet(
			parser.AgentClaude,
			[]string{root},
			WithIncludePath(func(root, path string) bool {
				includeChecks++
				return true
			}),
			WithCompanionFiles(companionFor),
			WithCompanionTranscript(func(companionPath string) (string, bool) {
				transcript, ok := strings.CutSuffix(companionPath, ".meta")
				return transcript, ok
			}),
		)

		resolve := func(path string) {
			changed, err := set.SourcesForChangedPath(
				t.Context(),
				parser.ChangedPathRequest{Path: path, EventKind: "write", WatchRoot: root},
			)
			require.NoError(t, err)
			require.Len(t, changed, 1)
		}
		transcript := filepath.Join(root, "session-0000.jsonl")
		resolve(transcript)
		transcriptChecks := includeChecks
		includeChecks = 0
		resolve(transcript + ".meta")
		return transcriptChecks, includeChecks
	}

	smallTranscript, smallCompanion := measure(t, 2)
	largeTranscript, largeCompanion := measure(t, 40)
	assert.Equal(t, smallTranscript, largeTranscript,
		"transcript events must not scan the archive")
	assert.Equal(t, smallCompanion, largeCompanion,
		"companion events must not scan the archive")
}
