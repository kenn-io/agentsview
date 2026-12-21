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

// OperationBody returns the first matching input value and its offsets, file path, and outcome.
func OperationBody(body, tool string, re *regexp.Regexp) (string, string, string, []int) {
	var envelope struct {
		Input   string `json:"input"`
		Path    string `json:"path"`
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return "", "", "", nil
	}
	path := ""
	if tool == "apply_patch" {
		path = envelope.Path
	}
	for _, input := range operationInput(envelope.Input, path) {
		if loc := re.FindStringIndex(input); loc != nil {
			return input, envelope.Path, envelope.Outcome, loc
		}
	}
	return "", "", "", nil
}

func operationInput(input, path string) []string {
	var obj map[string]any
	if json.Unmarshal([]byte(input), &obj) == nil && obj != nil {
		if patch, ok := obj["patch"].(string); ok && path != "" && strings.Contains(patch, "*** Begin Patch") {
			return []string{parser.PatchSection(patch, path)}
		}
		var values []string
		collectOperationStrings(obj, &values)
		slices.Sort(values)
		return values
	}
	if path != "" && strings.Contains(input, "*** Begin Patch") {
		return []string{parser.PatchSection(input, path)}
	}
	return []string{input}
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
