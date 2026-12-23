package secrets

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// JSONScanOptions returns the decoder options for JSON that agents really
// write: duplicate keys, which tool arguments can carry, and invalid UTF-8
// inside strings.
func JSONScanOptions() []jsontext.Options {
	return []jsontext.Options{
		jsontext.AllowDuplicateNames(true),
		jsontext.AllowInvalidUTF8(true),
	}
}

// RedactJSON masks secrets inside the decoded strings of a JSON document and
// returns the document with only the changed strings re-encoded. Scanning the
// serialized form misses secrets that escapes hide: the "n" of a "\n" escape
// removes a key's leading word boundary, and a key block's "\n" escapes fail
// its body check. A string that itself holds a JSON object or array, as tool
// input often does, is masked the same way.
//
// Text that stops being valid JSON partway, such as a record cut off
// mid-write, keeps the masking of every complete string before the break, and
// the rest is masked with Redact. Text that is not JSON at all is masked with
// Redact.
func RedactJSON(text string) string {
	return redactJSON(text, false)
}

type jsonSecretStack struct {
	inherited, keys []bool
}

func (s *jsonSecretStack) context(dec *jsontext.Decoder, tok jsontext.Token, secretKey bool) bool {
	depth := dec.StackDepth()
	switch tok.Kind() {
	case jsontext.KindBeginObject, jsontext.KindBeginArray:
		parent := secretKey
		if depth > 1 {
			parent = parent || s.inherited[depth-2] || s.keys[depth-2]
		}
		s.inherited = append(s.inherited[:depth-1], parent)
		s.keys = append(s.keys[:depth-1], false)
	case jsontext.KindEndObject, jsontext.KindEndArray:
		s.inherited = s.inherited[:depth]
		s.keys = s.keys[:depth]
	case jsontext.KindString:
		if depth > 0 {
			kind, length := dec.StackIndex(depth)
			if kind == '{' && length%2 == 1 {
				s.keys[depth-1] = namesSecret(strings.ToLower(tok.String()))
				return false
			}
			return secretKey || s.inherited[depth-1] || s.keys[depth-1]
		}
		return secretKey
	case jsontext.KindInvalid, jsontext.KindNull, jsontext.KindFalse, jsontext.KindTrue, jsontext.KindNumber:
	}
	return false
}

func (s *jsonSecretStack) currentSecret() bool {
	return len(s.inherited) > 0 && len(s.keys) > 0 && (s.inherited[len(s.inherited)-1] || s.keys[len(s.keys)-1])
}

func (s *jsonSecretStack) anySecret() bool { return anySecret(s.inherited, s.keys) }

func redactJSON(text string, secretKey bool) string {
	out, _ := redactJSONBounded(text, secretKey, -1)
	return out
}

// RedactJSONPrefix masks a bounded prefix of JSON, reporting a partial result.
func RedactJSONPrefix(raw string, bound int) (string, bool) {
	return redactJSONBounded(raw, false, bound)
}

func redactJSONBounded(text string, secretKey bool, bound int) (string, bool) {
	dec := jsontext.NewDecoder(strings.NewReader(text), JSONScanOptions()...)
	stack := jsonSecretStack{inherited: []bool{}, keys: []bool{}}
	var out []byte
	copied, checked := 0, 0
	for bound < 0 || checked <= bound {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			if out == nil && bound < 0 {
				return text, false
			}
			return string(append(out, text[copied:]...)), false
		}
		if err != nil {
			if bound >= 0 {
				if checked == 0 {
					return redactWithContext(text, secretKey), false
				}
				break
			}
			return string(out) + redactWithContext(text[copied:], secretKey || stack.anySecret()), false
		}
		end := int(dec.InputOffset())
		context := stack.context(dec, tok, secretKey)
		if tok.Kind() == '"' {
			value := tok.String()
			masked := redactJSONString(value, context)
			if masked != value {
				start := checked + strings.IndexByte(text[checked:end], '"')
				quoted, err := jsontext.AppendQuote(nil, masked)
				if err != nil {
					return string(out) + redactWithContext(text[copied:], secretKey || stack.anySecret()), false
				}
				out = append(append(out, text[copied:start]...), quoted...)
				copied = end
			}
		}
		checked = end
	}
	return string(append(out, text[copied:checked]...)), true
}

func enclosingJSONSecretKey(text string, pos int) bool {
	return enclosingJSONSecretKeyDepth(text, pos, 8)
}

func enclosingJSONSecretKeyDepth(text string, pos, depthLeft int) bool {
	if strings.IndexByte(text[:pos], '{') < 0 {
		return false
	}
	for offset := 0; offset < pos; {
		next := strings.IndexByte(text[offset:pos], '{')
		if next < 0 {
			break
		}
		offset += next
		dec := jsontext.NewDecoder(strings.NewReader(text[offset:]), JSONScanOptions()...)
		stack := jsonSecretStack{inherited: []bool{}, keys: []bool{}}
		for {
			prev := int(dec.InputOffset())
			tok, err := dec.ReadToken()
			if err != nil {
				if stack.currentSecret() {
					return true
				}
				break
			}
			end := int(dec.InputOffset())
			context := stack.context(dec, tok, false)
			if offset+end > pos {
				if tok.Kind() == '"' {
					start := prev + strings.IndexByte(text[offset+prev:offset+end], '"')
					if offset+start <= pos {
						if context {
							return true
						}
						decoded := tok.String()
						if depthLeft > 0 && strings.ContainsRune(decoded, '{') {
							raw := text[offset+start : offset+end]
							decodedPos := decodedStringOffset(raw, pos-(offset+start))
							if decodedPos >= 0 && decodedPos < len(decoded) {
								return enclosingJSONSecretKeyDepth(decoded, decodedPos, depthLeft-1)
							}
						}
						return false
					}
				}
				return false
			}
		}
		offset++
	}
	return false
}

// decodedStringOffset maps a byte in a quoted JSON string to its decoded value.
func decodedStringOffset(raw string, pos int) int {
	decoded := 0
	i := 1
	for i < len(raw)-1 {
		start := i
		if raw[i] == '\\' {
			i += 2
			if raw[start+1] == 'u' {
				i += 4
				if i+6 <= len(raw)-1 && raw[i:i+2] == `\u` {
					var pair string
					if json.Unmarshal([]byte(`"`+raw[start:i+6]+`"`), &pair, jsontext.AllowInvalidUTF8(true)) == nil && utf8.RuneCountInString(pair) == 1 {
						i += 6
					}
				}
			}
			if pos < i {
				return decoded
			}
			var value string
			if json.Unmarshal([]byte(`"`+raw[start:i]+`"`), &value, jsontext.AllowInvalidUTF8(true)) != nil {
				return -1
			}
			decoded += len(value)
		} else {
			_, n := utf8.DecodeRuneInString(raw[i:])
			i += n
			if pos < i {
				return decoded + pos - start
			}
			decoded += n
		}
	}
	return -1
}

// RedactJSONString masks one decoded JSON string value. A value that itself
// holds a JSON object or array is masked as JSON, so escapes left after the
// first decode cannot hide a key.
func RedactJSONString(value string) string {
	return redactJSONString(value, false)
}

func redactJSONString(value string, secretKey bool) string {
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return redactJSON(value, secretKey)
	}
	return redactWithContext(value, secretKey)
}

// isJSONValue reports whether text is exactly one JSON value.
func isJSONValue(text string) bool {
	dec := jsontext.NewDecoder(strings.NewReader(text), JSONScanOptions()...)
	if _, err := dec.ReadValue(); err != nil {
		return false
	}
	_, err := dec.ReadToken()
	return errors.Is(err, io.EOF)
}

// RedactJSONLines masks a JSON Lines document line by line with RedactJSON.
// It applies when the first non-blank line is a complete JSON value, which is
// how provider session logs are written. A document that starts with "{" or
// "[" but spans lines, such as pretty-printed JSON, is masked whole with
// RedactJSON. Other text, such as a Markdown history whose key blocks span
// lines, is masked whole with Redact.
func RedactJSONLines(text string) string {
	first := strings.TrimSpace(text)
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = strings.TrimSpace(first[:i])
	}
	if !strings.HasPrefix(first, "{") && !strings.HasPrefix(first, "[") {
		return Redact(text)
	}
	if !isJSONValue(first) {
		return RedactJSON(text)
	}
	var b bytes.Buffer
	b.Grow(len(text))
	for line := range strings.SplitAfterSeq(text, "\n") {
		body := strings.TrimSuffix(line, "\n")
		b.WriteString(RedactJSON(body))
		if len(body) < len(line) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func anySecret(inherited, keys []bool) bool {
	for i := range min(len(inherited), len(keys)) {
		if inherited[i] || keys[i] {
			return true
		}
	}
	return false
}
