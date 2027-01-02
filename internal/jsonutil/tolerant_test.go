package jsonutil

import (
	"encoding/json/jsontext"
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
}
