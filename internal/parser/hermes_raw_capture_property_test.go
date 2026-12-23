//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package parser

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

// Hosted parsing reproduces the client's cron-scope home, so both derivations
// must agree on every native absolute path the client can produce.
func TestHermesRawClientHomePropertyMatchesLocalHome(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	segment := hegel.Text().Alphabet("abcXYZ019_-. ").MinSize(1).MaxSize(8)
	hegel.Test(t, func(ht *hegel.T) {
		parts := hegel.Draw(ht, hegel.Lists(segment).MinSize(0).MaxSize(4))
		leaf := hegel.Draw(ht, hegel.SampledFrom([]string{"state.db", "sessions/one.jsonl", "sessions/session_two.json", "one.jsonl"}))
		root := base
		if len(parts) == 0 && runtime.GOOS == "windows" {
			// Exercise Windows drive roots (e.g. C:\state.db, C:\sessions\one.jsonl).
			if vol := filepath.VolumeName(base); vol != "" {
				root = vol + `\`
			}
		}
		elems := append([]string{root}, parts...)
		sourcePath := filepath.Join(append(elems, filepath.FromSlash(leaf))...)
		assert.Equal(ht, hermesLocalHome(sourcePath), hermesRawClientHome(sourcePath))
	}, hegel.WithTestCases(500))
}
