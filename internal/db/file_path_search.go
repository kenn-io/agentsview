package db

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/stringutil"
)

// FileToolCall is one matching tool call inlined under its file.
type FileToolCall struct {
	SessionID       string `json:"session_id"`
	Ordinal         int    `json:"ordinal"`
	ToolUseID       string `json:"tool_use_id,omitempty"`
	CallIndex       int    `json:"call_index"`
	ToolName        string `json:"tool_name"`
	Category        string `json:"category"`
	Timestamp       string `json:"timestamp,omitempty"`
	CallFingerprint string `json:"call_fingerprint" doc:"Tool name and input fingerprint a jump checks, since some agents derive tool IDs from position"`
}

// SQLite LIKE folds only ASCII. Even an ASCII search can match a non-ASCII
// variant when the fold cycle extends past the lowercase letter (K or ſ).
func needsUnicodePathFold(r rune) bool {
	return r >= utf8.RuneSelf || unicode.SimpleFold(unicode.ToLower(r)) >= utf8.RuneSelf
}

// FoldFilePath maps each simple fold cycle to its smallest rune, which
// agrees with SQLite's upper() on ASCII paths.
func FoldFilePath(path string) string {
	return strings.Map(stringutil.FoldRune, path)
}

func filePathSearchClause(search string, b *QueryBuilder) string {
	if b.Dialect.Name == "sqlite" && strings.ContainsFunc(search, needsUnicodePathFold) {
		// Keep ASCII paths in SQLite to avoid a Go callback per tool call.
		return `AND instr(CASE
      WHEN length(tc.file_path) = octet_length(tc.file_path) THEN upper(tc.file_path)
      ELSE agentsview_fold_path(tc.file_path)
    END, ` + b.Add(FoldFilePath(search)) + ") > 0"
	}
	if search != "" {
		return "AND " + strings.TrimSpace(b.ContainsPredicate("tc.file_path", search))
	}
	return ""
}

func fileActivityRFC3339Expr(col string) string {
	return "if(" + col + " IS NULL, NULL, concat(replaceAll(toString(" + col + "), ' ', 'T'), 'Z'))"
}
