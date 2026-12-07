package parser

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writePiRawFixture(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

// piFamilyLayout returns the directory a Pi-family agent keeps transcripts in
// below root, and the logical entry prefix of that directory. Prime Agent keeps
// them flat; the others use a project directory.
func piFamilyLayout(agent AgentType, root string) (dir, prefix string) {
	if agent == AgentPrimeAgent {
		return root, ""
	}
	return filepath.Join(root, "project"), "project/"
}

// planPiRawCapture resolves the capture plan of the one source that changed
// belongs to, and returns it with its entry paths.
func planPiRawCapture(t *testing.T, agent AgentType, roots []string, changed string) (RawCapturePlan, []string) {
	t.Helper()
	provider, ok := NewProvider(agent, ProviderConfig{Roots: roots})
	require.True(t, ok)
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: changed})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	var paths []string
	for _, entry := range plan.Entries {
		paths = append(paths, entry.Path)
	}
	return plan, paths
}

// Every Pi-family agent captures a child with the parent its header names, and
// only that parent. A parent filename resolves to a second entry. A malformed
// header, a truncated parent hint, a branch reference that outranks the
// parentSession, and an absolute parent that shares the child's key suffix
// (which would make the primary ambiguous) each leave the child alone.
func TestPiRawCaptureFamily(t *testing.T) {
	siblingParent := func(_, dir, _ string) string { return filepath.Join(dir, "parent-file.jsonl") }
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			for _, tc := range []struct {
				name string
				// parent returns where the parent transcript is written.
				parent func(root, dir, child string) string
				// body returns the child's transcript given that parent path.
				body        func(parent string) string
				wantParent  bool
				wantSources int // discovered sources; zero skips the count
			}{
				{
					name: "parent filename resolves", parent: siblingParent, wantParent: true, wantSources: 2,
					body: func(string) string {
						return `{"type":"session","id":"child-header","parentSession":"parent-file.jsonl"}` + "\n" +
							`{"type":"message","id":"u1","message":{"role":"user","content":"capture this"}}` + "\n"
					},
				},
				{
					name: "invalid header", parent: siblingParent,
					body: func(string) string { return "invalid session header\n" },
				},
				{
					name: "truncated parent hint", parent: siblingParent,
					body: func(string) string {
						return `{"type":"session","parentSession":"parent-file.jsonl","payload":"truncated"` + "\n"
					},
				},
				{
					name: "branch reference outranks a readable parent", parent: siblingParent,
					body: func(string) string {
						return `{"type":"session","id":"child","branchedFrom":"branch.jsonl","parentSession":"parent-file.jsonl"}` + "\n"
					},
				},
				{
					name: "absolute parent sharing the child's key suffix is ambiguous",
					parent: func(root, _, child string) string {
						suffix := strings.TrimLeft(strings.TrimPrefix(child, filepath.VolumeName(child)), string(filepath.Separator))
						return filepath.Join(root, suffix)
					},
					body: func(parent string) string {
						return `{"type":"session","id":"child","parentSession":` + strconv.Quote(parent) + "}\n"
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					root := t.TempDir()
					dir, prefix := piFamilyLayout(agent, root)
					child := filepath.Join(dir, "child.jsonl")
					parent := tc.parent(root, dir, child)
					writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
					writePiRawFixture(t, child, tc.body(parent))
					provider, ok := NewProvider(agent, ProviderConfig{Roots: []string{root}})
					require.True(t, ok)
					discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
					require.NoError(t, err)
					require.True(t, discovery.Complete)
					if tc.wantSources != 0 {
						require.Len(t, discovery.Sources, tc.wantSources)
					}
					var source SourceRef
					for _, s := range discovery.Sources {
						if s.DisplayPath == child {
							source = s
						}
					}
					require.NotEmpty(t, source.Key, "a malformed or ambiguous transcript must remain discoverable")
					changed, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
					require.NoError(t, err)
					require.Len(t, changed, 1)
					assert.Equal(t, source.Key, changed[0].Key)
					plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
					require.NoError(t, err)
					require.True(t, supported)
					canonicalRoot, err := filepath.EvalSymlinks(root)
					require.NoError(t, err)
					assert.Equal(t, canonicalRoot, plan.CaptureRoot)
					assert.Empty(t, plan.RootAliases)
					assert.Equal(t, source.Key, plan.SourceKey)
					paths := []string{}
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

// Raw discovery keeps the provider's layouts: Prime Agent sessions are flat and
// an OMP session sits below at least one directory.
func TestPiRawCaptureRejectsUnsupportedLayouts(t *testing.T) {
	for _, tc := range []struct {
		agent AgentType
		rel   string
	}{
		{AgentPrimeAgent, "project/session.jsonl"},
		{AgentOMP, "session.jsonl"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, filepath.FromSlash(tc.rel))
			writePiRawFixture(t, file, `{"type":"session","id":"layout-session"}`+"\n")
			provider, ok := NewProvider(tc.agent, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.True(t, discovery.Complete)
			assert.Empty(t, discovery.Sources)
			changed, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: file})
			require.NoError(t, err)
			assert.Empty(t, changed)
		})
	}
}

func TestPiRawCapturePhysicalDiscovery(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session.jsonl")
	writePiRawFixture(t, path, `{"type":"session","id":"one"}`+"\n")
	provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root, root}})
	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	discovery, err = DiscoverRawCaptureSources(ctx, provider)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, discovery.Complete)
	streaming, ok := provider.(StreamingRawCaptureSourceProvider)
	require.True(t, ok)
	sentinel := errors.New("stop yielding")
	complete, err := streaming.DiscoverRawCaptureSourcesEach(t.Context(), func(SourceRef) error { return sentinel })
	require.ErrorIs(t, err, sentinel)
	assert.False(t, complete)
}

// A symlink that leaves the root, or loops back into it, never makes discovery
// follow it: discovery reports itself incomplete and still yields the healthy
// transcript beside it. A linked file is also refused as a changed path and
// leaves the healthy source's plan untouched. A linked directory must not drive
// the traversal itself, so its rows cap the visited entries and require the
// failure to be the confinement's, not the cap's.
func TestPiRawCaptureConfinesSymlinks(t *testing.T) {
	for _, tc := range []struct {
		name string
		// canonicalRoot resolves the root's own symlinks before it is configured.
		canonicalRoot bool
		// link creates the symlink below root and returns the changed path that
		// names it, or "" when the row has no single changed path to refuse.
		link func(t *testing.T, root string) string
		// guardTraversal fails the walk once it visits more than a few entries.
		guardTraversal bool
	}{
		{
			name: "file link", canonicalRoot: true,
			link: func(t *testing.T, root string) string {
				t.Helper()
				outside := filepath.Join(t.TempDir(), "outside.jsonl")
				writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
				unsafe := filepath.Join(root, "unsafe.jsonl")
				require.NoError(t, os.Symlink(outside, unsafe))
				return unsafe
			},
		},
		{
			name: "directory link", guardTraversal: true,
			link: func(t *testing.T, root string) string {
				t.Helper()
				target := t.TempDir()
				writePiRawFixture(t, filepath.Join(target, "outside.jsonl"), `{"type":"session","id":"outside"}`+"\n")
				require.NoError(t, os.Symlink(target, filepath.Join(root, "linked")))
				return ""
			},
		},
		{
			name: "directory cycle", guardTraversal: true,
			link: func(t *testing.T, root string) string {
				t.Helper()
				require.NoError(t, os.Symlink(root, filepath.Join(root, "linked")))
				return ""
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.canonicalRoot {
				var err error
				root, err = filepath.EvalSymlinks(root)
				require.NoError(t, err)
			}
			healthy := filepath.Join(root, "healthy.jsonl")
			writePiRawFixture(t, healthy, `{"type":"session","id":"healthy"}`+"\n")
			changedPath := tc.link(t, root)
			provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			if changedPath != "" {
				sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: changedPath})
				require.NoError(t, err)
				assert.Empty(t, sources)
			}

			ctx := t.Context()
			sentinel := errors.New("test traversal guard")
			if tc.guardTraversal {
				visited := 0
				ctx = WithRawCaptureDiscoveryProgress(ctx, func() error {
					visited++
					if visited > 50 {
						return sentinel
					}
					return nil
				})
			}
			discovery, err := DiscoverRawCaptureSources(ctx, provider)
			var incomplete DiscoveryIncompleteError
			require.ErrorAs(t, err, &incomplete)
			require.NotErrorIs(t, err, sentinel)
			assert.False(t, discovery.Complete)
			require.Len(t, discovery.Sources, 1)
			assert.Equal(t, healthy, discovery.Sources[0].DisplayPath)
			if changedPath == "" {
				return
			}
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, plan.Entries, 1)
			assert.Equal(t, healthy, plan.Entries[0].LocalPath)
		})
	}
}

// Discovery reports an unavailable root as incomplete and still yields the
// sources of the roots it can read. The cases differ in how the root fails: a
// root that does not exist, and a directory that cannot be listed while a root
// nested below it can, which a failed scan must not mark as already covered.
func TestPiRawCaptureContinuesAfterUnavailableRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		// layout returns the configured roots and the one holding the transcript.
		layout func(base string) (roots []string, healthy string)
		// unlistable names a directory whose read fails; empty injects no failure.
		unlistable func(base string) string
	}{
		{
			name: "missing root",
			layout: func(base string) ([]string, string) {
				healthy := filepath.Join(base, "healthy")
				return []string{filepath.Join(base, "missing"), healthy}, healthy
			},
		},
		{
			name: "nested root when the earlier root cannot be listed",
			layout: func(base string) ([]string, string) {
				nested := filepath.Join(base, "nested")
				return []string{base, nested}, nested
			},
			unlistable: func(base string) string { return base },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			roots, healthy := tc.layout(base)
			transcript := filepath.Join(healthy, "session.jsonl")
			writePiRawFixture(t, transcript, `{"type":"session","id":"healthy"}`+"\n")
			provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: roots})
			require.True(t, ok)

			ctx := t.Context()
			readErr := errors.New("injected directory read failure")
			if tc.unlistable != nil {
				failing := filepath.Clean(tc.unlistable(base))
				ctx = withStreamingDirectoryReader(ctx, func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
					if filepath.Clean(dir) == failing {
						return readErr
					}
					return streamDirectoryEntriesDirect(ctx, dir, yield)
				})
			}
			discovery, err := DiscoverRawCaptureSources(ctx, provider)
			var incomplete DiscoveryIncompleteError
			require.ErrorAs(t, err, &incomplete)
			if tc.unlistable != nil {
				require.ErrorIs(t, err, readErr)
			}
			assert.False(t, discovery.Complete)
			require.Len(t, discovery.Sources, 1)
			assert.Equal(t, transcript, discovery.Sources[0].DisplayPath)
			assert.Equal(t, transcript, discovery.Sources[0].Key)
			source, ok := discovery.Sources[0].Opaque.(JSONLSource)
			require.True(t, ok)
			assert.Equal(t, healthy, source.Root)
		})
	}
}

// Capture follows the lookups that identity resolution makes. A sibling
// transcript that cannot supply a header leaves local parsing to go on to the
// stored absolute parent, so capture must carry that parent as well as the
// sibling it read. The rows fail on different mistakes: a malformed header is a
// scan that is not valid and reports no error, while an oversized record ahead
// of the header ends the scan with bufio.ErrTooLong, which must not become a
// capture failure.
func TestPiRawCaptureCarriesStoredParentAfterUnusableSibling(t *testing.T) {
	for _, tc := range []struct {
		name string
		// writeSibling creates the unusable transcript beside the child.
		writeSibling func(t *testing.T, path string)
	}{
		{"malformed header", func(t *testing.T, path string) {
			t.Helper()
			writePiRawFixture(t, path, "invalid parent header\n")
		}},
		{"header after an oversized record", func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			file, err := os.Create(path)
			require.NoError(t, err)
			require.NoError(t, file.Truncate((64<<20)+1))
			_, err = file.Seek(0, io.SeekEnd)
			require.NoError(t, err)
			_, err = file.WriteString("\n" + `{"type":"session","id":"sibling-header"}` + "\n")
			require.NoError(t, err)
			require.NoError(t, file.Close())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stored := filepath.Join(root, "other", "parent.jsonl")
			writePiRawFixture(t, stored, `{"type":"session","id":"authoritative"}`+"\n")
			tc.writeSibling(t, filepath.Join(root, "project", "parent.jsonl"))
			child := filepath.Join(root, "project", "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(stored)+"}\n")

			_, paths := planPiRawCapture(t, AgentPi, []string{root}, child)

			assert.ElementsMatch(t, []string{"project/child.jsonl", "other/parent.jsonl", "project/parent.jsonl"}, paths)
		})
	}
}

func TestPiRawCaptureOversizedHeaderCustody(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "oversized.jsonl")
	f, err := os.Create(file)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(64*1024*1024+1))
	require.NoError(t, f.Close())
	provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: file})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "oversized.jsonl", plan.Entries[0].Path)
}

// The structural parent of a nested child is captured with it, once, under the
// spelling the filesystem verifies. A reference whose spelling differs from the
// structural parent only by letter case keeps the first verified spelling in
// the manifest. Replay can resolve a generated structural lookup only through
// an entry it captured under that spelling or an explicit client alias. A
// parent present only under the reference's spelling stays as is. Every row
// keeps the filesystem precondition it needs and skips without it, so each
// polarity runs on the platforms that have it.
func TestPiRawCaptureStructuralParent(t *testing.T) {
	t.Run("implicit structural parent", func(t *testing.T) {
		for _, tc := range []struct {
			agent AgentType
			child string
		}{
			{AgentPi, "project/parent/task/run-0/session.jsonl"},
			{AgentOMO, "project/parent/task/run-2/session.jsonl"},
			{AgentOMP, "project/parent/agent.jsonl"},
		} {
			t.Run(string(tc.agent), func(t *testing.T) {
				root := t.TempDir()
				writePiRawFixture(t, filepath.Join(root, "project/parent.jsonl"), `{"type":"title","title":"rewritable"}`+"\n"+`{"type":"session","id":"structural-header"}`+"\n")
				child := filepath.Join(root, filepath.FromSlash(tc.child))
				writePiRawFixture(t, child, `{"type":"session","id":"child"}`+"\n")
				_, paths := planPiRawCapture(t, tc.agent, []string{root}, child)
				assert.ElementsMatch(t, []string{"project/parent.jsonl", tc.child}, paths)
			})
		}
	})

	t.Run("unclean spelling of the structural parent is one entry", func(t *testing.T) {
		for _, agent := range []AgentType{AgentPi, AgentOMO} {
			t.Run(string(agent), func(t *testing.T) {
				root := t.TempDir()
				parent := filepath.Join(root, "project/parent.jsonl")
				child := filepath.Join(root, "project/parent/task/run-0/session.jsonl")
				writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
				reference := root + string(filepath.Separator) + "project" + string(filepath.Separator) + "." + string(filepath.Separator) + "parent.jsonl"
				writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
				_, paths := planPiRawCapture(t, agent, []string{root}, child)
				assert.ElementsMatch(t, []string{"project/parent.jsonl", "project/parent/task/run-0/session.jsonl"}, paths)
			})
		}
	})

	t.Run("case spelling of the structural parent", func(t *testing.T) {
		for _, agent := range []AgentType{AgentOMP, AgentPi, AgentOMO} {
			t.Run(string(agent), func(t *testing.T) {
				for _, tc := range []struct {
					name          string
					parentFile    string
					caseSensitive bool
					want          string
				}{
					{"verified case-insensitive alias", "parent.jsonl", false, "project/Parent.jsonl"},
					{"missing reference on a case-sensitive filesystem", "parent.jsonl", true, "project/parent.jsonl"},
					{"explicit parent only on a case-sensitive filesystem", "Parent.jsonl", true, "project/Parent.jsonl"},
				} {
					t.Run(tc.name, func(t *testing.T) {
						root := t.TempDir()
						parent := filepath.Join(root, "project", tc.parentFile)
						structural := filepath.Join(root, "project", "parent.jsonl")
						reference := filepath.Join(root, "project", "Parent.jsonl")
						childRel := "project/parent/worker.jsonl"
						if agent != AgentOMP {
							childRel = "project/parent/task/run-0/session.jsonl"
						}
						child := filepath.Join(root, filepath.FromSlash(childRel))
						writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
						writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
						structuralInfo, structuralErr := os.Stat(structural)
						referenceInfo, referenceErr := os.Stat(reference)
						caseInsensitive := structuralErr == nil && referenceErr == nil && os.SameFile(structuralInfo, referenceInfo)
						if caseInsensitive == tc.caseSensitive {
							t.Skipf("requires a case-sensitive=%v filesystem", tc.caseSensitive)
						}
						plan, paths := planPiRawCapture(t, agent, []string{root}, child)
						assert.Empty(t, plan.RootAliases)
						want := tc.want
						if tc.name == "verified case-insensitive alias" && agent == AgentOMP {
							want = "project/parent.jsonl"
						}
						assert.ElementsMatch(t, []string{want, childRel}, paths)
					})
				}
			})
		}
	})

	t.Run("case-colliding hard links keep the explicit spelling", func(t *testing.T) {
		root := t.TempDir()
		parent := filepath.Join(root, "project", "Parent.jsonl")
		structuralParent := filepath.Join(root, "project", "parent.jsonl")
		writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
		if err := os.Link(parent, structuralParent); err != nil {
			t.Skip("requires case-sensitive paths and hard-link support")
		}
		child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
		writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
		_, paths := planPiRawCapture(t, AgentPi, []string{root}, child)
		// The server rejects two entries that differ only by letter case, so a
		// distinct physical entry colliding under the platform key is omitted
		// instead of making the whole plan impossible to upload. The explicit
		// reference is read first and keeps its spelling.
		assert.ElementsMatch(t, []string{"project/Parent.jsonl", "project/parent/task/run-0/session.jsonl"}, paths)
	})

	t.Run("redundant root aliases", func(t *testing.T) {
		for _, spelling := range []string{"symlink", "case-only"} {
			t.Run(spelling, func(t *testing.T) {
				var root, configuredRoot, reference string
				if spelling == "symlink" {
					root = t.TempDir()
					configuredRoot = filepath.Join(t.TempDir(), "sessions")
					if err := os.Symlink(root, configuredRoot); err != nil {
						t.Skipf("symlink not supported: %v", err)
					}
					reference = filepath.Join(root, "project", "Parent.jsonl")
				} else {
					var alternate string
					root, alternate = caseOnlyRootFixture(t)
					configuredRoot = root
					reference = filepath.Join(alternate, "project", "parent.jsonl")
				}
				parent := filepath.Join(root, "project", "parent.jsonl")
				child := filepath.Join(root, "project", "parent", "worker.jsonl")
				writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
				writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
				if spelling == "symlink" {
					parentInfo, err := os.Stat(parent)
					require.NoError(t, err)
					aliasInfo, err := os.Stat(reference)
					if err != nil || !os.SameFile(parentInfo, aliasInfo) {
						t.Skip("requires a case-insensitive filesystem")
					}
				}
				plan, paths := planPiRawCapture(t, AgentOMP, []string{configuredRoot}, filepath.Join(configuredRoot, "project", "parent", "worker.jsonl"))
				assert.ElementsMatch(t, []string{"project/parent.jsonl", "project/parent/worker.jsonl"}, paths)
				assert.Empty(t, plan.RootAliases)
			})
		}
	})

	// A dependency that cannot be represented beside the primary without
	// ambiguity is omitted while the primary still uploads. A file that doubles
	// as a parent directory of another entry under platform comparison is such a
	// dependency; the server rejects the whole manifest for it.
	t.Run("dependency colliding with the primary's directory is omitted", func(t *testing.T) {
		probe := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(probe, "a"), nil, 0o600))
		if _, err := os.Stat(filepath.Join(probe, "A")); err == nil {
			t.Skip("requires a case-sensitive filesystem")
		}
		for _, tc := range []struct {
			name, primary, parent string
		}{
			{"parent file names the primary directory by case", "project/sub/worker.jsonl", "project/Sub"},
			{"primary file is a case-different parent directory", "project/x.jsonl", "project/X.jsonl/y"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				parent := filepath.Join(root, filepath.FromSlash(tc.parent))
				primary := filepath.Join(root, filepath.FromSlash(tc.primary))
				writePiRawFixture(t, parent, `{"type":"session","id":"parent"}`+"\n")
				writePiRawFixture(t, primary, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
				_, paths := planPiRawCapture(t, AgentOMP, []string{root}, primary)
				assert.Equal(t, []string{tc.primary}, paths)
			})
		}
	})
}

// An absolute parent outside the root that the filesystem cannot map back into
// it is omitted with no root alias and no capture failure: a link outside the
// root that points to a file inside it, and a self-loop link whose stat fails.
// The Hegel properties draw neither, so these run on every platform.
func TestPiRawCaptureOmitsOutsideParentThatCannotBeMapped(t *testing.T) {
	for _, tc := range []struct {
		name string
		// reference creates the outside parent and returns its absolute path.
		reference func(t *testing.T, root string) string
	}{
		{"link outside the root pointing in", func(t *testing.T, root string) string {
			t.Helper()
			parent := filepath.Join(root, "parents", "parent.jsonl")
			writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
			outside := filepath.Join(t.TempDir(), "renamed.jsonl")
			if err := os.Symlink(parent, outside); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}
			return outside
		}},
		{"self-loop link", func(t *testing.T, _ string) string {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "loop.jsonl")
			if err := os.Symlink(outside, outside); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}
			return outside
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			reference := tc.reference(t, root)
			child := filepath.Join(root, "project", "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			plan, paths := planPiRawCapture(t, AgentPi, []string{root}, child)
			assert.Equal(t, []string{"project/child.jsonl"}, paths)
			assert.Empty(t, plan.RootAliases)
		})
	}
}

// caseOnlyRootFixture creates a configured root whose name differs from a
// second spelling only by letter case, or skips when the filesystem keeps the
// two spellings distinct.
func caseOnlyRootFixture(t *testing.T) (root, alternate string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "Sessions")
	alternate = filepath.Join(base, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	rootInfo, err := os.Stat(root)
	require.NoError(t, err)
	alternateInfo, err := os.Stat(alternate)
	if err != nil || !os.SameFile(rootInfo, alternateInfo) {
		t.Skip("requires a case-insensitive filesystem")
	}
	return root, alternate
}

func TestPiRawCaptureCaseOnlyRootSpelling(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root, alternate := caseOnlyRootFixture(t)
			dir, prefix := piFamilyLayout(agent, root)
			childPath := prefix + "child.jsonl"
			writePiRawFixture(t, filepath.Join(root, "other", "parent.jsonl"), `{"type":"session","id":"parent-header"}`+"\n")
			child := filepath.Join(dir, "child.jsonl")
			reference := filepath.Join(alternate, "other", "parent.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			provider, ok := NewProvider(agent, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			var paths []string
			for _, entry := range plan.Entries {
				paths = append(paths, entry.Path)
			}
			assert.ElementsMatch(t, []string{childPath, "other/parent.jsonl"}, paths,
				"a readable parent below a case-different spelling of the root is still inside the root")
			if runtime.GOOS == "windows" {
				// Windows compares path elements without regard to case, so the
				// alternate spelling is already inside the configured root.
				assert.Empty(t, plan.RootAliases)
			} else {
				assert.Equal(t, []string{alternate}, plan.RootAliases,
					"replay needs the verified spelling to resolve the stored reference")
			}
		})
	}
}

func TestPiRawCaptureCaseOnlySymlinkTargetDiscovery(t *testing.T) {
	root, alternate := caseOnlyRootFixture(t)
	target := filepath.Join(root, "sessions", "target.jsonl")
	writePiRawFixture(t, target, `{"type":"session","id":"target"}`+"\n")
	link := filepath.Join(root, "sessions", "link.jsonl")
	require.NoError(t, os.Symlink(filepath.Join(alternate, "sessions", "target.jsonl"), link))
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, discovery.Sources, 2)
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: link})
	require.NoError(t, err)
	require.Len(t, sources, 1)
}

// A directory whose name differs only by case is not the root unless the
// filesystem says it is the same directory. The case-sensitive volume subtest is
// the only one that fails when sameRootDirectory stops asking the filesystem
// (the lexical check in relUnder already rejects the other-case root, but the
// case-root fallback in planning does not), so it stays beside the Windows rows. Windows folds case when it compares
// path elements, even in a directory marked case-sensitive, so there the
// distinct root must be rejected by its identity.
func TestPiRawCaptureCaseDistinctRootIsOutside(t *testing.T) {
	t.Run("case-sensitive volume", func(t *testing.T) {
		assertCaseDistinctRootIsOutside(t, t.TempDir(), false)
	})
	t.Run("case-sensitive Windows directory", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("requires a case-sensitive Windows directory")
		}
		for _, counterpart := range []bool{false, true} {
			t.Run(map[bool]string{false: "no in-root counterpart", true: "in-root counterpart"}[counterpart], func(t *testing.T) {
				base := t.TempDir()
				if out, err := exec.CommandContext(t.Context(), "fsutil.exe", "file", "setCaseSensitiveInfo", base, "enable").CombinedOutput(); err != nil {
					t.Skipf("cannot mark the directory case-sensitive: %v: %s", err, out)
				}
				assertCaseDistinctRootIsOutside(t, base, counterpart)
			})
		}
	})
}

func assertCaseDistinctRootIsOutside(t *testing.T, base string, counterpart bool) {
	t.Helper()
	root := filepath.Join(base, "Sessions")
	outside := filepath.Join(base, "sessions")
	child := filepath.Join(root, "project", "child.jsonl")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+
		strconv.Quote(filepath.Join(outside, "other", "parent.jsonl"))+"}\n")
	writePiRawFixture(t, filepath.Join(outside, "other", "parent.jsonl"), `{"type":"session","id":"parent-header"}`+"\n")
	rootInfo, err := os.Stat(root)
	require.NoError(t, err)
	outsideInfo, err := os.Stat(outside)
	require.NoError(t, err)
	if os.SameFile(rootInfo, outsideInfo) {
		t.Skip("requires a case-sensitive filesystem")
	}
	if counterpart {
		writePiRawFixture(t, filepath.Join(root, "other", "parent.jsonl"), `{"type":"session","id":"in-root-parent"}`+"\n")
	}
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "project/child.jsonl", plan.Entries[0].Path)
	assert.Equal(t, child, plan.Entries[0].LocalPath)
	assert.Empty(t, plan.RootAliases)
}

// Pins the lexical contract piRootRelative inherits from relUnder. The root
// itself and its parent are not below it, which no capture test observes
// because the regular-file guard omits a directory anyway. An unclean spelling
// is cleaned to the entry name below the root; no capture test fails when that
// cleaning is dropped. Siblings outside the root are covered by the boundary
// and traversal tests, and an exact spelling by every capture test. The
// directory identity check after the lexical fast path is reachable only where
// path comparison ignores case (Windows), so TestPiRawCaptureCaseDistinctRootIsOutside
// owns it.
func TestPiRootRelative(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Sessions")
	for _, tc := range []struct {
		name      string
		candidate string
		rel       string
		ok        bool
	}{
		{"unclean spelling", root + string(filepath.Separator) + "a" + string(filepath.Separator) + ".." + string(filepath.Separator) + "b.jsonl", "b.jsonl", true},
		{"root itself", root, "", false},
		{"parent directory", filepath.Dir(root), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel, ok := piRootRelative(root, tc.candidate)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.rel, rel)
		})
	}
}

// Hosted reads accept a path only when every component below the root is an
// entry spelled exactly that way, whatever the test host's filesystem folds.
func TestPiUploadedEntry(t *testing.T) {
	root := t.TempDir()
	writePiRawFixture(t, filepath.Join(root, "project", "Parent.jsonl"), `{"type":"session","id":"parent"}`+"\n")
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{"recorded spelling", filepath.Join(root, "project", "Parent.jsonl"), true},
		{"unclean recorded spelling", filepath.Join(root, "project") + string(filepath.Separator) + "." + string(filepath.Separator) + "Parent.jsonl", true},
		{"file case differs", filepath.Join(root, "project", "parent.jsonl"), false},
		{"directory case differs", filepath.Join(root, "Project", "Parent.jsonl"), false},
		{"missing file", filepath.Join(root, "project", "other.jsonl"), false},
		{"root itself", root, false},
		{"outside the root", filepath.Join(filepath.Dir(root), "Parent.jsonl"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, piUploadedEntry(tc.path, root))
		})
	}
}

// A root alias may be the filesystem or drive root, which ValidateRootAlias
// accepts, so the ancestor walk tests it before stopping.
func TestPiRawCaptureProjectedAliasWalksToFilesystemRoot(t *testing.T) {
	file := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(file, []byte("{}\n"), 0o600))
	info, err := os.Stat(file)
	require.NoError(t, err)
	apex := filepath.VolumeName(file) + string(filepath.Separator)
	alias, rel, ok := piRawCaptureProjectedAlias(apex, file, info)
	require.True(t, ok)
	assert.Equal(t, apex, alias)
	assert.Equal(t, file[len(apex):], rel)
}

// A dependency whose logical path cannot be represented in a raw manifest is
// omitted so the primary still captures. Reserved Windows names are valid POSIX
// file and directory names, so a local parent can name one.
func TestPiRawCaptureOmitsParentWithUnrepresentablePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reserved Windows names cannot be created")
	}
	for _, tc := range []struct{ name, parent string }{
		{"reserved-basename", "other/CON"},
		{"reserved-directory", "project/aux/parent.jsonl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The parent is spelled under the canonical root while the provider is
			// configured with a symlink to it, so keeping the parent would
			// register the canonical root as a root alias. The basename parent
			// sits outside the child's directory so it is not found as a sibling
			// under the configured spelling.
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			configuredRoot := filepath.Join(t.TempDir(), "sessions")
			if err := os.Symlink(root, configuredRoot); err != nil {
				t.Skipf("symlink not supported: %v", err)
			}
			parent := filepath.Join(root, filepath.FromSlash(tc.parent))
			child := filepath.Join(root, "project", "child.jsonl")
			writePiRawFixture(t, parent, `{"type":"session","id":"parent"}`+"\n")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			plan, paths := planPiRawCapture(t, AgentPi, []string{configuredRoot}, filepath.Join(configuredRoot, "project", "child.jsonl"))
			assert.Equal(t, []string{"project/child.jsonl"}, paths)
			assert.Empty(t, plan.RootAliases)
		})
	}
}

// A parent reached through an alternate spelling of the root whose directory
// name holds a control character needs a root alias that no manifest can carry.
// Only that dependency is omitted: the primary is still captured, nothing is
// reserved for the omitted path, and the plan stays acceptable to the raw path
// and root alias contracts that capture enforces downstream.
func TestPiRawCaptureOmitsDependencyWithUnrepresentableAlias(t *testing.T) {
	for _, tc := range []struct {
		name      string
		child     string
		parent    string
		wantPaths []string
	}{
		{
			name:      "parent only reachable through the alias",
			child:     "project/child.jsonl",
			parent:    "other/parent.jsonl",
			wantPaths: []string{"project/child.jsonl"},
		},
		{
			// The structural parent is probed after the explicit reference, so it
			// is captured only if the omitted spelling claimed nothing.
			name:      "structural parent is still captured without the alias",
			child:     "project/parent/task/run-0/session.jsonl",
			parent:    "project/parent.jsonl",
			wantPaths: []string{"project/parent/task/run-0/session.jsonl", "project/parent.jsonl"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			odd := filepath.Join(t.TempDir(), "odd\nlink")
			if err := os.Symlink(root, odd); err != nil {
				t.Skipf("symlink with a control character is not supported: %v", err)
			}
			writePiRawFixture(t, filepath.Join(root, filepath.FromSlash(tc.parent)), `{"type":"session","id":"parent-header"}`+"\n")
			child := filepath.Join(root, filepath.FromSlash(tc.child))
			reference := filepath.Join(odd, filepath.FromSlash(tc.parent))
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")

			plan, paths := planPiRawCapture(t, AgentPi, []string{root}, child)

			assert.ElementsMatch(t, tc.wantPaths, paths)
			assert.Empty(t, plan.RootAliases)
		})
	}
}
