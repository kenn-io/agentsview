package db

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLiteralSpan(t *testing.T) {
	for _, tc := range []struct {
		body, pattern string
		src           int
		want          bool
	}{
		{`{"command":"echo \"hello\""}`, `echo "hello"`, 1, true},
		{`{"command":"echo hello"}`, "command", 1, true},
		{`{"a":"foo","b":"bar"}`, "foobar", 1, false},
		{`{"command":"model_reasoning_effort: \"xhigh\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"command":"model_reasoning_effort = \"high\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"command":"HELLO"}`, "hello", 1, false},
		{`["hello",{"a":"world"}]`, "world", 1, true},
		{`{"a":"miss","a":"hello"}`, "hello", 1, true},
		{`"hello"`, `"hello"`, 1, true},
		{`{"command":"echo hello"}`, "command", 0, true},
		{`tools.exec_command({cmd:"echo \"hello\""})`, `echo "hello"`, 1, true},
		{`tools.exec_command({cmd:"foo\
bar"})`, "foobar", 1, true},
		{`model_reasoning_effort = \"xhigh\"`, `model_reasoning_effort = "xhigh"`, 3, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			text, s, e, ok := LiteralSpan(tc.src, tc.body, tc.pattern)
			require.Equal(t, tc.want, ok)
			if ok {
				assert.Equal(t, tc.pattern, text[s:e])
			}
		})
	}
	wrap := func(s string) string {
		b, err := json.Marshal(map[string]string{"value": s})
		require.NoError(t, err)
		return string(b)
	}
	body := `{"command":"echo \"hello\""}`
	for depth := range 5 {
		_, _, _, ok := LiteralSpan(1, body, `echo "hello"`)
		assert.Equal(t, depth <= literalMaxReparse, ok)
		body = wrap(body)
	}
	body = wrap(strings.Repeat("a", literalMaxNestedString) + ` echo "hello"`)
	_, _, _, ok := LiteralSpan(1, body, `echo "hello"`)
	assert.False(t, ok)
	_, _, _, ok = LiteralSpan(1, body, "aaaa")
	assert.True(t, ok)
}

func TestLiteralSpanKeyContext(t *testing.T) {
	for _, body := range []string{
		`{"api_key":"value"}`,
		`tools.exec_command({api_key:"value"})`,
		`const api_key = "value"; tools.apply_patch(api_key)`,
	} {
		text, start, end, ok := LiteralSpan(1, body, "value")
		require.True(t, ok)
		assert.Equal(t, "api_key: value", text)
		assert.Equal(t, "value", text[start:end])
	}
}
