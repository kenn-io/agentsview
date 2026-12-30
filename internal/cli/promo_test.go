package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/promo"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestDesktopBetaNotice(t *testing.T) {
	line := promo.Text + " " + promo.URL + "\n"
	for _, tc := range []struct {
		name                 string
		ci                   string
		disabled             bool
		stdoutTTY, stderrTTY bool
		want                 string
	}{
		{name: "interactive", stdoutTTY: true, stderrTTY: true, want: line},
		{name: "stdout redirected", stderrTTY: true},
		{name: "stderr redirected", stdoutTTY: true},
		{name: "CI", ci: "true", stdoutTTY: true, stderrTTY: true},
		{name: "opted out", disabled: true, stdoutTTY: true, stderrTTY: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.IsolateUserConfigDir(t)
			t.Setenv("CI", tc.ci)
			dir := t.TempDir()
			var stdout, stderr bytes.Buffer
			isTerminal := func(w io.Writer) bool {
				if w == &stdout {
					return tc.stdoutTTY
				}
				return tc.stderrTTY
			}
			showDesktopBetaNotice(dir, tc.disabled, &stdout, &stderr, isTerminal)
			assert.Equal(t, tc.want, stderr.String())
			assert.Empty(t, stdout.String())

			stderr.Reset()
			showDesktopBetaNotice(dir, tc.disabled, &stdout, &stderr, isTerminal)
			assert.Empty(t, stderr.String(), "second start")
			assert.Equal(t, tc.want == "", promo.Claim(dir), "a skipped notice stays unseen")
		})
	}
}

func TestDesktopBetaNoticeSkipsNonTerminalWriters(t *testing.T) {
	testutil.IsolateUserConfigDir(t)
	t.Setenv("CI", "")
	dir := t.TempDir()
	// A redirected stream is still a file, so only a real one tests the check.
	path := filepath.Join(t.TempDir(), "output")
	output, err := os.Create(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = output.Close() })
	ShowDesktopBetaNotice(dir, false, output, output)
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, written)
	assert.True(t, promo.Claim(dir))
}
