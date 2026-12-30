package searchdb

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestLiteralSpan(t *testing.T) {
	for _, tc := range []struct {
		body, pattern string
		src           int
		want          bool
	}{
		{`model_reasoning_effort = "xhigh"`, `model_reasoning_effort = "xhigh"`, 0, true},
		{`{"command":"model_reasoning_effort = \"xhigh\""}`, `model_reasoning_effort = "xhigh"`, 1, true},
		{`{"command":"model_reasoning_effort: \"xhigh\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"command":"model_reasoning_effort = \"high\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"a":"model_reasoning_effort =","b":"\"xhigh\""}`, `model_reasoning_effort = "xhigh"`, 1, false},
		{`{"command":"C:\\work\\file"}`, `C:\work\file`, 1, true},
		{`{"name": "foo"}`, `"name": "foo"`, 3, true},
		{`{"command":"\u0068ello"}`, "hello", 1, true},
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
	oldLimit := literalMaxNestedString
	literalMaxNestedString = 64
	t.Cleanup(func() { literalMaxNestedString = oldLimit })
	body = wrap(strings.Repeat("a", literalMaxNestedString) + ` echo "hello"`)
	_, _, _, ok := LiteralSpan(1, body, `echo "hello"`)
	assert.False(t, ok)
	_, _, _, ok = LiteralSpan(1, body, "aaaa")
	assert.True(t, ok)
}

func TestLiteralNestedCodeMode(t *testing.T) {
	const pattern = `model_reasoning_effort = "xhigh"`
	for _, tc := range []struct {
		name, call, key, value, pattern string
	}{
		{"command", "tools.exec_command", "command", pattern, pattern},
		{"patch", "tools.apply_patch", "patch", "*** Begin Patch\n+" + pattern + "\n*** End Patch", pattern},
		{"secret", "tools.exec_command", "api_key", "vZ7fK2mQ9xR4pL8sN6cY3wA5", "vZ7fK2mQ9xR4pL8sN6cY3wA5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nested, err := json.Marshal(map[string]string{tc.key: tc.value})
			require.NoError(t, err)
			arg, err := json.Marshal(string(nested))
			require.NoError(t, err)
			body := "const payload = " + string(arg) + "; " + tc.call + "(payload)"
			text, start, end, ok := LiteralSpan(1, body, tc.pattern)
			require.True(t, ok)
			assert.Equal(t, tc.pattern, text[start:end])
			assert.Contains(t, text, tc.key)
			snippet := (db.ContentSearchFilter{}).BuildSnippet(text, start, end)
			if tc.name == "secret" {
				assert.NotContains(t, snippet, tc.value)
			} else {
				assert.Contains(t, snippet, tc.pattern)
			}
		})
	}
}

func TestLiteralSpanKeyContext(t *testing.T) {
	for _, body := range []string{
		`{"api_key":"value"}`,
		`tools.exec_command({api_key:"value"})`,
		`const api_key = "value"; tools.apply_patch(api_key)`,
	} {
		text, start, end, ok := LiteralSpan(1, body, "value")
		require.True(t, ok)
		snippet := (db.ContentSearchFilter{}).BuildSnippet(text, start, end)
		assert.Contains(t, snippet, "api_key")
		assert.Contains(t, snippet, "value")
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
		snippet := (db.ContentSearchFilter{}).BuildSnippet(text, start, end)
		assert.Contains(t, snippet, "SECRET")
		assert.NotContains(t, snippet, "vZ7fK2mQ9xR4pL8sN6cY3wA5")
	}
}

func TestLiteralPasswordHashRedaction(t *testing.T) {
	hash := strings.Repeat("0123456789abcdef", 4)
	text, start, end, ok := LiteralSpan(1, `{"password":"sha256=`+hash+`"}`, hash)
	require.True(t, ok)
	assert.NotContains(t, (db.ContentSearchFilter{}).BuildSnippet(text, start, end), hash)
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
			assert.Contains(t, (db.ContentSearchFilter{}).BuildSnippet(text, start, end), pattern)
		}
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
		assert.Contains(t, (db.ContentSearchFilter{}).BuildSnippet(text, start, end), "plainvalue")
	}
}

func TestLiteralRequiredText(t *testing.T) {
	for _, tc := range []struct{ pattern, want string }{
		{"abcdef", "abcdef"},
		{`abc"defgh`, "defgh"},
		{`"\\/`, ""},
		{"abcd\r\nef", "abcd"},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			got := LiteralRequiredText(tc.pattern)
			if tc.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, []db.RegexText{{Text: tc.want, Decoded: true}}, got)
			}
		})
	}
	long := strings.Repeat("a", 65536)
	assert.Equal(t, []db.RegexText{{Text: long, Decoded: true}}, LiteralRequiredText("abé"+long))
	assert.Equal(t, []db.RegexText{{Text: "abc", Decoded: true}}, LiteralRequiredText("\xffabc"))
}

func TestLiteralInputEncodingFallback(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		src        int
		want       bool
	}{
		{"valid input", `{"command":"C:\\work\\file"}`, literalSrcToolInput, false},
		{"truncated input", `{"command":"C:\\work\\file",`, literalSrcToolInput, true},
		{"malformed input", `{"command":"C:\\work\\file",!}`, literalSrcToolInput, true},
		{"result", `{"command":"C:\\work\\file"}`, literalSrcToolEvent, true},
		{"plain input", `C:\\work\\file`, literalSrcToolInput, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, ok := LiteralSpan(tc.src, tc.body, `C:\\work\\file`)
			assert.Equal(t, tc.want, ok)
		})
	}
}

func TestLiteralArraySecretRedaction(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	text, start, end, ok := LiteralSpan(1, `{"api_key":["vZ7fK2mQ9xR4pL8sN6cY3wA5"]}`, secret)
	require.True(t, ok)
	assert.NotContains(t, (db.ContentSearchFilter{}).BuildSnippet(text, start, end), secret)
}

func TestLiteralEncodedStrings(t *testing.T) {
	for _, body := range []string{`"echo \"hello\""`, `{"output":"\"echo \\\"hello\\\"\""}`} {
		text, start, end, ok := LiteralSpan(1, body, `echo "hello"`)
		require.True(t, ok, body)
		assert.Equal(t, `echo "hello"`, text[start:end])
	}
}

func TestLiteralEncodedArraySecretRedaction(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	text, start, end, ok := LiteralSpan(1, `{"api_key":"[\"vZ7fK2mQ9xR4pL8sN6cY3wA5\"]"}`, secret)
	require.True(t, ok)
	assert.NotContains(t, (db.ContentSearchFilter{}).BuildSnippet(text, start, end), secret)
}

func TestLiteralNestedSecretRedaction(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, body := range []string{
		`{"api_key":"\"vZ7fK2mQ9xR4pL8sN6cY3wA5\""}`,
		`{"api_key":"{\"v\":\"vZ7fK2mQ9xR4pL8sN6cY3wA5\"}"}`,
		`{"api_key":{"v":"vZ7fK2mQ9xR4pL8sN6cY3wA5"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			text, start, end, ok := LiteralSpan(1, body, secret)
			require.True(t, ok)
			assert.NotContains(t, (db.ContentSearchFilter{}).BuildSnippet(text, start, end), secret)
			assert.Contains(t, (db.ContentSearchFilter{RevealSecrets: true}).BuildSnippet(text, start, end), secret)
		})
	}
}
