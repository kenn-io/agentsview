package friction

import (
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/serdejson"
)

// CanonicalSummaryJSON re-renders a summary JSON document in the byte form
// RenderSummaryJSON produces (serde pretty, sorted keys, trailing newline),
// so a summary that crossed the HTTP API prints the same bytes as the store.
func CanonicalSummaryJSON(raw []byte) ([]byte, error) {
	return CanonicalSummaryJSONWith(raw, nil)
}

// CanonicalSummaryJSONWith renders like CanonicalSummaryJSON after setting the
// extra top-level keys. Callers use it for display-only keys that stored
// digests never carry.
func CanonicalSummaryJSONWith(raw []byte, extra map[string]any) ([]byte, error) {
	v, err := serdejson.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("decoding friction summary: %w", err)
	}
	if len(extra) > 0 {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("friction summary is not a JSON object")
		}
		for k, e := range extra {
			m[k] = e
		}
	}
	out, err := serdejson.Pretty(v)
	if err != nil {
		return nil, fmt.Errorf("encoding friction summary: %w", err)
	}
	return append(out, '\n'), nil
}
