package main

import (
	"io"
	"log"
	"testing"
)

// restoreTestLogOutput saves the global log writer and restores it on cleanup,
// closing any file-backed writer installed during the test first so TempDir
// cleanup can remove it on Windows.
func restoreTestLogOutput(t *testing.T) {
	t.Helper()
	orig := log.Writer()
	t.Cleanup(func() {
		if closer, ok := log.Writer().(io.Closer); ok && log.Writer() != orig {
			_ = closer.Close()
		}
		log.SetOutput(orig)
	})
}
