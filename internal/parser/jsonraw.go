package parser

import (
	"encoding/json/jsontext"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

// gjson decodes a string value as soon as it returns one, into a byte slice
// that it then copies into a string. A tool result of several megabytes was
// therefore allocated twice each time the parser looked it up, even to read
// only its raw text or its length, and twice more when it was decoded for
// storage. The helpers in this file read the same values gjson would, without
// the throwaway copies. Each reports ok=false for input it does not handle,
// and the caller falls back to gjson, so results never differ from gjson's.

// forEachObjectMember calls fn with the name and raw value of each member of
// the JSON object obj, in order, until fn returns false. It decodes nothing:
// name is the text between the name's quotes and value is the value's text,
// both sharing obj's memory.
//
// It returns false when obj is not an object in the strict form this scanner
// reads. It rejects escaped member names and syntax gjson tolerates, and it
// may have called fn for earlier members by then.
func forEachObjectMember[S ~string | ~[]byte](obj S, fn func(name, value S) bool) bool {
	i := skipJSONSpace(obj, 0)
	if i == len(obj) || obj[i] != '{' {
		return false
	}
	i = skipJSONSpace(obj, i+1)
	if i < len(obj) && obj[i] == '}' {
		return jsonObjectEndsAt(obj, i)
	}
	for {
		nameEnd := jsonStringEnd(obj, i)
		if nameEnd < 0 {
			return false
		}
		name := obj[i+1 : nameEnd-1]
		for k := range len(name) {
			if name[k] == '\\' {
				return false
			}
		}
		i = skipJSONSpace(obj, nameEnd)
		if i == len(obj) || obj[i] != ':' {
			return false
		}
		i = skipJSONSpace(obj, i+1)
		valueEnd := jsonValueEnd(obj, i)
		if valueEnd < 0 {
			return false
		}
		if !fn(name, obj[i:valueEnd]) {
			return true
		}
		i = skipJSONSpace(obj, valueEnd)
		if i == len(obj) {
			return false
		}
		switch obj[i] {
		case '}':
			return jsonObjectEndsAt(obj, i)
		case ',':
			i = skipJSONSpace(obj, i+1)
		default:
			return false
		}
	}
}

// jsonObjectEndsAt reports whether the brace at obj[i] is the last thing in
// obj. gjson keeps looking for members after it.
func jsonObjectEndsAt[S ~string | ~[]byte](obj S, i int) bool {
	return skipJSONSpace(obj, i+1) == len(obj)
}

// objectMemberRaw returns the raw JSON text of the first member of the object
// obj named key, as gjson's Get(key).Raw does, without decoding the value.
// ok is false when forEachObjectMember cannot read obj.
func objectMemberRaw(obj, key string) (raw string, ok bool) {
	ok = forEachObjectMember(obj, func(name, value string) bool {
		if name != key {
			return true
		}
		raw = value
		return false
	})
	return raw, ok
}

func skipJSONSpace[S ~string | ~[]byte](s S, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// jsonStringEnd returns the index just past the JSON string literal that
// starts at s[i], or -1 when no terminated string starts there.
func jsonStringEnd[S ~string | ~[]byte](s S, i int) int {
	if i >= len(s) || s[i] != '"' {
		return -1
	}
	for i++; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}

// jsonValueEnd returns the index just past the JSON value that starts at
// s[i], or -1 when the value is not one gjson would delimit the same way.
func jsonValueEnd[S ~string | ~[]byte](s S, i int) int {
	if i >= len(s) {
		return -1
	}
	switch s[i] {
	case '"':
		return jsonStringEnd(s, i)
	case '{', '[':
		depth := 0
		for i < len(s) {
			switch s[i] {
			case '"':
				if i = jsonStringEnd(s, i); i < 0 {
					return -1
				}
				continue
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return i + 1
				}
			case '(', ')':
				// gjson counts parentheses as brackets.
				return -1
			}
			i++
		}
		return -1
	}
	end := i
	for end < len(s) && s[end] > ' ' && s[end] != ',' && s[end] != '}' && s[end] != ']' {
		end++
	}
	switch token := s[i:end]; string(token) {
	case "true", "false", "null":
		return end
	default:
		if !isJSONNumber(token) {
			return -1
		}
		return end
	}
}

// isJSONNumber reports whether s is a number in JSON's grammar.
func isJSONNumber[S ~string | ~[]byte](s S) bool {
	i := 0
	digits := func() bool {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i > start
	}
	if i < len(s) && s[i] == '-' {
		i++
	}
	if i < len(s) && s[i] == '0' {
		i++
	} else if !digits() {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if !digits() {
			return false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if !digits() {
			return false
		}
	}
	return i == len(s)
}

// jsonStringBody returns the text between the quotes of raw when raw starts
// and ends with a quote.
func jsonStringBody(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	return raw[1 : len(raw)-1], true
}

// decodeJSONString returns the value of raw when raw is exactly one JSON
// string literal. A string without escapes shares raw's memory, as it does
// with gjson; any other is decoded into one allocation of its final size.
func decodeJSONString(raw string) (string, bool) {
	body, ok := jsonStringBody(raw)
	if !ok {
		return "", false
	}
	n, ok := decodeJSONStringBody(body, nil)
	if !ok {
		return "", false
	}
	if n == len(body) {
		return body, true
	}
	var decoded strings.Builder
	decoded.Grow(n)
	decodeJSONStringBody(body, &decoded)
	return decoded.String(), true
}

// decodeJSONStringBody decodes the text between the quotes of a JSON string
// literal the way gjson does, writing it to out and returning its length.
// With out nil it only measures.
//
// ok is false where gjson's result depends on its handling of malformed
// input: a bare quote or control character, an unknown or truncated escape,
// or bad hex digits.
func decodeJSONStringBody(body string, out *strings.Builder) (n int, ok bool) {
	literal := 0 // start of the text not yet written
	for i := 0; i < len(body); {
		c := body[i]
		if c < ' ' || c == '"' {
			return 0, false
		}
		if c != '\\' {
			i++
			continue
		}
		if i+1 == len(body) {
			return 0, false
		}
		var decoded rune
		size := 2
		switch body[i+1] {
		case '"', '\\', '/':
			decoded = rune(body[i+1])
		case 'b':
			decoded = '\b'
		case 'f':
			decoded = '\f'
		case 'n':
			decoded = '\n'
		case 'r':
			decoded = '\r'
		case 't':
			decoded = '\t'
		case 'u':
			var ok bool
			if decoded, ok = jsonHexRune(body, i+2); !ok {
				return 0, false
			}
			size = 6
			// Match gjson: pair a high surrogate only with a following low
			// surrogate escape; otherwise emit U+FFFD for the lone surrogate
			// and leave the next escape for the following iteration.
			if decoded >= 0xD800 && decoded < 0xDC00 && strings.HasPrefix(body[i+size:], `\u`) {
				second, ok := jsonHexRune(body, i+size+2)
				if !ok {
					return 0, false
				}
				if second >= 0xDC00 && second < 0xE000 {
					decoded = utf16.DecodeRune(decoded, second)
					size = 12
				}
			}
		default:
			return 0, false
		}
		// EncodeRune writes U+FFFD for a lone surrogate, as gjson does.
		var encoded [utf8.UTFMax]byte
		width := utf8.EncodeRune(encoded[:], decoded)
		if out != nil {
			out.WriteString(body[literal:i])
			out.Write(encoded[:width])
		}
		n += i - literal + width
		i += size
		literal = i
	}
	if out != nil {
		out.WriteString(body[literal:])
	}
	return n + len(body) - literal, true
}

func jsonHexRune(s string, i int) (rune, bool) {
	if i+4 > len(s) {
		return 0, false
	}
	v, err := strconv.ParseUint(s[i:i+4], 16, 32)
	return rune(v), err == nil
}

func skipJSONValue(dec *jsontext.Decoder) error {
	return dec.SkipValue()
}
