package stringutil

import (
	"encoding/json/jsontext"
	"strings"
)

// QuoteJSON returns s as a JSON string. Each invalid UTF-8 byte becomes the
// Unicode replacement character, so text from outside always encodes.
func QuoteJSON(s string) string {
	// The only error reports that invalid bytes were replaced.
	quoted, _ := jsontext.AppendQuote(nil, s)
	return string(quoted)
}

// JSONObject returns a JSON object of string members, given as name and value,
// in the order given. It quotes them as QuoteJSON does. Names must be distinct.
func JSONObject(members ...[2]string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, member := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(QuoteJSON(member[0]))
		b.WriteByte(':')
		b.WriteString(QuoteJSON(member[1]))
	}
	b.WriteByte('}')
	return b.String()
}
