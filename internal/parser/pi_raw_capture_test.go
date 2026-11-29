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

func TestPiRawCaptureFamily(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dir := root
			if agent != AgentPrimeAgent {
				dir = filepath.Join(root, "project")
			}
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
			prefix := ""
			if agent != AgentPrimeAgent {
				prefix = "project/"
			}
			assert.ElementsMatch(t, []string{prefix + "parent-file.jsonl", prefix + "child.jsonl"}, paths)
		})
	}
}

func TestPiRawCapturePhysicalDiscovery(t *testing.T) {
	root := t.TempDir()
	bad := filepath.Join(root, "invalid.jsonl")
	writePiRawFixture(t, bad, "malformed physical bytes\n")
	provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root, root}})
	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, discovery.Complete)
	require.Len(t, discovery.Sources, 1)
	_, supported, err := ResolveRawCapturePlan(t.Context(), provider, discovery.Sources[0])
	require.NoError(t, err)
	assert.True(t, supported)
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
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "unsafe.jsonl")))
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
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

func TestPiRawCaptureParentBoundary(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		t.Run(map[bool]string{false: "absolute", true: "symlink"}[symlink], func(t *testing.T) {
			root := t.TempDir()
			outside := filepath.Join(t.TempDir(), "parent.jsonl")
			writePiRawFixture(t, outside, `{"type":"session","id":"outside"}`+"\n")
			ref := outside
			if symlink {
				ref = filepath.Join(root, "parent.jsonl")
				require.NoError(t, os.Symlink(outside, ref))
			}
			child := filepath.Join(root, "child.jsonl")
			body := `{"type":"session","id":"child","parentSession":` + strconv.Quote(ref) + "}\n"
			writePiRawFixture(t, child, body)
			provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root, filepath.Dir(outside)}})
			sources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			require.Len(t, plan.Entries, 1)
			assert.Equal(t, "child.jsonl", plan.Entries[0].Path)
		})
	}
}

func TestPiRawCaptureStructuralParents(t *testing.T) {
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
			provider, _ := NewProvider(tc.agent, ProviderConfig{Roots: []string{root}})
			sources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			assert.Len(t, plan.Entries, 2)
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
			dir := root
			if agent != AgentPrimeAgent {
				dir = filepath.Join(root, "project")
			}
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

func TestPiRawCaptureAllowsAbsoluteInRootSymlink(t *testing.T) {
	for _, primaryLink := range []bool{false, true} {
		t.Run(map[bool]string{false: "parent", true: "primary"}[primaryLink], func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "data/target.jsonl")
			child := filepath.Join(root, "child.jsonl")
			if primaryLink {
				writePiRawFixture(t, target, `{"type":"session","id":"child"}`+"\n")
				require.NoError(t, os.Symlink(target, child))
			} else {
				writePiRawFixture(t, target, `{"type":"session","id":"parent-header"}`+"\n")
				require.NoError(t, os.Symlink(target, filepath.Join(root, "parent.jsonl")))
				writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":"parent.jsonl"}`+"\n")
			}
			provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
			sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			expected := []string{"child.jsonl"}
			if !primaryLink {
				expected = append(expected, "parent.jsonl")
			}
			var paths []string
			for _, entry := range plan.Entries {
				paths = append(paths, entry.Path)
			}
			assert.ElementsMatch(t, expected, paths)
		})
	}
}

func TestPiRawCaptureDeduplicatesEquivalentParentReads(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "project/parent.jsonl")
			child := filepath.Join(root, "project/parent/task/run-0/session.jsonl")
			writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
			reference := root + string(filepath.Separator) + "project" + string(filepath.Separator) + "." + string(filepath.Separator) + "parent.jsonl"
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			provider, _ := NewProvider(agent, ProviderConfig{Roots: []string{root}})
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
			assert.ElementsMatch(t, []string{"project/parent.jsonl", "project/parent/task/run-0/session.jsonl"}, paths)
		})
	}
}

func TestPiRawCaptureOmitsCaseCollidingHardLinks(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "project", "Parent.jsonl")
	structuralParent := filepath.Join(root, "project", "parent.jsonl")
	writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	if err := os.Link(parent, structuralParent); err != nil {
		t.Skip("requires case-sensitive paths and hard-link support")
	}
	child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, _ := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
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
	// The server rejects two entries that differ only by letter case, so a
	// distinct physical entry colliding under the platform key is omitted
	// instead of making the whole plan impossible to upload.
	require.Len(t, paths, 2, "one case-colliding spelling must be omitted")
	assert.Contains(t, paths, "project/parent/task/run-0/session.jsonl")
	keys := map[string]string{}
	for _, entryPath := range paths {
		key := rawpath.PlatformKey(entryPath)
		assert.NotContains(t, keys, key, "%q and %q collide under the platform key", entryPath, keys[key])
		keys[key] = entryPath
	}
}

func TestOMPRawCaptureDeduplicatesCaseAliasAcrossConfiguredRootSymlink(t *testing.T) {
	canonicalRoot := t.TempDir()
	configuredRoot := filepath.Join(t.TempDir(), "sessions")
	if err := os.Symlink(canonicalRoot, configuredRoot); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	parent := filepath.Join(canonicalRoot, "project", "parent.jsonl")
	child := filepath.Join(canonicalRoot, "project", "parent", "worker.jsonl")
	writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+
		strconv.Quote(filepath.Join(canonicalRoot, "project", "Parent.jsonl"))+"}\n")
	parentInfo, err := os.Stat(parent)
	require.NoError(t, err)
	caseAliasInfo, err := os.Stat(filepath.Join(canonicalRoot, "project", "Parent.jsonl"))
	if err != nil || !os.SameFile(parentInfo, caseAliasInfo) {
		t.Skip("requires a case-insensitive filesystem")
	}

	provider, ok := NewProvider(AgentOMP, ProviderConfig{Roots: []string{configuredRoot}})
	require.True(t, ok)
	configuredChild := filepath.Join(configuredRoot, "project", "parent", "worker.jsonl")
	sources, err := RawCaptureSourcesForChangedPath(
		t.Context(), provider, ChangedPathRequest{Path: configuredChild},
	)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	// The structural parent is already captured under the configured spelling,
	// so the redundant alternate-root reference needs no alias and stays v1.
	assert.Empty(t, plan.RootAliases)
	var paths []string
	for _, entry := range plan.Entries {
		paths = append(paths, entry.Path)
	}
	assert.ElementsMatch(t, []string{
		"project/parent.jsonl",
		"project/parent/worker.jsonl",
	}, paths, "one case-insensitive directory entry must produce one manifest entry")
}

// An OMP reference whose spelling differs from the structural parent only by
// letter case ships the structural entry whether the filesystem verifies one
// directory entry or the reference names nothing, so replay never has to guess
// between them. A parent present only under the reference's spelling stays as is.
func TestOMPRawCaptureCaseSpellingOfStructuralParent(t *testing.T) {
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
			child := filepath.Join(root, "project", "parent", "worker.jsonl")
			writePiRawFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
			writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			structuralInfo, structuralErr := os.Stat(structural)
			referenceInfo, referenceErr := os.Stat(reference)
			caseInsensitive := structuralErr == nil && referenceErr == nil && os.SameFile(structuralInfo, referenceInfo)
			if caseInsensitive == tc.caseSensitive {
				t.Skipf("requires a case-sensitive=%v filesystem", tc.caseSensitive)
			}
			provider, ok := NewProvider(AgentOMP, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := RawCaptureSourcesForChangedPath(t.Context(), provider, ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			assert.Empty(t, plan.RootAliases)
			var paths []string
			for _, entry := range plan.Entries {
				paths = append(paths, entry.Path)
			}
			assert.ElementsMatch(t, []string{tc.want, "project/parent/worker.jsonl"}, paths)
		})
	}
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
			dir := root
			if agent != AgentPrimeAgent {
				dir = filepath.Join(root, "project")
			}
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
			dir := root
			if agent != AgentPrimeAgent {
				dir = filepath.Join(root, "project")
			}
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
			dir, childPath := root, "child.jsonl"
			if agent != AgentPrimeAgent {
				dir, childPath = filepath.Join(root, "project"), "project/child.jsonl"
			}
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

func TestPiRawCaptureCaseOnlyRootSpellingOfCapturedParentNeedsNoAlias(t *testing.T) {
	root, alternate := caseOnlyRootFixture(t)
	writePiRawFixture(t, filepath.Join(root, "project", "parent.jsonl"), `{"type":"session","id":"parent-header"}`+"\n")
	child := filepath.Join(root, "project", "parent", "worker.jsonl")
	reference := filepath.Join(alternate, "project", "parent.jsonl")
	writePiRawFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
	provider, ok := NewProvider(AgentOMP, ProviderConfig{Roots: []string{root}})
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
	assert.ElementsMatch(t, []string{"project/parent.jsonl", "project/parent/worker.jsonl"}, paths)
	assert.Empty(t, plan.RootAliases, "the structural parent already resolves under the configured spelling")
}

// A directory whose name differs only by case is not the root unless the
// filesystem says it is the same directory.
func TestPiRawCaptureCaseDistinctRootIsOutside(t *testing.T) {
	assertCaseDistinctRootIsOutside(t, t.TempDir(), false)
}

// Windows folds case when it compares path elements, even in a directory marked
// case-sensitive, so the distinct root must be rejected by its identity.
func TestPiRawCaptureCaseDistinctRootIsOutsideOnCaseSensitiveWindowsDirectory(t *testing.T) {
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

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0], Fingerprint: SourceFingerprint{Key: child}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "pi:stored-header", outcome.Results[0].Result.Session.ParentSessionID)
}
