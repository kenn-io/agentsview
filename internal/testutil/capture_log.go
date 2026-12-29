package testutil

import (
	"bytes"
	"log"
	"sync"
	"testing"
)

// LogBuffer collects log output that other goroutines may still write.
type LogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *LogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the output written since the last Take.
func (b *LogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Take returns the output written since the last call of Take and empties the buffer.
func (b *LogBuffer) Take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.buf.String()
	b.buf.Reset()
	return out
}

// CaptureLog redirects the standard logger into a buffer, without a date prefix,
// until the test ends.
func CaptureLog(t *testing.T) *LogBuffer {
	t.Helper()
	output, flags := log.Writer(), log.Flags()
	buffer := &LogBuffer{}
	log.SetOutput(buffer)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	return buffer
}
