package chromehost

import (
	"encoding/binary"
	"errors"
	"io"
)

const FrameLimit = 64 << 20

// Version covers message encoding and request fields; bump both peers together
// when changing the wire format or adding a request field. A new platform does
// not need a bump (an older extension replies unsupported), and a new path
// shape on a known platform fails only that request with
// UnsupportedBrowserFetchPath, which the server maps to ErrCompatibility.
const Version = 2

// UnsupportedBrowserFetchPath is the error text shipped extensions return when
// a request path does not match their allowlist. Keep this string in sync with
// frontend/chrome-extension/worker.js.
const UnsupportedBrowserFetchPath = "Unsupported browser fetch path"

var ErrCompatibility = errors.New("Restart AgentsView if you upgraded it, run agentsview source chrome setup, reload the extension at chrome://extensions, then Sync again.") //nolint:staticcheck // Recovery instructions appear directly in the UI.

func ReadFrame(reader io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	size := binary.NativeEndian.Uint32(header[:])
	if size > FrameLimit {
		return nil, errors.New("chrome frame exceeds 64 MiB")
	}
	body := make([]byte, size)
	_, err := io.ReadFull(reader, body)
	return body, err
}

func WriteFrame(writer io.Writer, body []byte) error {
	if len(body) > FrameLimit {
		return errors.New("chrome frame exceeds 64 MiB")
	}
	var header [4]byte
	binary.NativeEndian.PutUint32(header[:], uint32(len(body)))
	frame := append(header[:], body...)
	for len(frame) > 0 {
		n, err := writer.Write(frame)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		frame = frame[n:]
	}
	return nil
}
