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
	return e.Metadata != nil || e.hasSessionID()
}

// codexBrokenObjectExecStatus classifies text that starts an object but is not
// valid JSON. Only a truncated wire envelope is pending: every top-level key
// read before the cut must be an envelope field, and one must be metadata or
// a handle. Other keys or non-JSON syntax mark stdout that merely looks alike.
func codexBrokenObjectExecStatus(text string) string {
	dec := jsontext.NewDecoder(strings.NewReader(text), jsontext.AllowDuplicateNames(true))
	if _, err := dec.ReadToken(); err != nil {
		return ""
	}
	pending := false
	for {
		name, err := dec.ReadToken()
		if err != nil {
			break
		}
		if name.Kind() == '}' {
			// A whole object followed by other text stands on its own.
			return codexTextExecStatus(text[:dec.InputOffset()])
		}
		switch name.String() {
		case "output":
		case "metadata", "session_id", "chunk_id":
			pending = true
		default:
			return ""
		}
		if err := dec.SkipValue(); err != nil {
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				return ""
			}
			break
		}
	}
	if pending {
		return "running"
	}
	return ""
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
