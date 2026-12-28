package stringutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestQuoteJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", `""`},
		{"escapes", "a\"\\\n\x01", `"a\"\\\n\u0001"`},
		{"no HTML escapes", "<b>&", `"<b>&"`},
		{"invalid UTF-8", "ok \xff\xfe end", "\"ok \ufffd\ufffd end\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, QuoteJSON(tt.in))
		})
	}
}

func TestJSONObject(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `{}`, JSONObject())
	assert.Equal(t, "{\"b\":\"1\",\"a\":\"x\ufffd\"}",
		JSONObject([2]string{"b", "1"}, [2]string{"a", "x\xff"}))
}
