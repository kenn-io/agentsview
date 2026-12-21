package db

import (
	"encoding/json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestLiteralSpan(t *testing.T) {
	for _, tc := range []struct {
		body, pattern string
		src           int
		want          bool
	}{
		{`{"command":"echo \"hello\""}`, `echo "hello"`, 1, true},
		{`{"command":"echo hello"}`, "command", 1, false},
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
	body := `{"command":"hello"}`
	for depth := 0; depth <= 4; depth++ {
		_, _, _, ok := LiteralSpan(1, body, "command")
		assert.Equal(t, depth > 3, ok)
		body = wrap(body)
	}
	body = wrap(`{"command":"` + strings.Repeat("a", literalMaxNestedString) + `"}`)
	_, _, _, ok := LiteralSpan(1, body, "command")
	assert.True(t, ok)
}
func TestLiteralRequiredText(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    []RegexText
	}{
		{`foo "bar"`, []RegexText{{Text: "foo "}, {Text: "bar"}}},
		{"ab", nil}, {"éfoo/bar", []RegexText{{Text: "foo"}, {Text: "bar"}}},
	} {
		assert.Equal(t, tc.want, LiteralRequiredText(tc.pattern))
	}
}
