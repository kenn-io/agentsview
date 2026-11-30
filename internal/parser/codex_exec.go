package parser

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
)

// CodexExecEnvelope is the structured output of a Codex-format shell call.
type CodexExecEnvelope struct {
	Output    jsontext.Value     `json:"output"`
	Metadata  *codexExecMetadata `json:"metadata"`
	SessionID jsontext.Value     `json:"session_id"`
	ChunkID   jsontext.Value     `json:"chunk_id"`
}

type codexExecMetadata struct {
	ExitCode  jsontext.Value `json:"exit_code"`
	Duration  *float64       `json:"duration_seconds"`
	SessionID jsontext.Value `json:"session_id"`
	ChunkID   jsontext.Value `json:"chunk_id"`
}

// ExitCode reports an integer exit code supplied by execution metadata.
func (e CodexExecEnvelope) ExitCode() (int, bool) {
	var code int
	if e.Metadata == nil || e.Metadata.ExitCode.Kind() != '0' || json.Unmarshal(e.Metadata.ExitCode, &code) != nil {
		return 0, false
	}
	return code, true
}

// CompletedExitCode reports a terminal execution. A successful command must
// supply output, even when it is an empty string; a failed one need not.
func (e CodexExecEnvelope) CompletedExitCode() (int, bool) {
	code, ok := e.ExitCode()
	return code, ok && !e.hasSessionID() && (code != 0 || e.Output.Kind() == '"')
}

// ParseCodexExecEnvelope recognizes the wire envelope, not arbitrary stdout JSON.
func ParseCodexExecEnvelope(text string) (CodexExecEnvelope, bool) {
	var e CodexExecEnvelope
	if !strings.HasPrefix(text, "{") || json.Unmarshal([]byte(text), &e, json.RejectUnknownMembers(true)) != nil {
		return e, false
	}
	if !isOptionalScalar(e.ChunkID) || (e.Metadata != nil && !isOptionalScalar(e.Metadata.ChunkID)) {
		return e, false
	}
	return e, e.Metadata != nil || e.hasSessionID()
}

// isAmbiguousCodexExecEnvelope reports a wire envelope rejected only for
// repeating a key, which leaves its exit code undecided.
func isAmbiguousCodexExecEnvelope(text string) bool {
	if jsontext.Value(text).IsValid() {
		return false
	}
	var e CodexExecEnvelope
	if json.Unmarshal([]byte(text), &e, json.RejectUnknownMembers(true), jsontext.AllowDuplicateNames(true)) != nil {
		return false
	}
	if !isOptionalScalar(e.ChunkID) || (e.Metadata != nil && !isOptionalScalar(e.Metadata.ChunkID)) {
		return false
	}
	return e.Metadata != nil || e.hasSessionID()
}

// codexBrokenObjectExecStatus classifies text that starts an object at EOF but
// is not valid JSON. Only a truncated wire envelope is pending: every top-level
// key and metadata field read before EOF must match the wire envelope schema,
// any non-EOF syntax error rejects the object, and at least one live handle or
// recognized metadata field must appear before the cut.
func codexBrokenObjectExecStatus(text string) string {
	dec := jsontext.NewDecoder(strings.NewReader(text), jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return ""
	}
	pending := false
	for {
		name, err := dec.ReadToken()
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) && pending {
				return "running"
			}
			return ""
		}
		if name.Kind() == '}' {
			// A complete object followed by trailing text is not truncated.
			return ""
		}
		switch name.String() {
		case "output":
			if err := dec.SkipValue(); err != nil {
				if errors.Is(err, io.ErrUnexpectedEOF) && pending {
					return "running"
				}
				return ""
			}
		case "session_id", "chunk_id":
			hasHandle, ok, eof := readTruncatedHandleValue(dec)
			if !ok {
				return ""
			}
			if hasHandle {
				pending = true
			}
			if eof {
				if pending {
					return "running"
				}
				return ""
			}
		case "metadata":
			hasMeta, ok, eof := readTruncatedMetadataValue(dec)
			if !ok {
				return ""
			}
			if hasMeta {
				pending = true
			}
			if eof {
				if pending {
					return "running"
				}
				return ""
			}
		default:
			return ""
		}
	}
}

func readTruncatedHandleValue(dec *jsontext.Decoder) (hasHandle, ok, eof bool) {
	tok, err := dec.ReadToken()
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return true, true, true
		}
		return false, false, false
	}
	switch tok.Kind() {
	case 'n':
		return false, true, false
	case '"', '0':
		return true, true, false
	default:
		return false, false, false
	}
}

func readTruncatedScalarValue(dec *jsontext.Decoder, allowString bool) (ok, eof bool) {
	tok, err := dec.ReadToken()
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return true, true
		}
		return false, false
	}
	switch tok.Kind() {
	case 'n', '0':
		return true, false
	case '"':
		return allowString, false
	default:
		return false, false
	}
}

func readTruncatedMetadataValue(dec *jsontext.Decoder) (hasMeta, ok, eof bool) {
	tok, err := dec.ReadToken()
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return false, true, true
		}
		return false, false, false
	}
	if tok.Kind() == 'n' {
		return false, true, false
	}
	if tok.Kind() != '{' {
		return false, false, false
	}
	for {
		name, err := dec.ReadToken()
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return hasMeta, true, true
			}
			return false, false, false
		}
		if name.Kind() == '}' {
			return hasMeta, true, false
		}
		switch name.String() {
		case "exit_code":
			ok, eof := readTruncatedScalarValue(dec, true)
			if !ok {
				return false, false, false
			}
			hasMeta = true
			if eof {
				return true, true, true
			}
		case "duration_seconds":
			ok, eof := readTruncatedScalarValue(dec, false)
			if !ok {
				return false, false, false
			}
			hasMeta = true
			if eof {
				return true, true, true
			}
		case "session_id", "chunk_id":
			hasHandle, ok, eof := readTruncatedHandleValue(dec)
			if !ok {
				return false, false, false
			}
			if hasHandle {
				hasMeta = true
			}
			if eof {
				return hasMeta, true, true
			}
		default:
			return false, false, false
		}
	}
}

func (e CodexExecEnvelope) hasSessionID() bool {
	return hasSessionID(e.SessionID) || (e.Metadata != nil && hasSessionID(e.Metadata.SessionID))
}

func isOptionalScalar(v jsontext.Value) bool {
	return len(v) == 0 || v.Kind() == 'n' || v.Kind() == '"' || v.Kind() == '0'
}

func hasSessionID(id jsontext.Value) bool {
	return len(id) > 0 && id.Kind() != 'n'
}
