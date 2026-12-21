package db

import (
	"encoding/json/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// OperationPattern treats substring searches as case-insensitive literal searches.
func OperationPattern(f ContentSearchFilter) string {
	if f.Operation != "" && (f.Mode == "" || f.Mode == "substring") {
		f.Pattern, _ = unquoteContentSearch(f.Pattern)
		return "(?i)" + regexp.QuoteMeta(f.Pattern)
	}
	return f.Pattern
}

// operationEnvelope is the candidate row of an operation search.
type operationEnvelope struct {
	Input   string `json:"input"`
	Path    string `json:"path"`
	Outcome string `json:"outcome"`
	// Recorded lists, one per line, the ordinal and file of each patch event after a
	// code-mode exec call.
	Recorded string `json:"recorded"`
	// Next is the message ordinal of the session's next exec call, if any.
	Next string `json:"next"`
}

// OperationBody returns the input, file path, and outcome from a candidate row.
func OperationBody(body, tool string) (string, string, string, bool) {
	var envelope operationEnvelope
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return "", "", "", false
	}
	path := ""
	if tool == "apply_patch" {
		path = envelope.Path
	}
	input := operationInput(envelope.Input, path)
	return input, envelope.Path, envelope.Outcome, true
}

// OperationText is the searchable input of one file operation.
type OperationText struct{ Input, Path, Outcome string }

// OperationTexts splits a candidate row into the file operations it records.
// A code-mode exec script yields one per file its literal patches touch that
// no patch event recorded, and none when it patches nothing.
func OperationTexts(body, tool string) []OperationText {
	input, path, outcome, ok := OperationBody(body, tool)
	var envelope operationEnvelope
	_ = json.Unmarshal([]byte(body), &envelope)
	switch {
	case !ok:
		return nil
	case tool == "exec":
		return codeModeTexts(input, outcome, recordedFiles(envelope))
	}
	return []OperationText{{input, path, outcome}}
}

// recordedFiles returns the files of the recorded lines, each an ordinal and a
// path, that come before the next exec call, whose patches they belong to.
func recordedFiles(e operationEnvelope) []string {
	var files []string
	for line := range strings.SplitSeq(e.Recorded, "\n") {
		ordinal, path, _ := strings.Cut(line, " ")
		before, err := strconv.Atoi(ordinal)
		if next, nextErr := strconv.Atoi(e.Next); err == nil && (nextErr != nil || before < next) {
			files = append(files, path)
		}
	}
	return files
}

func codeModeTexts(script, outcome string, recorded []string) []OperationText {
	var texts []OperationText
	for _, call := range parser.CodeModeCalls(script) {
		for _, file := range parser.ExtractPatchedFiles(call.Patch()) {
			if call.Tool == "apply_patch" && !slices.ContainsFunc(recorded, func(r string) bool { return samePatchedFile(r, file) }) {
				texts = append(texts, OperationText{parser.PatchSection(call.Patch(), file), file, outcome})
			}
		}
	}
	return texts
}

// samePatchedFile reports whether a path names the same file as another that
// is relative to some directory above it.
func samePatchedFile(a, b string) bool {
	return a == b || strings.HasSuffix(a, "/"+b) || strings.HasSuffix(b, "/"+a)
}

func operationInput(input, path string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(input), &obj) == nil && obj != nil {
		if patch, ok := obj["patch"].(string); ok && path != "" && strings.Contains(patch, "*** Begin Patch") {
			return parser.PatchSection(patch, path)
		}
		var values []string
		collectOperationStrings(obj, &values)
		slices.Sort(values)
		return strings.Join(values, "\n")
	}
	if path != "" && strings.Contains(input, "*** Begin Patch") {
		return parser.PatchSection(input, path)
	}
	return input
}

func collectOperationStrings(value any, values *[]string) {
	switch v := value.(type) {
	case string:
		*values = append(*values, v)
	case map[string]any:
		for _, child := range v {
			collectOperationStrings(child, values)
		}
	case []any:
		for _, child := range v {
			collectOperationStrings(child, values)
		}
	}
}
