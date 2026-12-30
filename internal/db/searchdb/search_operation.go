package searchdb

import (
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// OperationPattern treats substring searches as case-insensitive literal searches.
func OperationPattern(f db.ContentSearchFilter) string {
	if f.Operation != "" && (f.Mode == "" || f.Mode == "substring") {
		f.Pattern, _ = unquoteContentSearch(f.Pattern)
		return "(?i)" + regexp.QuoteMeta(f.Pattern)
	}
	return f.Pattern
}

// Match restricts file operations to the input for this path and records the outcome.
func (match ContentMatcher) Match(f db.ContentSearchFilter, m *db.ContentMatch, src int, body string) (string, int, int, bool) {
	if f.Operation == "" {
		return match(src, body)
	}
	var envelope struct {
		Input   string `json:"input"`
		Path    string `json:"path"`
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return "", 0, 0, false
	}
	path := ""
	m.FilePath, m.Outcome = envelope.Path, envelope.Outcome
	if m.ToolName == "apply_patch" || m.ToolName == "patch" {
		path = envelope.Path
	}
	for _, input := range operationInput(envelope.Input, path, f.Mode == "literal") {
		if text, start, end, ok := match(src, input); ok {
			return text, start, end, true
		}
	}
	return "", 0, 0, false
}

func operationInput(input, path string, literal bool) []string {
	if literal && path == "" {
		return []string{input}
	}
	var obj map[string]any
	if json.Unmarshal([]byte(input), &obj) == nil && obj != nil {
		if path != "" {
			for _, key := range []string{"patch", "patchText", "input"} {
				if patch, ok := obj[key].(string); ok && strings.Contains(patch, "*** Begin Patch") {
					return []string{parser.PatchSection(patch, path)}
				}
			}
		}
		if literal {
			return []string{input}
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
