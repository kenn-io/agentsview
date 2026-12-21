package db

import (
	"encoding/json/v2"
	"regexp"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// OperationPattern treats substring searches as case-insensitive literal searches.
func OperationPattern(f ContentSearchFilter) string {
	if pattern, _ := unquoteContentSearch(f.Pattern); f.Operation != "" && (f.Mode == "" || f.Mode == "substring") {
		return "(?i)" + regexp.QuoteMeta(pattern)
	}
	return f.Pattern
}

// OperationBody returns an operation’s decoded text, file path, and outcome.
func OperationBody(body, tool string) (string, string, string) {
	var envelope struct {
		Input   string `json:"input"`
		Path    string `json:"path"`
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return body, "", ""
	}
	var value any
	if json.Unmarshal([]byte(envelope.Input), &value) != nil {
		value = envelope.Input
	}
	if tool == "apply_patch" {
		if obj, ok := value.(map[string]any); ok {
			if patch, ok := obj["patch"].(string); ok {
				value = patch
			} else if kind, ok := obj["kind"].(map[string]any); ok {
				value = []any{obj["path"], kind["move_path"], obj["diff"]}
			}
		}
		if patch, ok := value.(string); ok && envelope.Path != "" {
			value = parser.PatchSection(patch, envelope.Path)
		}
	}
	var parts []string
	var collect func(any)
	collect = func(v any) {
		switch v := v.(type) {
		case string:
			parts = append(parts, v)
		case []any:
			for _, x := range v {
				collect(x)
			}
		case map[string]any:
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				collect(v[k])
			}
		}
	}
	collect(value)
	return strings.Join(parts, "\n"), envelope.Path, envelope.Outcome
}

// OperationLiterals keeps required text that JSON encoding leaves unchanged.
// ASCII Unicode escapes are included separately by each candidate query.
func OperationLiterals(literals []RegexText) []RegexText {
	var out []RegexText
	for _, literal := range literals {
		for _, run := range strings.FieldsFunc(literal.Text, func(r rune) bool {
			return r < 0x20 || r >= 0x7f || strings.ContainsRune(`"\\<>&/`, r)
		}) {
			if len(run) >= 3 {
				out = append(out, RegexText{Text: run, Fold: literal.Fold})
			}
		}
	}
	return out
}
