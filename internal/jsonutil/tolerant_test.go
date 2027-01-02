package jsonutil

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTolerantDecodingReplacesLoneSurrogates(t *testing.T) {
	t.Parallel()
	const payload = `{"text":"before \ud83d after"}`

	var viaBytes struct {
		Text string `json:"text"`
	}
	require.NoError(t, Unmarshal([]byte(payload), &viaBytes))
	assert.Equal(t, "before \ufffd after", viaBytes.Text)

	var viaRead struct {
		Text string `json:"text"`
	}
	require.NoError(t, UnmarshalRead(strings.NewReader(payload), &viaRead))
	assert.Equal(t, "before \ufffd after", viaRead.Text)

	dec := NewDecoder(strings.NewReader(payload))
	var viaDecode struct {
		Text string `json:"text"`
	}
	require.NoError(t, UnmarshalDecode(dec, &viaDecode))
	assert.Equal(t, "before \ufffd after", viaDecode.Text)

	// Extra caller options are preserved alongside AllowInvalidUTF8.
	const dupPayload = `{"text":"first","text":"second \ud83d"}`
	var viaDup struct {
		Text string `json:"text"`
	}
	require.NoError(t, Unmarshal([]byte(dupPayload), &viaDup, jsontext.AllowDuplicateNames(true)))
	assert.Equal(t, "second \ufffd", viaDup.Text)
	assert.True(t, IsValid([]byte(payload)))
	assert.True(t, IsValid([]byte(dupPayload), jsontext.AllowDuplicateNames(true)))
	assert.False(t, IsValid([]byte(`{"broken":`)))

	// Marshaling structs containing raw jsontext.Value with lone surrogates
	// must replace the lone surrogate with U+FFFD instead of failing.
	marshaled, err := Marshal(struct {
		Raw jsontext.Value `json:"raw"`
	}{Raw: jsontext.Value(payload)})
	require.NoError(t, err)
	assert.Contains(t, string(marshaled), "before \ufffd after")
}

func TestStrictStringAndSanitizeRawJSON(t *testing.T) {
	t.Parallel()

	var ok struct {
		ID   StrictString `json:"id"`
		Null StrictString `json:"null_id"`
	}
	require.NoError(t, Unmarshal([]byte(`{"id":"ok-1","null_id":null}`), &ok))
	assert.Equal(t, StrictString("ok-1"), ok.ID)
	assert.Equal(t, StrictString(""), ok.Null)

	for _, bad := range []string{`{"id":"bad-\ud83d"}`, "{\"id\":\"bad-\xff\"}"} {
		var dst struct {
			ID StrictString `json:"id"`
		}
		require.Error(t, Unmarshal([]byte(bad), &dst), "expected strict ID rejection for %q", bad)
	}

	// Clean JSON keeps its original formatting verbatim.
	assert.Equal(t, `{"path": "foo.go"}`, SanitizeRawJSON(jsontext.Value(` {"path": "foo.go"} `)))
	// Damaged bytes and lone surrogates are replaced with U+FFFD.
	assert.Equal(t, `{"a":"x`+"\ufffd"+`y","b":"`+"\ufffd"+`"}`, SanitizeRawJSON(jsontext.Value(`{"a":"x`+"\xff"+`y","b":"\ud83d"}`)))

	// Distinct damaged object keys that collapse to U+FFFD must still produce
	// valid JSON instead of returning the original invalid input unchanged,
	// while preserving large integers and out-of-range float literals verbatim.
	for _, tc := range []struct {
		raw      string
		contains string
	}{
		{raw: `{"\ud83d":1,"\ud83e":2}`, contains: "\ufffd"},
		{raw: `{"outer":{"\ud83d":1,"\ud83e":2}}`, contains: "\ufffd"},
		{raw: `{"\ud83d":1,"\ud83e":2,"n":9007199254740993}`, contains: `"n":9007199254740993`},
		{raw: `{"\ud83d":1,"\ud83e":2,"n":1e999}`, contains: `"n":1e999`},
	} {
		sanitized := SanitizeRawJSON(jsontext.Value(tc.raw))
		assert.True(t, jsontext.Value(sanitized).IsValid(), "expected valid JSON for %s, got %s", tc.raw, sanitized)
		assert.Contains(t, sanitized, tc.contains)
	}

	// Marshal, MarshalWrite, and Canonicalize must also handle colliding
	// damaged object keys inside embedded jsontext.Value payloads.
	colliding := jsontext.Value(`{"meta":{"\ud83d":1,"\ud83e":2},"ok":"yes"}`)
	marshaled, err := Marshal(map[string]jsontext.Value{"payload": colliding}, json.Deterministic(true))
	require.NoError(t, err)
	assert.True(t, jsontext.Value(marshaled).IsValid())
	assert.Contains(t, string(marshaled), `"ok":"yes"`)

	var writeBuf bytes.Buffer
	require.NoError(t, MarshalWrite(&writeBuf, struct {
		Payload jsontext.Value `json:"payload"`
	}{Payload: colliding}))
	assert.True(t, jsontext.Value(writeBuf.Bytes()).IsValid())
	assert.Contains(t, writeBuf.String(), `"ok":"yes"`)

	canonical := jsontext.Value(`{"b":1,"a":{"\ud83d":1,"\ud83e":2}}`)
	require.NoError(t, Canonicalize(&canonical))
	assert.True(t, canonical.IsValid())
	assert.Equal(t, "{\"a\":{\"\ufffd\":2},\"b\":1}", string(canonical))
}

func TestRejectsGenuineDuplicateKeysWhileDeduplicatingCollidingDamagedKeys(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "duplicate_valid_key", raw: `{"id":"B","id":"A"}`},
		{name: "duplicate_escaped_valid_key", raw: `{"id":"B","\u0069d":"A"}`},
		{name: "duplicate_identical_surrogate_key", raw: `{"\ud83d":1,"\ud83d":2}`},
		{name: "duplicate_valid_with_colliding_damaged_sibling", raw: `{"meta":{"\ud83d":1,"\ud83e":2},"id":"B","id":"A"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := []byte(tc.raw)

			var dst struct {
				ID StrictString `json:"id"`
			}
			require.Error(t, Unmarshal(raw, &dst))
			require.Error(t, UnmarshalRead(bytes.NewReader(raw), &dst))
			require.Error(t, UnmarshalDecode(NewDecoder(bytes.NewReader(raw)), &dst))
			_, decErr := NewDecoder(bytes.NewReader(raw)).ReadValue()
			require.Error(t, decErr)
			assert.False(t, IsValid(raw))

			_, err := Marshal(jsontext.Value(raw))
			require.Error(t, err)
			_, err = Marshal(struct {
				Data jsontext.Value `json:"data"`
			}{Data: jsontext.Value(raw)})
			require.Error(t, err)

			var writeBuf bytes.Buffer
			require.Error(t, MarshalWrite(&writeBuf, struct {
				Data jsontext.Value `json:"data"`
			}{Data: jsontext.Value(raw)}))

			c := jsontext.Value(slices.Clone(raw))
			require.Error(t, Canonicalize(&c))
		})
	}

	// Colliding distinct damaged sibling keys still succeed when identifiers
	// are valid, and still fail StrictString when an identifier is damaged.
	var okDst struct {
		ID StrictString `json:"id"`
	}
	require.NoError(t, Unmarshal([]byte(`{"meta":{"\ud83d":1,"\ud83e":2},"id":"ok-1"}`), &okDst))
	assert.Equal(t, StrictString("ok-1"), okDst.ID)

	var badDst struct {
		ID StrictString `json:"id"`
	}
	err := Unmarshal([]byte(`{"meta":{"\ud83d":1,"\ud83e":2},"id":"bad-\ud83d"}`), &badDst)
	require.ErrorIs(t, err, ErrInvalidStrictString)
}

type strictKeyMap map[string]int

func (m *strictKeyMap) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '{' {
		return errors.New("expected object")
	}
	out := make(map[string]int)
	for dec.PeekKind() != '}' {
		var key StrictString
		if err := key.UnmarshalJSONFrom(dec); err != nil {
			return err
		}
		var val int
		if err := UnmarshalDecode(dec, &val); err != nil {
			return err
		}
		out[string(key)] = val
	}
	_, err = dec.ReadToken()
	*m = out
	return err
}

func TestUnmarshalStrictKeyCollisionOrderIndependent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "damaged_then_replacement",
			raw:  `{"mapping":{"n-\ud83d":1,"n-\ufffd":2}}`,
		},
		{
			name: "replacement_then_damaged",
			raw:  `{"mapping":{"n-\ufffd":2,"n-\ud83d":1}}`,
		},
		{
			name: "earlier_non_strict_collision_then_damaged_first",
			raw:  `{"meta":{"k\ud83a":1,"k\ud83b":2},"mapping":{"n-\ud83d":1,"n-\ufffd":2}}`,
		},
		{
			name: "earlier_non_strict_collision_then_replacement_first",
			raw:  `{"meta":{"k\ud83a":1,"k\ud83b":2},"mapping":{"n-\ufffd":2,"n-\ud83d":1}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var dst struct {
				Mapping strictKeyMap `json:"mapping"`
			}
			err := Unmarshal([]byte(tc.raw), &dst)
			require.ErrorIs(t, err, ErrInvalidStrictString)
		})
	}
}
