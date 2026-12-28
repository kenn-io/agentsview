package pi

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestPiRawCaptureHeaderScanStopsAfterContextCancellation(t *testing.T) {
	blanks := strings.Repeat("\n", 256*1024)
	for _, tc := range []struct {
		name   string
		checks int
		write  func(t *testing.T, root string) string
	}{
		{"primary scan", 4, func(t *testing.T, root string) string {
			t.Helper()
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, blanks+`{"type":"session","id":"child"}`+"\n")
			return child
		}},
		{"parent scan", 6, func(t *testing.T, root string) string {
			t.Helper()
			parent := filepath.Join(root, "other", "parent.jsonl")
			writePiRawFixture(t, parent, blanks)
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child,
				`{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			return child
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			child := tc.write(t, root)
			provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(
				t.Context(), provider, parser.ChangedPathRequest{Path: child},
			)
			require.NoError(t, err)
			require.Len(t, sources, 1)

			_, _, err = parser.ResolveRawCapturePlan(
				testkit.NewCancelOnErrCheckContext(t, tc.checks), provider, sources[0],
			)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}
