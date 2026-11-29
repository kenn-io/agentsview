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
	"go.kenn.io/agentsview/internal/rawpath"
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

func TestPiRawCaptureFamily(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dir, prefix := piFamilyLayout(agent, root)
			parent := filepath.Join(dir, "parent-file.jsonl")
			child := filepath.Join(dir, "child.jsonl")
			writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
			writePiRawFixture(t, child, `{"type":"session","id":"child-header","parentSession":"parent-file.jsonl"}`+"\n"+`{"type":"message","id":"u1","message":{"role":"user","content":"capture this"}}`+"\n")
			provider, ok := NewProvider(agent, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.True(t, discovery.Complete)
			require.Len(t, discovery.Sources, 2)
			var source SourceRef
			for _, s := range discovery.Sources {
				if s.DisplayPath == child {
					source = s
				}
			}
			require.NotEmpty(t, source.Key)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, plan.Entries, 2)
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
			assert.ElementsMatch(t, []string{prefix + "parent-file.jsonl", prefix + "child.jsonl"}, paths)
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

func TestPiRawCaptureSkipsEscapingPrimaryAndKeepsHealthySibling(t *testing.T) {
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	healthy := filepath.Join(root, "healthy.jsonl")
	writePiRawFixture(t, healthy, `{"type":"session","id":"healthy"}`+"\n")
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
	unsafe := filepath.Join(root, "unsafe.jsonl")
	require.NoError(t, os.Symlink(outside, unsafe))
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: unsafe})
	require.NoError(t, err)
	assert.Empty(t, sources)
	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
	var incomplete DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	assert.False(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	assert.Equal(t, healthy, discovery.Sources[0].DisplayPath)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, healthy, plan.Entries[0].LocalPath)
}

func TestPiRawCaptureContinuesAfterUnavailableRoot(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	healthy := filepath.Join(root, "healthy")
	transcript := filepath.Join(healthy, "session.jsonl")
	writePiRawFixture(t, transcript, `{"type":"session","id":"healthy"}`+"\n")
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{missing, healthy}})
	require.True(t, ok)

	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
	var incomplete DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	assert.False(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	assert.Equal(t, transcript, discovery.Sources[0].DisplayPath)
}

func TestPiRawCaptureUsesNestedRootWhenEarlierRootCannotBeListed(t *testing.T) {
	parent := t.TempDir()
	nested := filepath.Join(parent, "nested")
	transcript := filepath.Join(nested, "session.jsonl")
	writePiRawFixture(t, transcript, `{"type":"session","id":"nested"}`+"\n")
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{parent, nested}})
	require.True(t, ok)

	readErr := errors.New("injected directory read failure")
	ctx := withStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
		if filepath.Clean(dir) == filepath.Clean(parent) {
			return readErr
		}
		return streamDirectoryEntriesDirect(ctx, dir, yield)
	})
	discovery, err := DiscoverRawCaptureSources(ctx, provider)
	var incomplete DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.ErrorIs(t, err, readErr)
	assert.False(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	assert.Equal(t, transcript, discovery.Sources[0].Key)
	source, ok := discovery.Sources[0].Opaque.(JSONLSource)
	require.True(t, ok)
	assert.Equal(t, nested, source.Root)
}

// A parent is followed only to a regular file the filesystem places inside the
// root. An absolute parent outside it and a symlink escaping it are omitted,
// even when another configured root holds the target; an absolute symlink to a
// file inside it is captured under its own name. The Hegel properties cover the
// same boundary only where the hegel build tag applies.
func TestPiRawCaptureParentBoundary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, root string) (child string, roots []string)
		want  []string
	}{
		{"absolute parent outside the root", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "parent.jsonl")
			writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(outside)+"}\n")
			return child, []string{root, filepath.Dir(outside)}
		}, []string{"child.jsonl"}},
		{"symlink escaping the root", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "parent.jsonl")
			writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
			link := filepath.Join(root, "parent.jsonl")
			require.NoError(t, os.Symlink(outside, link))
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(link)+"}\n")
			return child, []string{root, filepath.Dir(outside)}
		}, []string{"child.jsonl"}},
		{"absolute symlink to a parent inside the root", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			target := filepath.Join(root, "data/target.jsonl")
			writePiRawFixture(t, target, `{"type":"session","id":"parent-header"}`+"\n")
			require.NoError(t, os.Symlink(target, filepath.Join(root, "parent.jsonl")))
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":"parent.jsonl"}`+"\n")
			return child, []string{root}
		}, []string{"child.jsonl", "parent.jsonl"}},
		{"absolute symlink primary inside the root", func(t *testing.T, root string) (string, []string) {
			t.Helper()
			target := filepath.Join(root, "data/target.jsonl")
			writePiRawFixture(t, target, `{"type":"session","id":"child"}`+"\n")
			child := filepath.Join(root, "child.jsonl")
			require.NoError(t, os.Symlink(target, child))
			return child, []string{root}
		}, []string{"child.jsonl"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child, roots := tc.build(t, t.TempDir())
			_, paths := planPiRawCapture(t, AgentPi, roots, child)
			assert.ElementsMatch(t, tc.want, paths)
		})
	}
}

func TestPiRawCaptureRetainsMalformedFallbackRead(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "other/parent.jsonl")
	writePiRawFixture(t, parent, `{"type":"session","id":"authoritative"}`+"\n")
	sibling := filepath.Join(root, "project/parent.jsonl")
	writePiRawFixture(t, sibling, "invalid parent header\n")
	child := filepath.Join(root, "project/child.jsonl")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	sources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	paths := []string{}
	for _, e := range plan.Entries {
		paths = append(paths, e.Path)
	}
	assert.ElementsMatch(t, []string{"project/child.jsonl", "other/parent.jsonl", "project/parent.jsonl"}, paths)
}

func TestPiRawCaptureConfinesTraversal(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		t.Run(map[bool]string{false: "escape", true: "cycle"}[cycle], func(t *testing.T) {
			root := t.TempDir()
			target := t.TempDir()
			healthy := filepath.Join(root, "healthy.jsonl")
			writePiRawFixture(t, healthy, `{"type":"session","id":"healthy"}`+"\n")
			writePiRawFixture(t, filepath.Join(target, "outside.jsonl"), `{"type":"session","id":"outside"}`+"\n")
			if cycle {
				target = root
			}
			require.NoError(t, os.Symlink(target, filepath.Join(root, "linked")))
			provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
			visited := 0
			sentinel := errors.New("test traversal guard")
			ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error {
				visited++
				if visited > 50 {
					return sentinel
				}
				return nil
			})
			discovery, err := DiscoverRawCaptureSources(ctx, provider)
			require.Error(t, err)
			require.NotErrorIs(t, err, sentinel)
			assert.False(t, discovery.Complete)
			require.Len(t, discovery.Sources, 1)
			assert.Equal(t, healthy, discovery.Sources[0].DisplayPath)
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

func TestPiRawCaptureOmitsAmbiguousPrimarySuffix(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dir, _ := piFamilyLayout(agent, root)
			child := filepath.Join(dir, "child.jsonl")
			suffix := strings.TrimLeft(strings.TrimPrefix(child, filepath.VolumeName(child)), string(filepath.Separator))
			parent := filepath.Join(root, suffix)
			writePiRawFixture(t, parent, `{"type":"session","id":"different-parent"}`+"\n")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			provider, _ := NewProvider(agent, ProviderConfig{Roots: []string{root}})
			sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, plan.Entries, 1)
			assert.Equal(t, filepath.ToSlash(strings.TrimPrefix(child, root+string(filepath.Separator))), plan.Entries[0].Path)
		})
	}
}

// The structural parent of a nested child is captured with it, once, under the
// spelling the filesystem verifies. A reference whose spelling differs from the
// structural parent only by letter case ships the structural entry whether the
// filesystem verifies one directory entry or the reference names nothing, so
// replay never has to guess between them; a parent present only under the
// reference's spelling stays as is. Every row keeps the filesystem precondition
// it needs and skips without it, so each polarity runs on the platforms that
// have it.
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
					{"verified case-insensitive alias", "parent.jsonl", false, "project/parent.jsonl"},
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
						assert.ElementsMatch(t, []string{tc.want, childRel}, paths)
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

func TestPiRawCaptureOmitsUnmappableParentSymlink(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parents", "parent.jsonl")
	child := filepath.Join(root, "project", "child.jsonl")
	outside := filepath.Join(t.TempDir(), "renamed.jsonl")
	writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	if err := os.Symlink(parent, outside); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(outside)+"}\n")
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
	assert.Empty(t, plan.RootAliases)
}

func TestPiRawCaptureIgnoresUnverifiableOutsideParent(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "loop.jsonl")
	if err := os.Symlink(outside, outside); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	child := filepath.Join(root, "project", "child.jsonl")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(outside)+"}\n")
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Empty(t, plan.RootAliases)
}

// Malformed headers remain capturable without following a readable parent hint.
func TestPiRawCapturePlanKeepsMalformedFilesWithoutFollowingParentHints(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dir, _ := piFamilyLayout(agent, root)
			writePiRawFixture(t, filepath.Join(dir, "parent.jsonl"), `{"type":"session","id":"parent"}`+"\n")
			provider, _ := NewProvider(agent, ProviderConfig{Roots: []string{root}})
			for _, tc := range []struct{ name, contents string }{
				{"invalid-header", "invalid session header\n"},
				{"truncated-parent-hint", `{"type":"session","parentSession":"parent.jsonl","payload":"truncated"` + "\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					child := filepath.Join(dir, tc.name+".jsonl")
					writePiRawFixture(t, child, tc.contents)
					discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
					require.NoError(t, err)
					require.True(t, discovery.Complete)
					var found bool
					for _, source := range discovery.Sources {
						found = found || source.DisplayPath == child
					}
					assert.True(t, found, "malformed transcript must remain discoverable")
					sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
					require.NoError(t, err)
					require.Len(t, sources, 1)
					plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
					require.NoError(t, err)
					require.True(t, supported)
					require.Len(t, plan.Entries, 1)
					assert.Equal(t, tc.name+".jsonl", filepath.Base(plan.Entries[0].Path))
				})
			}
		})
	}
}

// A branch reference suppresses an otherwise readable parent dependency.
func TestPiRawCaptureBranchPrecedenceSkipsReadableParent(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dir, _ := piFamilyLayout(agent, root)
			writePiRawFixture(t, filepath.Join(dir, "parent.jsonl"), `{"type":"session","id":"parent"}`+"\n")
			child := filepath.Join(dir, "child.jsonl")
			writePiRawFixture(t, child, `{"type":"session","id":"child","branchedFrom":"branch.jsonl","parentSession":"parent.jsonl"}`+"\n")
			provider, _ := NewProvider(agent, ProviderConfig{Roots: []string{root}})
			sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, plan.Entries, 1)
			assert.Equal(t, "child.jsonl", filepath.Base(plan.Entries[0].Path))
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

// A directory whose name differs only by case is not the root unless the
// filesystem says it is the same directory. Windows folds case when it compares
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

func TestPiRootRelative(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Sessions")
	for _, tc := range []struct {
		name      string
		candidate string
		rel       string
		ok        bool
	}{
		{"exact spelling", filepath.Join(root, "a", "b.jsonl"), filepath.Join("a", "b.jsonl"), true},
		{"unclean spelling", root + string(filepath.Separator) + "a" + string(filepath.Separator) + ".." + string(filepath.Separator) + "b.jsonl", "b.jsonl", true},
		{"root itself", root, "", false},
		{"sibling directory", filepath.Join(filepath.Dir(root), "other", "b.jsonl"), "", false},
		{"parent directory", filepath.Dir(root), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel, ok := piRootRelative(root, tc.candidate)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.rel, rel)
		})
	}
}

// Capture follows the lookups that identity resolution makes. A sibling whose
// header follows an oversized record is not a readable parent, so local parsing
// goes on to read the stored absolute parent, and capture must carry it too.
func TestPiRawCaptureCarriesParentProbedAfterOversizedSibling(t *testing.T) {
	root := t.TempDir()
	sibling := filepath.Join(root, "project", "parent.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sibling), 0o700))
	file, err := os.Create(sibling)
	require.NoError(t, err)
	require.NoError(t, file.Truncate((64<<20)+1))
	_, err = file.Seek(0, io.SeekEnd)
	require.NoError(t, err)
	_, err = file.WriteString("\n" + `{"type":"session","id":"sibling-header"}` + "\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	stored := filepath.Join(root, "other", "parent.jsonl")
	writePiRawFixture(t, stored, `{"type":"session","id":"stored-header"}`+"\n")
	child := filepath.Join(root, "project", "child.jsonl")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(stored)+"}\n")

	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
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
	assert.ElementsMatch(t, []string{"project/child.jsonl", "project/parent.jsonl", "other/parent.jsonl"}, paths)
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
			files, directories := map[string]string{}, map[string]string{}
			for _, entry := range plan.Entries {
				require.NoError(t, rawpath.Validate(entry.Path, rawpath.DefaultMaxBytes), entry.Path)
				require.NoError(t, rawpath.ClaimEntry(entry.Path, files, directories), entry.Path)
			}
			for _, alias := range plan.RootAliases {
				require.NoError(t, rawpath.ValidateRootAlias(alias, rawpath.DefaultMaxBytes), alias)
			}
		})
	}
}
