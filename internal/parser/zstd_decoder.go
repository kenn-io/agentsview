package parser

import (
	"io"
	"path/filepath"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// zstd limits shared by every session source. They sit far above anything an
// agent writes and only stop a corrupt frame header from reserving memory:
// klauspost's defaults allow a 512 MiB window and 64 GiB of output, and
// DecodeAll allocates a frame's declared content size before decoding. A
// frame over either limit fails its own source instead of the process.
const (
	zstdDecoderMaxWindow = 64 << 20
	zstdDecoderMaxMemory = 128 << 20
)

// newZstdStreamDecoder returns a sequential, low-memory decoder for one
// compressed file read once from start to end.
func newZstdStreamDecoder(src io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(
		src,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxMemory(zstdDecoderMaxMemory),
		zstd.WithDecoderMaxWindow(zstdDecoderMaxWindow),
	)
}

// DecodeSource returns the text of a provider source file: decoded when path
// names a zstd file, as Codex (.zst) and DeepSeek Harness (.zstd) write, and src
// itself otherwise. Closing the result does not close src.
func DecodeSource(path string, src io.Reader) (io.ReadCloser, error) {
	if ext := filepath.Ext(path); ext != ".zst" && ext != ".zstd" {
		return io.NopCloser(src), nil
	}
	decoder, err := newZstdStreamDecoder(src)
	if err != nil {
		return nil, err
	}
	return decoder.IOReadCloser(), nil
}

// zstdBlobDecoder is shared by in-memory DecodeAll callers. Its default
// concurrency lets one decode per CPU run at once, so parallel sync workers
// do not queue behind each other.
var zstdBlobDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(
		nil,
		zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxMemory(zstdDecoderMaxMemory),
		zstd.WithDecoderMaxWindow(zstdDecoderMaxWindow),
	)
})
