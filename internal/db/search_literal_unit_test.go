package db

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/secrets"
)

func TestLiteralSpan(t *testing.T) {
	for _, tc := range []struct {
		body, pattern string
		src           int
		want          bool
	}{
		{`{"command":"echo hello"}`, "command", 1, true},
		{`{"command":"model_reasoning_effort: \"xhigh\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"command":"model_reasoning_effort = \"high\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"command":"HELLO"}`, "hello", 1, false},
		{`["hello",{"a":"world"}]`, "world", 1, true},
		{`{"a":"miss","a":"hello"}`, "hello", 1, true},
		{`"hello"`, `"hello"`, 1, true},
		{`{"command":"echo hello"}`, "command", 0, true},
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

func TestLiteralAssignmentSnippetRedaction(t *testing.T) {
	for _, body := range []string{
		`{"command":"SECRET = \"vZ7fK2mQ9xR4pL8sN6cY3wA5\""}`,
		`tools.exec_command({cmd:"SECRET = \"vZ7fK2mQ9xR4pL8sN6cY3wA5\""})`,
	} {
		text, start, end, ok := LiteralSpan(1, body, "SECRET")
		require.True(t, ok)
		snippet := (ContentSearchFilter{}).BuildSnippet(text, start, end)
		assert.Contains(t, snippet, "SECRET")
		assert.NotContains(t, snippet, "vZ7fK2mQ9xR4pL8sN6cY3wA5")
	}
}

func TestLiteralDecodedAssignmentSnippet(t *testing.T) {
	const pattern = `model_reasoning_effort = "xhigh"`
	for _, body := range []string{
		`{"command":"model_reasoning_effort = \"xhigh\""}`,
		`{"output":"model_reasoning_effort = \"xhigh\""}`,
		`tools.exec_command({cmd:"model_reasoning_effort = \"xhigh\""})`,
		`const command = "model_reasoning_effort = \"xhigh\""; tools.exec_command(command)`,
	} {
		for _, src := range []int{1, 2, 3} {
			if src != 1 && !strings.HasPrefix(body, "{") {
				continue
			}
			text, start, end, ok := LiteralSpan(src, body, pattern)
			require.True(t, ok, body)
			assert.Contains(t, (ContentSearchFilter{}).BuildSnippet(text, start, end), pattern)
		}
	}
}

func TestLiteralCodeModeFieldOrder(t *testing.T) {
	for range 100 {
		text, start, end, ok := LiteralSpan(1, `tools.exec_command({z:"needle last", a:"needle first"})`, "needle")
		require.True(t, ok)
		require.Equal(t, "a: needle first", text)
		assert.Equal(t, "needle", text[start:end])
	}
}

func TestLiteralAssignmentRedactionParity(t *testing.T) {
	for _, body := range []string{
		`{"api_key":"NAME=plainvalue"}`,
		`tools.exec_command({api_key:"NAME=plainvalue"})`,
		`const api_key = "NAME=plainvalue"; tools.apply_patch(api_key)`,
	} {
		text, start, end, ok := LiteralSpan(1, body, "plainvalue")
		require.True(t, ok)
		// The secret scanner does not classify this low-entropy value as a secret,
		// even with its field name attached by an assignment separator.
		assert.Equal(t, "api_key: NAME=plainvalue", secrets.Redact("api_key: NAME=plainvalue"))
		assert.Contains(t, (ContentSearchFilter{}).BuildSnippet(text, start, end), "plainvalue")
	}
}
