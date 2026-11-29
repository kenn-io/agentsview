//go:build !((linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64)))

package rawderive

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

// Platforms without the Hegel runtime cannot compile
// TestPiRawCaptureHostedRoundTripProperty, which draws unclean absolute parent
// spellings and a same-suffix parent with a companion lineage hint for every
// Pi-family agent. These two examples stand in for those draws there. The file
// does not build where the property runs, so the property is not run twice.

func TestProviderParserHostedPiNormalizedAbsoluteParent(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "project/child.jsonl")
	parent := filepath.Join(root, "other/parent.jsonl")
	reference := root + string(filepath.Separator) + "project" + string(filepath.Separator) + ".." + string(filepath.Separator) + "other" + string(filepath.Separator) + string(filepath.Separator) + "parent.jsonl"
	writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
	provider, _ := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, "pi:parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
}

func TestProviderParserHostedPiIgnoresSameSuffixCompanion(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			primary := "project/session.jsonl"
			if agent == parser.AgentPrimeAgent {
				primary = "session.jsonl"
			}
			child := filepath.Join(root, filepath.FromSlash(primary))
			parent := filepath.Join(root, "other", filepath.FromSlash(primary))
			writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header","parentSession":"./"}`+"\n")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			provider, _ := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, provider.Definition().IDPrefix+"child", hosted.Outcome.Results[0].Result.Session.ID)
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}
