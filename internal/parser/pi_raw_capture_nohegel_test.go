//go:build !((linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64)))

package parser

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Platforms without the Hegel runtime cannot compile
// TestPiRawCaptureOmitsOutsideParentProperty, TestPiRawCaptureOmitsUnsafeDependencyProperty
// and TestPiRawCaptureSafeSymlinkProperty. These examples stand in for those
// draws there. The file does not build where the properties run, so the
// boundary is not exercised twice.

// A parent is followed only to a regular file the filesystem places inside the
// root. An absolute parent outside it and a symlink escaping it are omitted,
// even when another configured root holds the target; an absolute symlink to a
// file inside it is captured under its own name.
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
