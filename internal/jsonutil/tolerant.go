package jsonutil

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
)

// Marshal encodes in as JSON while replacing invalid UTF-8 and lone UTF-16
// surrogates inside strings or embedded jsontext.Value fields with U+FFFD.
func Marshal(in any, opts ...json.Options) ([]byte, error) {
	if len(opts) == 0 {
		return json.Marshal(in, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return json.Marshal(in, json.JoinOptions(all...))
}

// MarshalWrite encodes in to w as JSON while replacing invalid UTF-8 and lone
// UTF-16 surrogates with U+FFFD.
func MarshalWrite(w io.Writer, in any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.MarshalWrite(w, in, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return json.MarshalWrite(w, in, json.JoinOptions(all...))
}

// Unmarshal decodes JSON bytes into out while replacing invalid UTF-8 and lone
// UTF-16 surrogates (such as truncated emoji escapes) with U+FFFD.
func Unmarshal(in []byte, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.Unmarshal(in, out, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return json.Unmarshal(in, out, json.JoinOptions(all...))
}

// UnmarshalRead decodes JSON from r into out while replacing invalid UTF-8 and
// lone UTF-16 surrogates with U+FFFD.
func UnmarshalRead(r io.Reader, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.UnmarshalRead(r, out, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return json.UnmarshalRead(r, out, json.JoinOptions(all...))
}

// UnmarshalDecode decodes the next JSON value from dec into out while
// replacing invalid UTF-8 and lone UTF-16 surrogates with U+FFFD.
func UnmarshalDecode(dec *jsontext.Decoder, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.UnmarshalDecode(dec, out, jsontext.AllowInvalidUTF8(true))
	}
	all := make([]json.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return json.UnmarshalDecode(dec, out, json.JoinOptions(all...))
}

// NewDecoder returns a jsontext.Decoder that replaces invalid UTF-8 and lone
// UTF-16 surrogates with U+FFFD.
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
// invalid UTF-8 and lone UTF-16 surrogates.
func IsValid(in []byte, opts ...jsontext.Options) bool {
	if len(opts) == 0 {
		return jsontext.Value(in).IsValid(jsontext.AllowInvalidUTF8(true))
	}
	all := make([]jsontext.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return jsontext.Value(in).IsValid(json.JoinOptions(all...))
}

// Canonicalize canonicalizes *v in place while tolerating invalid UTF-8 and
// lone UTF-16 surrogates.
func Canonicalize(v *jsontext.Value, opts ...jsontext.Options) error {
	if len(opts) == 0 {
		return v.Canonicalize(jsontext.AllowInvalidUTF8(true))
	}
	all := make([]jsontext.Options, 0, len(opts)+1)
	all = append(all, jsontext.AllowInvalidUTF8(true))
	all = append(all, opts...)
	return v.Canonicalize(json.JoinOptions(all...))
}
