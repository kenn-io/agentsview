//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package parser

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestPiRawCaptureOmitsOutsideParentProperty(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			hegel.Test(t, func(ht *hegel.T) {
				name := strconv.FormatUint(hegel.Draw(ht, hegel.Integers(uint64(0), uint64(math.MaxUint64))), 16)
				extraRoot := hegel.Draw(ht, hegel.Booleans())
				root := t.TempDir()
				outside := t.TempDir()
				parent := filepath.Join(outside, name+".jsonl")
				require.NoError(ht, os.WriteFile(parent, []byte(`{"type":"session","id":"outside-header"}`+"\n"), 0o600))
				dir := root
				if agent != AgentPrimeAgent {
					dir = filepath.Join(root, "project")
				}
				require.NoError(ht, os.MkdirAll(dir, 0o700))
				child := filepath.Join(dir, "child.jsonl")
				require.NoError(ht, os.WriteFile(child, []byte(`{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n"), 0o600))
				roots := []string{root}
				if extraRoot {
					roots = append(roots, outside)
				}
				provider, _ := NewProvider(agent, ProviderConfig{Roots: roots})
				sources, err := RawCaptureSourcesForChangedPath(ht.Context(), provider, ChangedPathRequest{Path: child})
				require.NoError(ht, err)
				require.Len(ht, sources, 1)
				plan, supported, err := ResolveRawCapturePlan(ht.Context(), provider, sources[0])
				require.NoError(ht, err)
				require.True(ht, supported)
				require.Len(ht, plan.Entries, 1)
				assert.Equal(ht, "child.jsonl", filepath.Base(plan.Entries[0].Path))
			}, hegel.WithTestCases(1000))
		})
	}
}

// Streaming inventory and primary-event classification preserve native layouts.
func TestPiRawCaptureLayoutProperty(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			hegel.Test(t, func(ht *hegel.T) {
				parts := hegel.Draw(ht, hegel.Lists(hegel.Integers(uint64(0), uint64(math.MaxUint64))))
				if len(parts) > 16 {
					parts = parts[:16]
				}
				repeated := hegel.Draw(ht, hegel.Booleans())
				root := t.TempDir()
				dir := root
				for _, part := range parts {
					dir = filepath.Join(dir, strconv.FormatUint(part, 16))
				}
				require.NoError(ht, os.MkdirAll(dir, 0o700))
				file := filepath.Join(dir, "session.jsonl")
				require.NoError(ht, os.WriteFile(file, []byte(`{"type":"session","id":"layout-session"}`+"\n"), 0o600))
				roots := []string{root}
				if repeated {
					roots = append(roots, root)
				}
				provider, _ := NewProvider(agent, ProviderConfig{Roots: roots})
				discovery, err := DiscoverRawCaptureSources(ht.Context(), provider)
				require.NoError(ht, err)
				require.True(ht, discovery.Complete)
				changed, err := RawCaptureSourcesForChangedPath(ht.Context(), provider, ChangedPathRequest{Path: file})
				require.NoError(ht, err)
				accepted := true
				switch agent {
				case AgentPrimeAgent:
					accepted = len(parts) == 0
				case AgentOMP:
					accepted = len(parts) > 0
				default:
				}
				if accepted {
					require.Len(ht, discovery.Sources, 1)
					require.Len(ht, changed, 1)
					assert.Equal(ht, file, discovery.Sources[0].Key)
					assert.Equal(ht, file, changed[0].Key)
					assert.Equal(ht, agent, discovery.Sources[0].Provider)
				} else {
					assert.Empty(ht, discovery.Sources)
					assert.Empty(ht, changed)
				}
			}, hegel.WithTestCases(100))
		})
	}
}

// A referenced directory or escaping symlink cannot become a captured file.
func TestPiRawCaptureOmitsUnsafeDependencyProperty(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			hegel.Test(t, func(ht *hegel.T) {
				name := strconv.FormatUint(hegel.Draw(ht, hegel.Integers(uint64(0), uint64(math.MaxUint64))), 16)
				symlink := hegel.Draw(ht, hegel.Booleans())
				root := t.TempDir()
				dir := root
				if agent != AgentPrimeAgent {
					dir = filepath.Join(root, "project")
				}
				require.NoError(ht, os.MkdirAll(dir, 0o700))
				parent := filepath.Join(dir, name+".jsonl")
				if symlink {
					outside := t.TempDir()
					target := filepath.Join(outside, "parent.jsonl")
					require.NoError(ht, os.WriteFile(target, []byte(`{"type":"session","id":"outside"}`+"\n"), 0o600))
					require.NoError(ht, os.Symlink(target, parent))
				} else {
					require.NoError(ht, os.Mkdir(parent, 0o700))
				}
				child := filepath.Join(dir, "child.jsonl")
				require.NoError(ht, os.WriteFile(child, []byte(`{"type":"session","id":"child","parentSession":`+strconv.Quote(name+".jsonl")+"}\n"), 0o600))
				provider, _ := NewProvider(agent, ProviderConfig{Roots: []string{root}})
				sources, err := RawCaptureSourcesForChangedPath(ht.Context(), provider, ChangedPathRequest{Path: child})
				require.NoError(ht, err)
				require.Len(ht, sources, 1)
				plan, supported, err := ResolveRawCapturePlan(ht.Context(), provider, sources[0])
				require.NoError(ht, err)
				require.True(ht, supported)
				require.Len(ht, plan.Entries, 1)
				assert.Equal(ht, "child.jsonl", filepath.Base(plan.Entries[0].Path))
			}, hegel.WithTestCases(1000))
		})
	}
}

// A validated in-root symlink is a supported physical file, whether its target
// is absolute or relative and whether it supplies the primary or parent.
func TestPiRawCaptureSafeSymlinkProperty(t *testing.T) {
	for _, agent := range []AgentType{AgentPi, AgentOMP, AgentOMO, AgentStepCode, AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			hegel.Test(t, func(ht *hegel.T) {
				id := strconv.FormatUint(hegel.Draw(ht, hegel.Integers(uint64(0), uint64(math.MaxUint64))), 16)
				primaryLink := hegel.Draw(ht, hegel.Booleans())
				absolute := hegel.Draw(ht, hegel.Booleans())
				root := t.TempDir()
				dir := root
				if agent != AgentPrimeAgent {
					dir = filepath.Join(root, "project")
				}
				require.NoError(ht, os.MkdirAll(dir, 0o700))
				target := filepath.Join(root, "data", id+".jsonl")
				require.NoError(ht, os.MkdirAll(filepath.Dir(target), 0o700))
				targetID := "parent-" + id
				if primaryLink {
					targetID = "child-" + id
				}
				require.NoError(ht, os.WriteFile(target, []byte(`{"type":"session","id":`+strconv.Quote(targetID)+"}\n"), 0o600))
				child := filepath.Join(dir, "child.jsonl")
				link := filepath.Join(dir, "parent.jsonl")
				if primaryLink {
					link = child
				}
				linkTarget := target
				if !absolute {
					var err error
					linkTarget, err = filepath.Rel(dir, target)
					require.NoError(ht, err)
				}
				require.NoError(ht, os.Symlink(linkTarget, link))
				if !primaryLink {
					require.NoError(ht, os.WriteFile(child, []byte(`{"type":"session","id":"child","parentSession":"parent.jsonl"}`+"\n"), 0o600))
				}
				provider, _ := NewProvider(agent, ProviderConfig{Roots: []string{root}})
				sources, err := RawCaptureSourcesForChangedPath(ht.Context(), provider, ChangedPathRequest{Path: child})
				require.NoError(ht, err)
				require.Len(ht, sources, 1)
				plan, supported, err := ResolveRawCapturePlan(ht.Context(), provider, sources[0])
				require.NoError(ht, err)
				require.True(ht, supported)
				prefix := "project/"
				if agent == AgentPrimeAgent {
					prefix = ""
				}
				expected := []string{prefix + "child.jsonl"}
				if !primaryLink {
					expected = append(expected, prefix+"parent.jsonl")
				}
				var paths []string
				for _, entry := range plan.Entries {
					paths = append(paths, entry.Path)
				}
				assert.ElementsMatch(ht, expected, paths)
			}, hegel.WithTestCases(1000))
		})
	}
}
