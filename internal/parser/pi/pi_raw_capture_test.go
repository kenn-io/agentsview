package pi

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func writePiRawFixture(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func planPiRawCapture(t *testing.T, agent parser.AgentType, roots []string, changed string) (parser.RawCapturePlan, []string) {
	t.Helper()
	provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: roots})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: changed})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	paths := make([]string, 0, len(plan.Entries))
	for _, entry := range plan.Entries {
		paths = append(paths, entry.Path)
	}
	return plan, paths
}

func TestPiRawCaptureFamily(t *testing.T) {
	sibling := func(_, dir, _ string) string { return filepath.Join(dir, "parent-file.jsonl") }
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				parent     func(root, dir, child string) string
				body       func(parent string) string
				wantParent bool
			}{
				{
					name: "parent filename resolves", parent: sibling, wantParent: true,
					body: func(string) string {
						return `{"type":"session","id":"child-header","parentSession":"parent-file.jsonl"}` + "\n" +
							`{"type":"message","id":"u1","message":{"role":"user","content":"capture this"}}` + "\n"
					},
				},
				{name: "invalid header stays captured", parent: sibling, body: func(string) string { return "invalid session header\n" }},
				{
					name: "branch reference outranks readable parent", parent: sibling,
					body: func(string) string {
						return `{"type":"session","id":"child","branchedFrom":"branch.jsonl","parentSession":"parent-file.jsonl"}` + "\n"
					},
				},
				{
					name: "absolute parent sharing primary key suffix is omitted",
					parent: func(root, _, child string) string {
						return filepath.Join(root, strings.TrimLeft(strings.TrimPrefix(child, filepath.VolumeName(child)), string(filepath.Separator)))
					},
					body: func(parent string) string {
						return `{"type":"session","id":"child","parentSession":` + strconv.Quote(parent) + "}\n"
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					root := t.TempDir()
					dir, prefix := filepath.Join(root, "project"), "project/"
					if agent == parser.AgentPrimeAgent {
						dir, prefix = root, ""
					}
					child := filepath.Join(dir, "child.jsonl")
					parent := tc.parent(root, dir, child)
					writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
					writePiRawFixture(t, child, tc.body(parent))

					provider, ok := newTestProvider(agent, parser.ProviderConfig{Roots: []string{root}})
					require.True(t, ok)
					discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
					require.NoError(t, err)
					require.True(t, discovery.Complete)
					var source parser.SourceRef
					for _, s := range discovery.Sources {
						if s.DisplayPath == child {
							source = s
						}
					}
					require.NotEmpty(t, source.Key)

					plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
					require.NoError(t, err)
					require.True(t, supported)
					paths := make([]string, 0, len(plan.Entries))
					for _, entry := range plan.Entries {
						paths = append(paths, entry.Path)
						assert.True(t, entry.Appendable)
					}
					want := []string{prefix + "child.jsonl"}
					if tc.wantParent {
						want = append(want, prefix+"parent-file.jsonl")
					}
					assert.ElementsMatch(t, want, paths)
				})
			}
		})
	}
}

func TestPiRawCaptureRejectsUnsupportedLayoutsAndDirectAPI(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
		rel   string
	}{
		{parser.AgentPrimeAgent, "project/session.jsonl"},
		{parser.AgentOMP, "session.jsonl"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			writePiRawFixture(t, filepath.Join(root, filepath.FromSlash(tc.rel)), `{"type":"session","id":"layout"}`+"\n")
			provider, ok := newTestProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			assert.True(t, discovery.Complete)
			assert.Empty(t, discovery.Sources)
		})
	}

	t.Run("direct-api unsupported", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "session.jsonl")
		writePiRawFixture(t, file, `{"type":"session","id":"direct"}`+"\n")
		provider, ok := newTestProvider(parser.AgentDirectAPI, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		_, err := parser.StreamRawCaptureSources(t.Context(), provider, func(parser.SourceRef) error { return nil })
		var unsupported parser.UnsupportedProviderFeatureError
		require.ErrorAs(t, err, &unsupported)
		_, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, parser.SourceRef{Provider: parser.AgentDirectAPI, Key: file})
		require.NoError(t, err)
		assert.False(t, supported)
	})
}

func TestPiRawCaptureDiscoveryErrorsAndSymlinkCycles(t *testing.T) {
	t.Run("dedup roots, cancel, and yield error", func(t *testing.T) {
		root := t.TempDir()
		writePiRawFixture(t, filepath.Join(root, "session.jsonl"), `{"type":"session","id":"one"}`+"\n")
		provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root, root}})
		require.True(t, ok)
		discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
		require.NoError(t, err)
		assert.True(t, discovery.Complete)
		require.Len(t, discovery.Sources, 1)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		discovery, err = parser.DiscoverRawCaptureSources(ctx, provider)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, discovery.Complete)

		sentinel := errors.New("stop yielding")
		complete, err := parser.StreamRawCaptureSources(t.Context(), provider, func(parser.SourceRef) error { return sentinel })
		require.ErrorIs(t, err, sentinel)
		assert.False(t, complete)
	})

	for _, tc := range []struct {
		name string
		kind string
	}{
		{"escaping file symlink", "file"},
		{"escaping directory symlink", "dir"},
		{"directory symlink cycle", "cycle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			healthy := filepath.Join(root, "healthy.jsonl")
			writePiRawFixture(t, healthy, `{"type":"session","id":"healthy"}`+"\n")
			var target, linkPath string
			switch tc.kind {
			case "file":
				target = filepath.Join(t.TempDir(), "outside.jsonl")
				writePiRawFixture(t, target, `{"type":"session","id":"outside"}`+"\n")
				linkPath = filepath.Join(root, "unsafe.jsonl")
			case "dir":
				target = t.TempDir()
				writePiRawFixture(t, filepath.Join(target, "outside.jsonl"), `{"type":"session","id":"outside"}`+"\n")
				linkPath = filepath.Join(root, "linked")
			default:
				target = root
				linkPath = filepath.Join(root, "linked")
			}
			if err := os.Symlink(target, linkPath); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}
			provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			var logs bytes.Buffer
			origLog := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(origLog) })
			sentinel, visited := errors.New("traversal guard exceeded"), 0
			ctx := parser.WithRawCaptureDiscoveryProgress(t.Context(), func() error {
				visited++
				if visited > 50 {
					return sentinel
				}
				return nil
			})
			discovery, err := parser.DiscoverRawCaptureSources(ctx, provider)
			var incomplete parser.DiscoveryIncompleteError
			require.ErrorAs(t, err, &incomplete)
			require.NotErrorIs(t, err, sentinel)
			assert.True(t, parser.OnlyRawCaptureOmissions(err), "unsafe symlink skip should be classified as an omission so backfill uploads healthy siblings")
			assert.False(t, discovery.Complete)
			require.Len(t, discovery.Sources, 1)
			assert.Equal(t, healthy, discovery.Sources[0].DisplayPath)
			if tc.kind == "cycle" {
				assert.Contains(t, logs.String(), "pi: raw capture skipped "+linkPath+": symlink cycle inside configured root "+root+"; remove the symlink")
			} else {
				assert.Contains(t, logs.String(), "pi: raw capture skipped "+linkPath+": points outside configured root "+root+"; remove the symlink or point it inside "+root)
			}
		})
	}

	t.Run("continues after missing or unlistable root", func(t *testing.T) {
		base := t.TempDir()
		nested := filepath.Join(base, "nested")
		transcript := filepath.Join(nested, "session.jsonl")
		writePiRawFixture(t, transcript, `{"type":"session","id":"healthy"}`+"\n")
		provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{filepath.Join(base, "missing"), base, nested}})
		require.True(t, ok)

		readErr := errors.New("injected directory read failure")
		ctx := parser.WithStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
			if filepath.Clean(dir) == filepath.Clean(base) {
				return readErr
			}
			return parser.StreamDirectoryEntriesDirect(ctx, dir, yield)
		})
		discovery, err := parser.DiscoverRawCaptureSources(ctx, provider)
		var incomplete parser.DiscoveryIncompleteError
		require.ErrorAs(t, err, &incomplete)
		require.ErrorIs(t, err, readErr)
		assert.False(t, discovery.Complete)
		require.Len(t, discovery.Sources, 1)
		assert.Equal(t, transcript, discovery.Sources[0].DisplayPath)
	})
}

func TestPiRawCaptureParentSafetyAndValidation(t *testing.T) {
	link := func(t *testing.T, target, path string) {
		t.Helper()
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
	}
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, root string) (child string, roots []string)
		want  []string
	}{
		{"outside parent omitted even in second root", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "parent.jsonl")
			writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(outside)+"}\n")
			return child, []string{root, filepath.Dir(outside)}
		}, []string{"child.jsonl"}},
		{"escaping parent symlink omitted", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "parent.jsonl")
			writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
			link(t, outside, filepath.Join(root, "parent.jsonl"))
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":"parent.jsonl"}`+"\n")
			return child, []string{root}
		}, []string{"child.jsonl"}},
		{"cyclic parent symlink dropped without failing primary", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			loop := filepath.Join(root, "loop.jsonl")
			link(t, loop, loop)
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(loop)+"}\n")
			return child, []string{root}
		}, []string{"child.jsonl"}},
		{"non-session arbitrary file named by parentSession not captured", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			arbitrary := filepath.Join(root, "notes.txt")
			writePiRawFixture(t, arbitrary, "not a pi transcript\n")
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(arbitrary)+"}\n")
			return child, []string{root}
		}, []string{"child.jsonl"}},
		{"malformed sibling omitted while valid stored parent captured", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			stored := filepath.Join(root, "other", "parent.jsonl")
			writePiRawFixture(t, stored, `{"type":"session","id":"authoritative"}`+"\n")
			writePiRawFixture(t, filepath.Join(root, "project", "parent.jsonl"), "invalid parent header\n")
			child := filepath.Join(root, "project", "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(stored)+"}\n")
			return child, []string{root}
		}, []string{"project/child.jsonl", "other/parent.jsonl"}},
		{"in-root absolute parent symlink captured", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			target := filepath.Join(root, "data", "target.jsonl")
			writePiRawFixture(t, target, `{"type":"session","id":"parent-header"}`+"\n")
			link(t, target, filepath.Join(root, "parent.jsonl"))
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":"parent.jsonl"}`+"\n")
			return child, []string{root}
		}, []string{"child.jsonl", "parent.jsonl"}},
		{"in-root relative primary symlink captured", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			writePiRawFixture(t, filepath.Join(root, "data", "target.jsonl"), `{"type":"session","id":"child"}`+"\n")
			child := filepath.Join(root, "child.jsonl")
			link(t, filepath.Join("data", "target.jsonl"), child)
			return child, []string{root}
		}, []string{"child.jsonl"}},
		{"unclean symlink dot-dot parent omitted", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			if runtime.GOOS == "windows" {
				t.Skip("Windows may clean .. before following symlinks")
			}
			dir := filepath.Join(root, "proj")
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "deeper"), 0o700))
			link(t, filepath.Join(dir, "sub", "deeper"), filepath.Join(dir, "link"))
			writePiRawFixture(t, filepath.Join(dir, "sub", "parent.jsonl"), `{"type":"session","id":"decoy"}`+"\n")
			child := filepath.Join(dir, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(dir+"/link/../parent.jsonl")+"}\n")
			return child, []string{root}
		}, []string{"proj/child.jsonl"}},
		{"reserved Windows dependency name omitted", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			if runtime.GOOS == "windows" {
				t.Skip("reserved Windows names cannot be created")
			}
			parent := filepath.Join(root, "other", "CON")
			writePiRawFixture(t, parent, `{"type":"session","id":"parent"}`+"\n")
			child := filepath.Join(root, "project", "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			return child, []string{root}
		}, []string{"project/child.jsonl"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child, roots := tc.build(t, t.TempDir())
			_, paths := planPiRawCapture(t, parser.AgentPi, roots, child)
			assert.ElementsMatch(t, tc.want, paths)
		})
	}

	t.Run("escaping primary file symlink omitted from changed path and rejected by plan validation", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.jsonl")
		writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
		unsafe := filepath.Join(root, "unsafe.jsonl")
		// Discover as a regular file first, then swap to an escaping symlink to
		// verify PlanRawCapture still rejects a TOCTOU escape.
		writePiRawFixture(t, unsafe, `{"type":"session","id":"initial"}`+"\n")
		provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: unsafe})
		require.NoError(t, err)
		require.Len(t, sources, 1)

		require.NoError(t, os.Remove(unsafe))
		link(t, outside, unsafe)

		changed, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: unsafe})
		require.NoError(t, err)
		assert.Empty(t, changed, "escaping symlink changed path should yield no source so watch audits without failing the batch")

		_, _, err = parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])
		require.ErrorIs(t, err, parser.ErrInvalidRawCapturePlan)
	})
}

func TestPiRawCaptureStructuralParentAndCollisions(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
		child string
	}{
		{parser.AgentPi, "project/parent/task/run-0/session.jsonl"},
		{parser.AgentOMO, "project/parent/task/run-2/session.jsonl"},
		{parser.AgentOMP, "project/parent/agent.jsonl"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			writePiRawFixture(t, filepath.Join(root, "project", "parent.jsonl"),
				`{"type":"title","title":"rewritable"}`+"\n"+`{"type":"session","id":"structural-header"}`+"\n")
			child := filepath.Join(root, filepath.FromSlash(tc.child))
			writePiRawFixture(t, child, `{"type":"session","id":"child"}`+"\n")
			_, paths := planPiRawCapture(t, tc.agent, []string{root}, child)
			assert.ElementsMatch(t, []string{"project/parent.jsonl", tc.child}, paths)
		})
	}

	t.Run("case-colliding hard links keep explicit spelling", func(t *testing.T) {
		root := t.TempDir()
		parent := filepath.Join(root, "project", "Parent.jsonl")
		writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
		if err := os.Link(parent, filepath.Join(root, "project", "parent.jsonl")); err != nil {
			t.Skip("requires case-sensitive paths and hard-link support")
		}
		child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
		writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
		_, paths := planPiRawCapture(t, parser.AgentPi, []string{root}, child)
		assert.ElementsMatch(t, []string{"project/Parent.jsonl", "project/parent/task/run-0/session.jsonl"}, paths)
	})
}
