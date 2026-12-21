package db

import (
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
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

// LiteralSpan finds pattern in body, exactly and case-sensitively, and returns
// the text it matched in with the byte range of the match in that text.
//
// A tool input or result that is JSON is matched on its decoded string values,
// so a quote typed as plain text, sent in a JSON command string, or returned
// inside a JSON-wrapped result all match the same pattern. A string value that
// itself holds a JSON object, array, or string is also walked through its values.
// Each decode site also matches its original text, preserving plain JSON output.
// Bodies larger than 4 MiB are matched only as stored. src is the candidate row's source number.
func LiteralSpan(src int, body, pattern string) (text string, start, end int, context RedactionContext, ok bool) {
	if pattern == "" {
		return "", 0, 0, RedactionContext{}, false
	}
	if src >= literalSrcToolInput && src <= literalSrcToolEvent && len(body) <= literalMaxNestedString {
		if literalHoldsJSON(body) {
			if t, s, e, c, ok := literalWalk(body, pattern, 0, ""); ok {
				return t, s, e, c, true
			}
		}
		if src == literalSrcToolInput && parser.CodeModeToolCallRE.MatchString(body) {
			for _, call := range parser.CodeModeCalls(body) {
				values := map[string]string{call.ArgName: call.Arg}
				maps.Copy(values, call.Fields)
				for _, name := range slices.Sorted(maps.Keys(values)) {
					if len(values[name]) <= literalMaxNestedString && literalHoldsJSON(values[name]) {
						if t, s, e, c, ok := literalWalk(values[name], pattern, 1, name); ok {
							return t, s, e, c, true
						}
					}
					if i := strings.Index(values[name], pattern); i >= 0 {
						text, start, end, context := literalFieldText(name, values[name], i, i+len(pattern))
						return text, start, end, context, true
					}
				}
			}
		}
	}
	if i := strings.Index(body, pattern); i >= 0 {
		return body, i, i + len(pattern), RedactionContext{}, true
	}
	return "", 0, 0, RedactionContext{}, false
}

// literalWalk reads every token of the JSON document text and returns the
// first one holding pattern. A string that holds a JSON object, array, or string is
// walked in turn, up to literalMaxReparse levels, then matched whole on a miss.
// Join enclosing field names into one assignment key so short nested keys
// cannot separate a secret from the context used to redact it.
func literalWalk(text, pattern string, level int, context string) (string, int, int, RedactionContext, bool) {
	dec := jsontext.NewDecoder(strings.NewReader(text), secrets.JSONScanOptions()...)
	fields := []string{context}
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return "", 0, 0, RedactionContext{}, false
		}
		switch tok.Kind() {
		case '{', '[':
			fields = append(fields, "")
			continue
		case '}', ']':
			fields = fields[:len(fields)-1]
			continue
		default:
		}
		if tok.Kind() != '"' {
			continue
		}
		kind, count := dec.StackIndex(dec.StackDepth())
		if kind == '{' && count%2 == 1 {
			fields[len(fields)-1] = tok.String()
			continue
		}

		field := ""
		for _, key := range fields {
			if key == "" {
				continue
			}
			if field != "" {
				field += "_"
			}
			field += key
		}
		value := tok.String()
		if level < literalMaxReparse && (len(value) <= literalMaxNestedString && literalHoldsJSON(value)) {
			if t, s, e, c, ok := literalWalk(value, pattern, level+1, field); ok {
				return t, s, e, c, true
			}
		}
		if i := strings.Index(value, pattern); i >= 0 {
			text, start, end, context := literalFieldText(field, value, i, i+len(pattern))
			return text, start, end, context, true
		}
	}
}

func literalHoldsJSON(value string) bool {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[' && trimmed[0] != '"') {
		return false
	}
	dec := jsontext.NewDecoder(strings.NewReader(value), secrets.JSONScanOptions()...)
	if _, err := dec.ReadValue(); err != nil {
		return false
	}
	_, err := dec.ReadToken()
	return errors.Is(err, io.EOF)
}

// RedactionContext supplies text used only when scanning the displayed text.
type RedactionContext struct {
	Insertions []secrets.Insertion
}

var literalAssignment = regexp.MustCompile(`^(\s*)([A-Za-z_][A-Za-z0-9_]*)\s*=`)

func literalFieldText(key, value string, start, end int) (string, int, int, RedactionContext) {
	if assignment := literalAssignment.FindStringSubmatchIndex(value); assignment != nil {
		identStart, identEnd := assignment[4], assignment[5]
		prefix := ""
		if key != "" {
			prefix = key + "\n"
		}
		context := RedactionContext{}
		if identEnd-identStart < 3 || value[identStart] == '_' {
			// Keep arbitrary field names out of the scanner's assignment key.
			context.Insertions = append(context.Insertions, secrets.Insertion{Offset: len(prefix) + identStart, Text: "field_"})
		}
		// A value can hold more assignments, such as "a=b=secret". The scanner
		// reads one assignment per span, so give each nested value a key of its
		// own, whatever its first characters are.
		addLiteralInsertions(&context, value, assignment[1], len(prefix), start, end)
		return prefix + value, start + len(prefix), end + len(prefix), context
	}
	context := RedactionContext{}
	if key == "" {
		context.Insertions = append(context.Insertions, secrets.Insertion{Offset: 0, Text: "field_="})
		addLiteralInsertions(&context, value, 0, 0, start, end)
		return value, start, end, context
	}
	prefix := key + ": "
	context.Insertions = append(context.Insertions, secrets.Insertion{Offset: len(prefix), Text: "field_="})
	addLiteralInsertions(&context, value, 0, len(prefix), start, end)
	return prefix + value, start + len(prefix), end + len(prefix), context
}

// addLiteralInsertions adds an insertion after each ':' or '=' in value[from:]
// that can matter to the displayed snippet. A secret overlapping the snippet
// window starts after a separator before the window's end, and its value holds
// no separator, so the last separator before the window and those inside it are
// enough. This bounds the insertions by the window, not by the value's size.
// start and end are the match offsets in value.
func addLiteralInsertions(context *RedactionContext, value string, from, prefix, start, end int) {
	lo := max(start-ContentSnippetRadius, from)
	hi := min(end+ContentSnippetRadius, len(value))
	if lo > from {
		if i := strings.LastIndexAny(value[from:lo], "=:"); i >= 0 {
			lo = from + i
		}
	}
	for i := lo; i < hi; i++ {
		if value[i] != '=' && value[i] != ':' {
			continue
		}
		context.Insertions = append(context.Insertions, secrets.Insertion{Offset: prefix + i + 1, Text: "field_="})
	}
}
