package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// OperationPattern treats substring searches as case-insensitive literal searches.
func OperationPattern(f ContentSearchFilter) string {
	if f.Operation != "" && (f.Mode == "" || f.Mode == "substring") {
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
	input := operationInput(envelope.Input)
	if tool == "apply_patch" && envelope.Path != "" && strings.Contains(input, "*** Begin Patch") {
		input = parser.PatchSection(input, envelope.Path)
	}
	return input, envelope.Path, envelope.Outcome, true
}

func operationInput(input string) string {
	var obj map[string]jsontext.Value
	if json.Unmarshal([]byte(input), &obj) == nil && obj != nil {
		var values []string
		for _, raw := range obj {
			var value string
			if json.Unmarshal(raw, &value) == nil {
				values = append(values, value)
			} else {
				values = append(values, string(raw))
			}
		}
		slices.Sort(values)
		input = strings.Join(values, "\n")
	}
	return input
}
