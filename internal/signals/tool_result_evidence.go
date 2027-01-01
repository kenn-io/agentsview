package signals

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strings"
)

type ResultContentEvidence struct {
	AgentID string
	Content string
}

// ToolResultContentUnknown accepts all events or the latest nonempty event per agent.
func ToolResultContentUnknown(summary string, eventCount int, events []ResultContentEvidence) bool {
	if eventCount == 0 {
		return IsUnknownResultContent(summary)
	}
	if eventCount == 1 {
		return IsUnknownResultContent(events[0].Content)
	}
	seen := make(map[string]bool)
	found := false
	for _, event := range slices.Backward(events) {
		if strings.TrimSpace(event.Content) == "" {
			continue
		}
		agent := strings.TrimSpace(event.AgentID)
		if seen[agent] {
			continue
		}
		seen[agent] = true
		if !IsUnknownResultContent(event.Content) {
			return false
		}
		found = true
	}
	return found
}

func IsUnknownResultContent(content string) bool {
	content = strings.TrimSpace(content)
	return isStagedMarker(content) || isImageOnlyResult(content)
}

func isStagedMarker(line string) bool {
	if !strings.HasPrefix(line, "staged:") || len(line) == len("staged:") {
		return false
	}
	for _, r := range line[len("staged:"):] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isImageOnlyResult(content string) bool {
	content = strings.TrimSpace(content)
	return content == "[binary content]" || isImageMarkersOnly(content) || isImageOnlyJSON(content) ||
		isOffloadedImageReference(content)
}

func isImageMarkersOnly(content string) bool {
	if !strings.HasPrefix(content, "[image]") {
		return false
	}
	rest := content
	for rest != "" {
		if !strings.HasPrefix(rest, "[image]") {
			return false
		}
		rest = strings.TrimSpace(rest[len("[image]"):])
	}
	return true
}

func isOffloadedImageReference(content string) bool {
	content = strings.TrimSpace(content)
	if strings.ContainsAny(content, "\r\n") ||
		!strings.HasPrefix(content, "![Image:") ||
		strings.Count(content, "](asset://") != 1 {
		return false
	}
	open := strings.Index(content, "](asset://")
	tail := content[open+2:]
	if !strings.HasSuffix(tail, ")") ||
		strings.IndexByte(tail, ')') != len(tail)-1 {
		return false
	}
	ref := tail[:len(tail)-1]
	return strings.HasPrefix(ref, "asset://") &&
		!strings.ContainsAny(ref, "()")
}

func isImageOnlyJSON(content string) bool {
	content = strings.TrimSpace(content)
	if len(content) < 2 {
		return false
	}
	switch content[0] {
	case '[':
		if content[len(content)-1] != ']' {
			return false
		}
		dec := jsontext.NewDecoder(strings.NewReader(content), jsontext.AllowInvalidUTF8(true))
		tok, err := dec.ReadToken()
		if err != nil || tok.Kind() != '[' {
			return false
		}
		hasImage := false
		count := 0
		for dec.PeekKind() != ']' {
			raw, err := dec.ReadValue()
			if err != nil {
				return false
			}
			image, text, ok := classifyResultBlock(raw)
			if !ok || text {
				return false
			}
			hasImage = hasImage || image
			count++
		}
		if count == 0 || !hasImage {
			return false
		}
		if tok, err := dec.ReadToken(); err != nil || tok.Kind() != ']' {
			return false
		}
		_, err = dec.ReadToken()
		return errors.Is(err, io.EOF)
	case '{':
		if content[len(content)-1] != '}' {
			return false
		}
		dec := jsontext.NewDecoder(strings.NewReader(content), jsontext.AllowInvalidUTF8(true))
		raw, err := dec.ReadValue()
		if err != nil {
			return false
		}
		image, text, ok := classifyResultBlock(raw)
		if !ok || !image || text {
			return false
		}
		_, err = dec.ReadToken()
		return errors.Is(err, io.EOF)
	default:
		return false
	}
}

func classifyResultBlock(raw jsontext.Value) (image, text, ok bool) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields, jsontext.AllowInvalidUTF8(true)); err != nil || fields == nil {
		return false, false, false
	}
	var kind string
	if value, found := fields["type"]; found {
		if err := json.Unmarshal(value, &kind, jsontext.AllowInvalidUTF8(true)); err != nil {
			return false, false, false
		}
	}
	switch kind {
	case "image", "input_image", "agentsview_image":
		return true, false, true
	case "input_text", "output_text", "text":
		var value string
		if rawText, found := fields["text"]; found {
			if err := json.Unmarshal(rawText, &value, jsontext.AllowInvalidUTF8(true)); err != nil {
				return false, false, false
			}
		}
		return false, strings.TrimSpace(value) != "", true
	default:
		return false, false, false
	}
}
