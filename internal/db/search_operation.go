package db

import (
	"encoding/json/v2"
	"regexp"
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
	input := envelope.Input
	if tool == "apply_patch" && envelope.Path != "" {
		var obj struct {
			Patch string `json:"patch"`
		}
		if json.Unmarshal([]byte(input), &obj) == nil && obj.Patch != "" {
			input = obj.Patch
		}
		if strings.Contains(input, "*** Begin Patch") {
			input = parser.PatchSection(input, envelope.Path)
		}
	}
	return input, envelope.Path, envelope.Outcome, true
}
