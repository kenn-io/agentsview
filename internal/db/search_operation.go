package db

import (
	"encoding/json/v2"
	"regexp"
	"slices"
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

// OperationBody returns the input, file path, and outcome from a candidate row.
func OperationBody(body, tool string) (string, string, string, bool) {
	var envelope struct {
		Input   string `json:"input"`
		Path    string `json:"path"`
		Outcome string `json:"outcome"`
	}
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
// A code-mode exec script yields one per file its literal patches touch, and
// none when it patches nothing.
func OperationTexts(body, tool string) []OperationText {
	input, path, outcome, ok := OperationBody(body, tool)
	if !ok {
		return nil
	}
	if tool != "exec" {
		return []OperationText{{input, path, outcome}}
	}
	var texts []OperationText
	for _, call := range parser.CodeModeCalls(input) {
		for _, file := range parser.ExtractPatchedFiles(call.Patch()) {
			if call.Tool == "apply_patch" {
				texts = append(texts, OperationText{parser.PatchSection(call.Patch(), file), file, outcome})
			}
		}
	}
	return texts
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
