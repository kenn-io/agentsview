package db

import (
	"encoding/json/jsontext"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
)

const (
	// literalMaxReparse is how many times a string inside a JSON body is
	// parsed again as JSON: the body, then a string, a string in that, and a
	// string in that.
	literalMaxReparse = 3
	// literalMaxNestedString is the longest string parsed again as JSON.
	literalMaxNestedString = 4 << 20
	// literalMinRun is the shortest required text a prefilter can use.
	literalMinRun = 3
)

// Candidate row sources the literal matcher decodes: a tool call's input, a
// tool call's result, and a tool result event. Every other source is plain
// text, including image text read from a tool result.
const (
	literalSrcToolInput = 1
	literalSrcToolEvent = 3
)

// LiteralSpan finds pattern in body, exactly and case-sensitively, and returns
// the text it matched in with the byte range of the match in that text.
//
// A tool input or result that is JSON is matched on its decoded string values,
// so a quote typed as plain text, sent in a JSON command string, or returned
// inside a JSON-wrapped result all match the same pattern. A string value that
// itself holds a JSON object or array is walked through its own values and
// never matched whole, so a pattern cannot span two fields. Every other body
// is matched as it is stored. src is the candidate row's source number.
func LiteralSpan(src int, body, pattern string) (text string, start, end int, ok bool) {
	if pattern == "" {
		return "", 0, 0, false
	}
	if src >= literalSrcToolInput && src <= literalSrcToolEvent {
		if literalHoldsContainer(body) {
			return literalWalk(body, pattern, 0)
		}
		if src == literalSrcToolInput && parser.CodeModeToolCallRE.MatchString(body) {
			for _, call := range parser.CodeModeCalls(body) {
				values := []string{call.Arg}
				for _, value := range call.Fields {
					values = append(values, value)
				}
				for _, value := range values {
					if i := strings.Index(value, pattern); i >= 0 {
						return value, i, i + len(pattern), true
					}
				}
			}
			return "", 0, 0, false
		}
	}
	if i := strings.Index(body, pattern); i >= 0 {
		return body, i, i + len(pattern), true
	}
	return "", 0, 0, false
}

// literalWalk reads every token of the JSON document text and returns the
// first one holding pattern. A string that holds a JSON object or array is
// walked in turn, up to literalMaxReparse levels, instead of matched whole.
func literalWalk(text, pattern string, level int) (string, int, int, bool) {
	dec := jsontext.NewDecoder(strings.NewReader(text), secrets.JSONScanOptions()...)
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return "", 0, 0, false
		}
		switch tok.Kind() {
		case '{', '}', '[', ']':
			continue
		}
		if tok.Kind() != '"' {
			continue
		}
		kind, count := dec.StackIndex(dec.StackDepth())
		if kind == '{' && count%2 == 1 {
			continue
		}

		value := tok.String()
		if level < literalMaxReparse && literalHoldsJSON(value) {
			if t, s, e, ok := literalWalk(value, pattern, level+1); ok {
				return t, s, e, true
			}
			continue
		}
		if i := strings.Index(value, pattern); i >= 0 {
			return value, i, i + len(pattern), true
		}
	}
}

// literalHoldsJSON reports whether a decoded string is a JSON object or array
// small enough to parse again.
func literalHoldsJSON(value string) bool {
	if len(value) > literalMaxNestedString {
		return false
	}
	return literalHoldsContainer(value)
}

func literalHoldsContainer(value string) bool {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	return jsontext.Value(value).IsValid(secrets.JSONScanOptions()...)
}

// LiteralRequiredText returns the runs of pattern that a stored body holds
// as written under standard JSON and JS encoding. Characters that have a
// short escape or that encoders commonly escape split the pattern, and runs
// under literalMinRun runes are dropped.
func LiteralRequiredText(pattern string) []RegexText {
	var runs []RegexText
	start := 0
	flush := func(end int) {
		if run := pattern[start:end]; utf8.RuneCountInString(run) >= literalMinRun {
			runs = append(runs, RegexText{Text: run})
		}
	}
	for i, r := range pattern {
		if literalSplitRune(r) {
			flush(i)
			start = i + utf8.RuneLen(r)
		}
	}
	flush(len(pattern))
	return runs
}

// literalSplitRune reports whether an encoder may write r as an escape
// sequence with a short form: quotes, the backslash, the slash, the HTML
// characters Go's encoder escapes, controls, and everything outside ASCII.
func literalSplitRune(r rune) bool {
	switch r {
	case '"', '\'', '\\', '/', '<', '>', '&':
		return true
	}
	return r < 0x20 || r >= 0x7f
}
