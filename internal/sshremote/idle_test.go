//go:build unix

package sshremote

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/remotesync"
)

func TestIdleWatchCountsOnlySilentWaits(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		run  func(w *idleWatch)
		want bool
	}{
		{"silent wait", func(w *idleWatch) { w.begin(); time.Sleep(2 * time.Minute) }, true},
		{"many short waits", func(w *idleWatch) {
			for range 10 {
				w.begin()
				time.Sleep(50 * time.Second)
				w.end()
			}
		}, false},
		{"long pause between waits", func(w *idleWatch) { w.begin(); w.end(); time.Sleep(time.Hour) }, false},
		{"upload in progress", func(w *idleWatch) {
			upload := progressReader{iotest.OneByteReader(strings.NewReader("0123456789")), w}
			w.begin()
			for range 10 {
				time.Sleep(50 * time.Second)
				_, _ = upload.Read(make([]byte, 1))
			}
			w.end()
		}, false},
		{"upload before the first wait", func(w *idleWatch) {
			_, _ = progressReader{strings.NewReader("x"), w}.Read(make([]byte, 1))
			time.Sleep(time.Hour)
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				stops := 0
				w := newIdleWatch(time.Minute, func() { stops++ })
				tt.run(w)
				synctest.Wait()
				if tt.want {
					assert.Equal(t, 1, stops)
					assert.EqualError(t, w.err(), "the remote command sent no output for 1m0s")
				} else {
					assert.Zero(t, stops)
					assert.NoError(t, w.err())
				}
			})
		})
	}
}

// newSilentSSH runs body as ssh itself, so stopping it leaves nothing behind.
func newSilentSSH(t *testing.T, body string) string {
	t.Helper()
	return writeExecutable(t, t.TempDir(), "ssh", "#!/bin/sh\n"+body+"\n")
}

func TestRunnerStopsSilentRemoteCommand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body string }{
		{"no output", "exec sleep 600"},
		{"silent after some output", "echo started; exec sleep 600"},
		// ssh closes its output but does not exit.
		{"never exits", "exec sleep 600 >&-"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := Runner{Destination: "devbox", SSHPath: newSilentSSH(t, tt.body), idle: time.Second}

			_, err := runner.Output(t.Context(), "true", nil)

			require.EqualError(t, err, "the remote command sent no output for 1s")
			assert.Equal(t, "SSH remote sync failed: the remote command sent no output for 1s", remotesync.FailureSummary(err))
			assert.False(t, remotesync.IsHostUnavailable(err))
		})
	}
}

// slowReader is a long upload: each read takes less than the idle limit, and all
// of them together take more.
type slowReader struct{ left int }

func (r *slowReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	r.left--
	time.Sleep(400 * time.Millisecond)
	p[0] = 'x'
	return 1, nil
}

func TestRunnerCountsUploadAsActivity(t *testing.T) {
	t.Parallel()
	runner := Runner{Destination: "devbox", SSHPath: newSilentSSH(t, "exec wc -c"), idle: time.Second}

	out, err := runner.Output(t.Context(), "true", &slowReader{left: 5})

	require.NoError(t, err)
	assert.Equal(t, "5", strings.TrimSpace(string(out)))
}

func TestRunnerStreamReportsSilenceToReader(t *testing.T) {
	t.Parallel()
	runner := Runner{Destination: "devbox", SSHPath: newSilentSSH(t, "echo started; exec sleep 600"), idle: time.Second}
	stream, err := runner.Stream(t.Context(), "true", nil)
	require.NoError(t, err)

	out, readErr := io.ReadAll(stream)

	assert.Equal(t, "started\n", string(out))
	require.EqualError(t, readErr, "the remote command sent no output for 1s")
	assert.Equal(t, readErr, stream.Close())
}
