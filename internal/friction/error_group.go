package friction

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const ErrorGroupKeyPrefix = "fg1:"

var (
	// A source coordinate needs a complete diagnostic header and payload.
	// A naked :line:column or a filename-shaped image tag stays literal.
	tsColonDiagnostic = regexp.MustCompile(`^((?:[A-Za-z]:)?[^\s:]+\.[cm]?tsx?):[0-9]+:[0-9]+: (error TS[0-9]+: \S)`)
	tsParenDiagnostic = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:\r\n]+\.[cm]?tsx?)\([0-9]+,[0-9]+\): (error TS[0-9]+: \S)`)
	// Codex's apply_patch result includes a measured wall time between the
	// exit code and Output header (see the archived custom_tool_call_output
	// in the parser tests). Exit code and everything after Output matter.
	codexPatchEnvelope = regexp.MustCompile(`^(Exit code: [0-9]+)\nWall time: [0-9]+(?:\.[0-9]+)? seconds\nOutput:\n`)
)

func isCodexPatchOutput(agent, tool, source string) bool {
	return agent == "codex" && tool == "apply_patch" && source == "custom_tool_call_output"
}

// CodexPatchFailed reports a failure in a Codex apply_patch result.
func CodexPatchFailed(text string) bool {
	if strings.HasPrefix(text, "apply_patch verification failed: ") {
		return true
	}
	m := codexPatchEnvelope.FindStringSubmatch(text)
	return m != nil && m[1] != "Exit code: 0"
}

// CodexPatchStatus returns the status of a call's last result event, reading a
// completed apply_patch result from its text. The Codex parser defaults
// statusless custom outputs to completed, so that status alone does not show
// that the patch applied. Any other status is the provider's and is kept.
func CodexPatchStatus(tool, source, status, text string) string {
	if status == "completed" && tool == "apply_patch" &&
		source == "custom_tool_call_output" && CodexPatchFailed(text) {
		return "errored"
	}
	return status
}

// ErrorGroupKey groups complete archived failure text, separately from fl1
// pattern identity. The caller only supplies text from the error finding's
// archived tool call, before trimming that finding for display.
func ErrorGroupKey(agent, tool, source, text string) string {
	if strings.TrimSpace(tool) == "" || strings.TrimSpace(text) == "" ||
		!utf8.ValidString(tool) || !utf8.ValidString(text) ||
		strings.Contains(text, TruncatedMarker) || strings.Contains(text, "[agentsview: persisted tool result truncated at ") {
		return ""
	}
	h := sha256.New()
	write := func(part string) {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	write(ErrorGroupKeyPrefix)
	write(tool)
	if isCodexPatchOutput(agent, tool, source) {
		if m := codexPatchEnvelope.FindStringSubmatchIndex(text); m != nil {
			body := text[m[1]:]
			if strings.TrimSpace(body) == "" {
				return ""
			}
			write("codex.apply_patch")
			write(text[m[2]:m[3]])
			write(body)
			return ErrorGroupKeyPrefix + hex.EncodeToString(h.Sum(nil))
		}
	}
	if m := tsColonDiagnostic.FindStringSubmatchIndex(text); m != nil {
		write("typescript.colon")
		write(text[m[2]:m[3]])
		write(text[m[4]:])
	} else if m := tsParenDiagnostic.FindStringSubmatchIndex(text); m != nil {
		write("typescript.paren")
		write(text[m[2]:m[3]])
		write(text[m[4]:])
	} else {
		write("literal")
		write(text)
	}
	return ErrorGroupKeyPrefix + hex.EncodeToString(h.Sum(nil))
}
