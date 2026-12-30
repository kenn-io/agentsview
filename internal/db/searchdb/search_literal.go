package searchdb

import (
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codemode"
	"go.kenn.io/agentsview/internal/secrets"
)

const (
	// literalMaxReparse is how many times a string inside a JSON body is
	// parsed again as JSON: the body, then a string, a string in that, and a
	// string in that.
	literalMaxReparse = 3
)

// literalMaxNestedString bounds each body or nested string decoded.
var literalMaxNestedString = 4 << 20

// Candidate row sources the literal matcher decodes: a tool call's input, a
// tool call's result, and a tool result event. Every other source is plain
// text, including image text read from a tool result.
const (
	literalSrcToolInput = 1
	literalSrcToolEvent = 3
)

// LiteralRequiredText returns a safe raw-text prefilter for decoded matches.
func LiteralRequiredText(pattern string) []db.RegexText {
	bestStart, bestEnd, runStart := 0, 0, 0
	for i := range len(pattern) {
		if c := pattern[i]; c < 0x20 || c > 0x7e || strings.ContainsRune(`"\/<>&'`, rune(c)) {
			if i-runStart > bestEnd-bestStart {
				bestStart, bestEnd = runStart, i
			}
			runStart = i + 1
		}
	}
	if len(pattern)-runStart > bestEnd-bestStart {
		bestStart, bestEnd = runStart, len(pattern)
	}
	if bestStart == bestEnd {
		return nil
	}
	best := pattern[bestStart:bestEnd]
	return []db.RegexText{{Text: best, Decoded: true}}
}

// LiteralSpan finds pattern in body, exactly and case-sensitively, and returns
// the text it matched in with the byte range of the match in that text.
//
// A tool input or result that is JSON is matched on its decoded string values,
// so a quote typed as plain text, sent in a JSON command string, or returned
// inside a JSON-wrapped result all match the same pattern. Nested JSON strings,
// objects, and arrays are also walked through their values.
// Tool results also match their stored text, preserving plain JSON output.
// Bodies larger than 4 MiB are matched only as stored. src is the candidate row's source number.
func LiteralSpan(src int, body, pattern string) (text string, start, end int, ok bool) {
	if pattern == "" {
		return "", 0, 0, false
	}
	if src >= literalSrcToolInput && src <= literalSrcToolEvent && len(body) <= literalMaxNestedString {
		if literalHoldsContainer(body) {
			t, s, e, ok, clean := literalWalk(body, pattern, "", 0)
			if ok {
				return t, s, e, true
			}
			if clean && src == literalSrcToolInput {
				return "", 0, 0, false
			}
		}
		if src == literalSrcToolInput && parser.CodeModeToolCallRE.MatchString(body) {
			for _, call := range codemode.CodeModeCalls(body) {
				values := map[string]string{call.ArgName: call.Arg}
				maps.Copy(values, call.Fields)
				for _, name := range slices.Sorted(maps.Keys(values)) {
					if len(values[name]) <= literalMaxNestedString && literalHoldsContainer(values[name]) {
						if t, s, e, ok, _ := literalWalk(values[name], pattern, name, 1); ok {
							return t, s, e, true
						}
					}
					if i := strings.Index(values[name], pattern); i >= 0 {
						prefix := ""
						if name != "" {
							prefix = literalFieldPrefix(name, values[name])
						}
						return prefix + values[name], len(prefix) + i, len(prefix) + i + len(pattern), true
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
// first one holding pattern. A string that holds JSON is
// walked in turn, up to literalMaxReparse levels, then matched whole on a miss.
func literalWalk(text, pattern, key string, level int) (string, int, int, bool, bool) {
	dec, inherited, path := jsontext.NewDecoder(strings.NewReader(text), secrets.JSONScanOptions()...), key, []string(nil)
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return "", 0, 0, false, errors.Is(err, io.EOF)
		}
		if tok.Kind() != '"' {
			continue
		}
		kind, count := dec.StackIndex(dec.StackDepth())
		if kind == '{' && count%2 == 1 {
			key, path = literalKey(inherited, path, dec.StackDepth(), tok.String())
			continue
		}

		value := tok.String()
		if level < literalMaxReparse && (len(value) <= literalMaxNestedString && literalHoldsContainer(value)) {
			if t, s, e, ok, _ := literalWalk(value, pattern, key, level+1); ok {
				return t, s, e, true, false
			}
		}
		if i := strings.Index(value, pattern); i >= 0 {
			prefix := ""
			if key != "" {
				prefix = literalFieldPrefix(key, value)
			}
			return prefix + value, len(prefix) + i, len(prefix) + i + len(pattern), true, false
		}
	}
}

// literalKey names a field by every enclosing object name, so a secret in a
// nested object keeps the context of its parent field.
func literalKey(inherited string, path []string, depth int, name string) (string, []string) {
	for len(path) < depth {
		path = append(path, "")
	}
	path = append(path[:depth-1], name)
	parts := []string{inherited}
	for _, p := range path {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.TrimPrefix(strings.Join(parts, "_"), "_"), path
}

func literalHoldsContainer(value string) bool {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	return trimmed != "" && (trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"')
}

// Quote the field name so redaction sees the enclosing JSON key without
// treating the assignment's identifier as a secret.
var literalAssignment = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*\s*=`)

func literalFieldPrefix(key, value string) string {
	if literalAssignment.MatchString(value) {
		return `"` + key + `": `
	}
	return key + ": "
}
