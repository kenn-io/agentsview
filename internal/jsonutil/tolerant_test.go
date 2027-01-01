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
