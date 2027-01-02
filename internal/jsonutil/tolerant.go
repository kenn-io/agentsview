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

var errDuplicateObjectKey = errors.New("duplicate object member name")

func decodeTolerantStringToken(raw jsontext.Value) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s, jsontext.AllowInvalidUTF8(true)); err != nil {
		return "", err
	}
	return s, nil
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
		seenPreserved := make(map[string]struct{})
		for dec.PeekKind() != '}' {
			rawKey, err := dec.ReadValue()
			if err != nil {
				return err
			}
			preservedKey, ok := UnescapeJSONStringPreservingInvalid(rawKey)
			if !ok {
				return errors.New("invalid object key")
			}
			if _, dup := seenPreserved[preservedKey]; dup {
				return errDuplicateObjectKey
			}
			seenPreserved[preservedKey] = struct{}{}
			key, err := decodeTolerantStringToken(rawKey)
			if err != nil {
				return err
			}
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

// dedupDamagedObjectKeys rewrites JSON bytes to collapse ONLY distinct damaged
// object keys that fold to the same string after U+FFFD replacement. Genuine
// duplicate keys (same raw/unescaped key, including all valid duplicate keys)
// are rejected. All string values are copied byte-for-byte unmodified so
// downstream StrictString checks still see raw invalid UTF-8 and lone
// surrogates.
func dedupDamagedObjectKeys(raw []byte) ([]byte, bool) {
	dec := jsontext.NewDecoder(
		bytes.NewReader(raw),
		jsontext.AllowInvalidUTF8(true),
		jsontext.AllowDuplicateNames(true),
	)
	var buf bytes.Buffer
	collided, err := copyDedupedRawJSONValue(dec, &buf)
	if err != nil || !collided {
		return nil, false
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return buf.Bytes(), true
}

func copyDedupedRawJSONValue(dec *jsontext.Decoder, out *bytes.Buffer) (bool, error) {
	switch dec.PeekKind() {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return false, err
		}
		type member struct {
			rawKey jsontext.Value
			rawVal []byte
		}
		members := make([]member, 0)
		index := make(map[string]int)
		seenPreserved := make(map[string]struct{})
		collided := false
		for dec.PeekKind() != '}' {
			rawKey, err := dec.ReadValue()
			if err != nil {
				return false, err
			}
			// ReadValue aliases the decoder's buffer until the next read, so
			// clone before recursing into the member value.
			rawKey = bytes.Clone(bytes.TrimSpace(rawKey))
			preservedKey, ok := UnescapeJSONStringPreservingInvalid(rawKey)
			if !ok {
				return false, errors.New("invalid object key")
			}
			if _, dup := seenPreserved[preservedKey]; dup {
				return false, errDuplicateObjectKey
			}
			seenPreserved[preservedKey] = struct{}{}
			foldedKey, err := decodeTolerantStringToken(rawKey)
			if err != nil {
				return false, err
			}
			var valBuf bytes.Buffer
			valCollided, err := copyDedupedRawJSONValue(dec, &valBuf)
			if err != nil {
				return false, err
			}
			if valCollided {
				collided = true
			}
			rawVal := bytes.Clone(valBuf.Bytes())
			if pos, exists := index[foldedKey]; exists {
				collided = true
				keptKey := rawKey
				if !members[pos].rawKey.IsValid() {
					keptKey = members[pos].rawKey
				}
				members[pos] = member{rawKey: keptKey, rawVal: rawVal}
			} else {
				index[foldedKey] = len(members)
				members = append(members, member{rawKey: rawKey, rawVal: rawVal})
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return false, err
		}
		out.WriteByte('{')
		for i, m := range members {
			if i > 0 {
				out.WriteByte(',')
			}
			out.Write(bytes.TrimSpace(m.rawKey))
			out.WriteByte(':')
			out.Write(m.rawVal)
		}
		out.WriteByte('}')
		return collided, nil
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return false, err
		}
		out.WriteByte('[')
		collided := false
		first := true
		for dec.PeekKind() != ']' {
			if !first {
				out.WriteByte(',')
			}
			first = false
			elemCollided, err := copyDedupedRawJSONValue(dec, out)
			if err != nil {
				return false, err
			}
			if elemCollided {
				collided = true
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return false, err
		}
		out.WriteByte(']')
		return collided, nil
	default:
		val, err := dec.ReadValue()
		if err != nil {
			return false, err
		}
		out.Write(bytes.TrimSpace(val))
		return false, nil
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
// to U+FFFD are deduplicated into valid UTF-8 JSON, while genuine duplicate
// keys are rejected.
func Marshal(in any, opts ...json.Options) ([]byte, error) {
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	out, err := json.Marshal(in, json.JoinOptions(all...))
	if err == nil {
		return out, nil
	}
	sanitizeRaw := json.WithMarshalers(json.MarshalToFunc(func(enc *jsontext.Encoder, v jsontext.Value) error {
		if len(v) == 0 {
			return enc.WriteValue(jsontext.Value("null"))
		}
		sanitized, ok := sanitizeRawJSONTokens(v)
		if !ok {
			return errDuplicateObjectKey
		}
		return enc.WriteValue(jsontext.Value(sanitized))
	}))
	fallback := make([]json.Options, 0, len(opts)+2)
	fallback = append(fallback, jsontext.AllowInvalidUTF8(true))
	fallback = append(fallback, opts...)
	fallback = append(fallback, sanitizeRaw)
	out, fallbackErr := json.Marshal(in, json.JoinOptions(fallback...))
	if fallbackErr != nil {
		return nil, err
	}
	return out, nil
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
// UTF-16 surrogates (such as truncated emoji escapes) with U+FFFD. Distinct
// damaged object keys that collide only after U+FFFD replacement are
// deduplicated, while duplicate valid or identical keys are rejected unless
// opts explicitly permits them.
func Unmarshal(in []byte, out any, opts ...json.Options) error {
	var err error
	if len(opts) == 0 {
		err = json.Unmarshal(in, out, jsontext.AllowInvalidUTF8(true))
	} else {
		all := make([]json.Options, 0, len(opts)+1)
		all = append(all, jsontext.AllowInvalidUTF8(true))
		all = append(all, opts...)
		err = json.Unmarshal(in, out, json.JoinOptions(all...))
	}
	if err == nil || errors.Is(err, ErrInvalidStrictString) {
		return err
	}
	deduped, ok := dedupDamagedObjectKeys(in)
	if !ok {
		return err
	}
	if len(opts) == 0 {
		return json.Unmarshal(deduped, out, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return json.Unmarshal(deduped, out, json.JoinOptions(all...))
}

// UnmarshalRead decodes JSON from r into out while replacing invalid UTF-8 and
// lone UTF-16 surrogates with U+FFFD and rejecting genuine duplicate keys.
func UnmarshalRead(r io.Reader, out any, opts ...json.Options) error {
	in, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return Unmarshal(in, out, opts...)
}

// UnmarshalDecode decodes the next JSON value from dec into out while
// replacing invalid UTF-8 and lone UTF-16 surrogates with U+FFFD and rejecting
// genuine duplicate keys.
func UnmarshalDecode(dec *jsontext.Decoder, out any, opts ...json.Options) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	return Unmarshal(raw, out, opts...)
}

// NewDecoder returns a jsontext.Decoder that replaces invalid UTF-8 and lone
// UTF-16 surrogates with U+FFFD while preserving strict duplicate-name checks
// unless opts explicitly enables jsontext.AllowDuplicateNames.
func NewDecoder(r io.Reader, opts ...jsontext.Options) *jsontext.Decoder {
	if len(opts) == 0 {
		return jsontext.NewDecoder(r, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]jsontext.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return jsontext.NewDecoder(r, json.JoinOptions(all...))
}

// IsValid reports whether in is syntactically valid JSON while tolerating
// invalid UTF-8, lone UTF-16 surrogates, and distinct damaged keys that fold
// to U+FFFD, while rejecting genuine duplicate member names unless opts
// explicitly allows them.
func IsValid(in []byte, opts ...jsontext.Options) bool {
	if len(opts) == 0 {
		if jsontext.Value(in).IsValid(jsontext.AllowInvalidUTF8(true)) {
			return true
		}
		_, ok := dedupDamagedObjectKeys(in)
		return ok
	}
	all := make([]jsontext.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	if jsontext.Value(in).IsValid(json.JoinOptions(all...)) {
		return true
	}
	_, ok := dedupDamagedObjectKeys(in)
	return ok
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
