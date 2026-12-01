package sshremote

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/remotesync"
)

func TestServeReportsUploadProgress(t *testing.T) {
	cfg, _ := serveTestConfig(t)
	in, writer := io.Pipe()
	out, receiver := io.Pipe()
	done := make(chan error, 1)
	go func() { defer receiver.Close(); done <- Serve(t.Context(), OpTargets, cfg, in, receiver) }()
	t.Cleanup(func() { _ = writer.Close(); _ = out.Close(); _ = in.Close() })
	_, err := writer.Write([]byte("{"))
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond) //nolint:kennlint // sleeptest: cross the progress reporting interval
	_, err = writer.Write([]byte(" "))
	require.NoError(t, err)
	frame := make(chan []byte, 1)
	go func() { b := make([]byte, 8); _, _ = io.ReadFull(out, b); frame <- b }()
	select {
	case b := <-frame:
		assert.Equal(t, []byte{0x50, 0x2a, 0x4d, 0x18, 0, 0, 0, 0}, b)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "remote did not report bytes received before request completion")
	}
	_, err = writer.Write([]byte(`"protocol_version":2}`))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	_, _ = io.Copy(io.Discard, out)
	<-done
}

func TestZstdCheckedAllowsProgressFrame(t *testing.T) {
	var encoded bytes.Buffer
	encoded.Write([]byte{0x50, 0x2a, 0x4d, 0x18, 0, 0, 0, 0})
	zw, err := remotesync.NewZstdWriter(&encoded, serveZstdLevel)
	require.NoError(t, err)
	_, err = zw.Write([]byte("data"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	checked := newZstdChecked(io.NopCloser(&encoded))
	defer checked.Close()
	assert.Equal(t, "data", string(decodeServeResponse(t, checked)))
}
