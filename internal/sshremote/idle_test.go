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
	synctest.Test(t, func(t *testing.T) {
		stops := 0
		w := newIdleWatch(time.Minute, func() { stops++ })
		upload := progressReader{iotest.OneByteReader(strings.NewReader("0123456789")), w}

		_, _ = upload.Read(make([]byte, 1))
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Zero(t, stops, "upload before the first wait")

		for range 10 {
			w.begin()
			time.Sleep(50 * time.Second)
			w.end()
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Zero(t, stops, "many short waits, then a long pause")

		w.begin()
		for range 5 {
			time.Sleep(50 * time.Second)
			_, _ = upload.Read(make([]byte, 1))
		}
		w.end()
		synctest.Wait()
		assert.Zero(t, stops, "upload in progress")
		require.NoError(t, w.err())

		w.begin()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		assert.Equal(t, 1, stops, "silent wait")
		assert.EqualError(t, w.err(), "the remote command sent no output for 1m0s")
	})
}

// startSSH runs body as ssh itself, so stopping it leaves nothing behind.
func startSSH(t *testing.T, body string, stdin io.Reader) *commandStream {
	t.Helper()
	path := writeExecutable(t, t.TempDir(), "ssh", "#!/bin/sh\n"+body+"\n")
	stream, err := Runner{Destination: "devbox", SSHPath: path}.Stream(t.Context(), "true", stdin)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	return stream.(*commandStream)
}

// expireNextWait makes the next silent wait run out at once.
func expireNextWait(s *commandStream) {
	s.watch.mu.Lock()
	defer s.watch.mu.Unlock()
	s.watch.idle = time.Nanosecond
}

func TestStreamStopsSilentRemoteCommand(t *testing.T) {
	t.Parallel()
	stream := startSSH(t, "echo started; exec sleep 600", nil)
	line := make([]byte, len("started\n"))
	_, err := io.ReadFull(stream, line)
	require.NoError(t, err)
	assert.Equal(t, "started\n", string(line))

	expireNextWait(stream)
	_, err = stream.Read(line)

	require.EqualError(t, err, "the remote command sent no output for 1ns")
	assert.Equal(t, "SSH remote sync failed: the remote command sent no output for 1ns", remotesync.FailureSummary(err))
	assert.False(t, remotesync.IsHostUnavailable(err))
	assert.Equal(t, err, stream.Close())
}

func TestStreamStopsRemoteCommandThatNeverExits(t *testing.T) {
	t.Parallel()
	// ssh closes its output but does not exit.
	stream := startSSH(t, "exec sleep 600 >&-", nil)
	_, err := io.ReadAll(stream)
	require.NoError(t, err)

	expireNextWait(stream)

	require.EqualError(t, stream.Close(), "the remote command sent no output for 1ns")
}

func TestStreamCountsUploadAsActivity(t *testing.T) {
	t.Parallel()
	stdin, upload := io.Pipe()
	stream := startSSH(t, "exec wc -c", stdin)
	deadline := func() time.Time {
		stream.watch.mu.Lock()
		defer stream.watch.mu.Unlock()
		return stream.watch.deadline
	}
	stream.watch.begin()
	before := deadline()

	// The second write returns only after the first one was counted.
	for range 2 {
		_, err := upload.Write([]byte("x"))
		require.NoError(t, err)
	}

	assert.True(t, deadline().After(before))
	require.NoError(t, upload.Close())
	out, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Equal(t, "2", strings.TrimSpace(string(out)))
}
