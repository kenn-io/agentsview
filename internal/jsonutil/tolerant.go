package jsonutil

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf16"
)

// ErrInvalidStrictString is returned when a StrictString encounters raw
// invalid UTF-8 bytes or a lone UTF-16 surrogate escape.
var ErrInvalidStrictString = errors.New("invalid UTF-8 or lone UTF-16 surrogate in identifier")

// StrictString decodes a JSON string (or null as "") while rejecting raw
// invalid UTF-8 bytes and lone UTF-16 surrogates even inside a tolerant
// jsonutil.Unmarshal call. Use it for identifiers where replacing distinct
// damaged sequences with U+FFFD would cause collisions.
type StrictString string

// UnmarshalJSONFrom decodes a JSON string token and rejects invalid UTF-8 or
// lone UTF-16 surrogates.
func (s *StrictString) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	if raw.Kind() == 'n' {
		*s = ""
		return nil
	}
	if raw.Kind() != '"' {
		return fmt.Errorf("expected string, got %v", raw.Kind())
	}
	if !raw.IsValid() {
		return ErrInvalidStrictString
	}
	var out string
	if err := Unmarshal(raw, &out); err != nil {
		return err
	}
	*s = StrictString(out)
	return nil
}

// SanitizeRawJSON returns raw as a trimmed JSON string, re-encoding through
// tolerant Marshal only when raw contains invalid UTF-8 or lone UTF-16
// surrogates so clean JSON preserves its original formatting.
func SanitizeRawJSON(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	if raw.IsValid() {
		return strings.TrimSpace(string(raw))
	}
	if sanitized, err := Marshal(raw); err == nil {
		return strings.TrimSpace(string(sanitized))
	}
	return strings.TrimSpace(string(raw))
}

func sanitizeRawJSONTokens(raw []byte) (string, bool) {
	dec := jsontext.NewDecoder(
		bytes.NewReader(raw),
		jsontext.AllowInvalidUTF8(true),
		jsontext.AllowDuplicateNames(true),
	)
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	if err := copySanitizedJSONValue(dec, enc); err != nil {
		return "", false
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return "", false
	}
	out := bytes.TrimSpace(buf.Bytes())
	if !jsontext.Value(out).IsValid() {
		return "", false
	}
	return string(out), true
}

func copySanitizedJSONValue(dec *jsontext.Decoder, enc *jsontext.Encoder) error {
	switch dec.PeekKind() {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		type member struct {
			key string
			val jsontext.Value
		}
		members := make([]member, 0)
		index := make(map[string]int)
		for dec.PeekKind() != '}' {
			keyTok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			key := keyTok.String()
			var valBuf bytes.Buffer
			valEnc := jsontext.NewEncoder(&valBuf)
			if err := copySanitizedJSONValue(dec, valEnc); err != nil {
				return err
			}
			val := jsontext.Value(bytes.TrimSpace(valBuf.Bytes()))
			if pos, exists := index[key]; exists {
				members[pos].val = val
			} else {
				index[key] = len(members)
				members = append(members, member{key: key, val: val})
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.BeginObject); err != nil {
			return err
		}
		for _, m := range members {
			if err := enc.WriteToken(jsontext.String(m.key)); err != nil {
				return err
			}
			if err := enc.WriteValue(m.val); err != nil {
				return err
			}
		}
		return enc.WriteToken(jsontext.EndObject)
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		for dec.PeekKind() != ']' {
			if err := copySanitizedJSONValue(dec, enc); err != nil {
				return err
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return enc.WriteToken(jsontext.EndArray)
	case '"':
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		return enc.WriteToken(jsontext.String(tok.String()))
	default:
		val, err := dec.ReadValue()
		if err != nil {
			return err
		}
		return enc.WriteValue(val)
	}
}

// UnescapeJSONStringPreservingInvalid decodes a JSON string token like
// encoding/json except lone \uXXXX surrogates remain escaped and raw invalid
// UTF-8 bytes remain intact so downstream strict checks still detect them.
func UnescapeJSONStringPreservingInvalid(raw jsontext.Value) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	s := raw[1 : len(raw)-1]
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\\' {
			out.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= len(s) {
			return "", false
		}
		switch s[i+1] {
		case '"', '\\', '/':
			out.WriteByte(s[i+1])
			i += 2
		case 'b':
			out.WriteByte('\b')
			i += 2
		case 'f':
			out.WriteByte('\f')
			i += 2
		case 'n':
			out.WriteByte('\n')
			i += 2
		case 'r':
			out.WriteByte('\r')
			i += 2
		case 't':
			out.WriteByte('\t')
			i += 2
		case 'u':
			if i+6 > len(s) {
				return "", false
			}
			r1, ok := parseHex4(s[i+2 : i+6])
			if !ok {
				return "", false
			}
			if utf16.IsSurrogate(r1) {
				if r1 >= 0xD800 && r1 <= 0xDBFF && i+12 <= len(s) && s[i+6] == '\\' && s[i+7] == 'u' {
					if r2, ok := parseHex4(s[i+8 : i+12]); ok && r2 >= 0xDC00 && r2 <= 0xDFFF {
						out.WriteRune(utf16.DecodeRune(r1, r2))
						i += 12
						continue
					}
				}
				// Encode the lone surrogate as its 3-byte WTF-8 sequence (>= 0x80)
				// instead of leaving literal \uXXXX so a subsequent JSON decode
				// cannot combine it with an adjacent escaped surrogate into a
				// synthetic valid surrogate pair, while still failing UTF-8 checks.
				out.WriteByte(byte(0xE0 | (r1 >> 12)))
				out.WriteByte(byte(0x80 | ((r1 >> 6) & 0x3F)))
				out.WriteByte(byte(0x80 | (r1 & 0x3F)))
				i += 6
				continue
			}
			out.WriteRune(r1)
			i += 6
		default:
			return "", false
		}
	}
	return out.String(), true
}

func parseHex4(b []byte) (rune, bool) {
	var v rune
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			v |= rune(c - 'A' + 10)
		default:
			return 0, false
		}
	}
	return v, true
}

// Marshal encodes in as JSON while replacing invalid UTF-8 and lone UTF-16
// surrogates inside strings or embedded jsontext.Value fields with U+FFFD.
// Distinct damaged object keys inside embedded jsontext.Value fields that fold
// to U+FFFD are deduplicated into valid UTF-8 JSON.
func Marshal(in any, opts ...json.Options) ([]byte, error) {
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	out, err := json.Marshal(in, json.JoinOptions(all...))
	if err == nil {
		return out, nil
	}
	dupOpts := make([]json.Options, 0, len(opts)+2)
	dupOpts = append(dupOpts, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	dupOpts = append(dupOpts, opts...)
	raw, dupErr := json.Marshal(in, json.JoinOptions(dupOpts...))
	if dupErr != nil {
		return nil, err
	}
	sanitized, ok := sanitizeRawJSONTokens(raw)
	if !ok {
		return nil, err
	}
	if len(opts) == 0 {
		return []byte(sanitized), nil
	}
	reencoded, reErr := json.Marshal(jsontext.Value(sanitized), json.JoinOptions(opts...))
	if reErr != nil {
		return nil, err
	}
	return reencoded, nil
}

// MarshalWrite encodes in to w as JSON while replacing invalid UTF-8 and lone
// UTF-16 surrogates with U+FFFD and deduplicating colliding damaged keys.
func MarshalWrite(w io.Writer, in any, opts ...json.Options) error {
	out, err := Marshal(in, opts...)
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

// Unmarshal decodes JSON bytes into out while replacing invalid UTF-8 and lone
// UTF-16 surrogates (such as truncated emoji escapes) with U+FFFD and allowing
// duplicate member names (including distinct damaged keys that fold to U+FFFD).
func Unmarshal(in []byte, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.Unmarshal(in, out, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	}
	all := make([]json.Options, 0, len(opts)+2)
	all = append(all, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	all = append(all, opts...)
	return json.Unmarshal(in, out, json.JoinOptions(all...))
}

// UnmarshalRead decodes JSON from r into out while replacing invalid UTF-8 and
// lone UTF-16 surrogates with U+FFFD and allowing duplicate member names.
func UnmarshalRead(r io.Reader, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.UnmarshalRead(r, out, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	}
	all := make([]json.Options, 0, len(opts)+2)
	all = append(all, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	all = append(all, opts...)
	return json.UnmarshalRead(r, out, json.JoinOptions(all...))
}

// UnmarshalDecode decodes the next JSON value from dec into out while
// replacing invalid UTF-8 and lone UTF-16 surrogates with U+FFFD and allowing
// duplicate member names.
func UnmarshalDecode(dec *jsontext.Decoder, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.UnmarshalDecode(dec, out, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	}
	all := make([]json.Options, 0, len(opts)+2)
	all = append(all, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	all = append(all, opts...)
	return json.UnmarshalDecode(dec, out, json.JoinOptions(all...))
}

// NewDecoder returns a jsontext.Decoder that replaces invalid UTF-8 and lone
// UTF-16 surrogates with U+FFFD and allows duplicate member names.
func NewDecoder(r io.Reader, opts ...jsontext.Options) *jsontext.Decoder {
	if len(opts) == 0 {
		return jsontext.NewDecoder(r, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	}
	all := make([]jsontext.Options, 0, len(opts)+2)
	all = append(all, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	all = append(all, opts...)
	return jsontext.NewDecoder(r, json.JoinOptions(all...))
}

// IsValid reports whether in is syntactically valid JSON while tolerating
// invalid UTF-8, lone UTF-16 surrogates, and duplicate member names.
func IsValid(in []byte, opts ...jsontext.Options) bool {
	if len(opts) == 0 {
		return jsontext.Value(in).IsValid(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	}
	all := make([]jsontext.Options, 0, len(opts)+2)
	all = append(all, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	all = append(all, opts...)
	return jsontext.Value(in).IsValid(json.JoinOptions(all...))
}

// Canonicalize canonicalizes *v in place while tolerating invalid UTF-8, lone
// UTF-16 surrogates, and distinct damaged object keys that fold to U+FFFD.
func Canonicalize(v *jsontext.Value, opts ...jsontext.Options) error {
	all := make([]jsontext.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	err := v.Canonicalize(json.JoinOptions(all...))
	if err == nil {
		return nil
	}
	sanitized, ok := sanitizeRawJSONTokens(*v)
	if !ok {
		return err
	}
	candidate := jsontext.Value(sanitized)
	if len(opts) == 0 {
		if err2 := candidate.Canonicalize(); err2 != nil {
			return err
		}
	} else if err2 := candidate.Canonicalize(json.JoinOptions(opts...)); err2 != nil {
		return err
	}
	*v = candidate
	return nil
}

// MarshalRawArray encodes pre-encoded JSON elements into a JSON array without
// re-parsing or UTF-8-normalizing element bytes.
func MarshalRawArray(items []jsontext.Value) jsontext.Value {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(bytes.TrimSpace(item))
	}
	buf.WriteByte(']')
	return jsontext.Value(buf.Bytes())
}

// MarshalRawObject encodes a map of pre-encoded JSON member values in sorted
// key order without re-parsing or UTF-8-normalizing member values.
func MarshalRawObject(fields map[string]jsontext.Value) (jsontext.Value, error) {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		encodedKey, err := Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(encodedKey)
		buf.WriteByte(':')
		buf.Write(bytes.TrimSpace(fields[k]))
	}
	buf.WriteByte('}')
	return jsontext.Value(buf.Bytes()), nil
}
