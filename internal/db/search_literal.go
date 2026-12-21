package db

import (
	"encoding/json/jsontext"
	"maps"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
)

const (
	// literalMaxReparse is how many times a string inside a JSON body is
	// parsed again as JSON: the body, then a string, a string in that, and a
	// string in that.
	literalMaxReparse = 3
	// literalMaxNestedString bounds each body or nested string decoded.
	literalMaxNestedString = 4 << 20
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
// itself holds a JSON object or array is also walked through its own values.
// Each decode site also matches its original text, preserving plain JSON output.
// Bodies larger than 4 MiB are matched only as stored. src is the candidate row's source number.
func LiteralSpan(src int, body, pattern string) (text string, start, end int, ok bool) {
	if pattern == "" {
		return "", 0, 0, false
	}
	if src >= literalSrcToolInput && src <= literalSrcToolEvent && len(body) <= literalMaxNestedString {
		if literalHoldsJSON(body) {
			if t, s, e, ok := literalWalk(body, pattern, 0); ok {
				return t, s, e, true
			}
		}
		if src == literalSrcToolInput && parser.CodeModeToolCallRE.MatchString(body) {
			for _, call := range parser.CodeModeCalls(body) {
				values := map[string]string{call.ArgName: call.Arg}
				maps.Copy(values, call.Fields)
				for name, value := range values {
					if i := strings.Index(value, pattern); i >= 0 {
						prefix := ""
						if name != "" {
							prefix = name + ": "
						}
						return prefix + value, len(prefix) + i, len(prefix) + i + len(pattern), true
					}
				}
			}
		}
	}
	if i := strings.Index(body, pattern); i >= 0 {
		return body, i, i + len(pattern), true
	}
	return "", 0, 0, false
}

// literalWalk reads every token of the JSON document text and returns the
// first one holding pattern. A string that holds a JSON object or array is
// walked in turn, up to literalMaxReparse levels, then matched whole on a miss.
func literalWalk(text, pattern string, level int) (string, int, int, bool) {
	dec := jsontext.NewDecoder(strings.NewReader(text), secrets.JSONScanOptions()...)
	var key string
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return "", 0, 0, false
		}
		if tok.Kind() != '"' {
			continue
		}
		kind, count := dec.StackIndex(dec.StackDepth())
		if kind == '{' && count%2 == 1 {
			key = tok.String()
			continue
		}

		value := tok.String()
		if level < literalMaxReparse && literalHoldsJSON(value) {
			if t, s, e, ok := literalWalk(value, pattern, level+1); ok {
				return t, s, e, true
			}
		}
		if i := strings.Index(value, pattern); i >= 0 {
			prefix := ""
			if kind == '{' {
				prefix = key + ": "
			}
			return prefix + value, len(prefix) + i, len(prefix) + i + len(pattern), true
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
	return trimmed != "" && (trimmed[0] == '{' || trimmed[0] == '[')
}
