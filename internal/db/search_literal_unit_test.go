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
			text, s, e, _, ok := LiteralSpan(tc.src, tc.body, tc.pattern)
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
		_, _, _, _, ok := LiteralSpan(1, body, `echo "hello"`)
		assert.Equal(t, depth <= literalMaxReparse, ok)
		body = wrap(body)
	}
	oldLimit := literalMaxNestedString
	literalMaxNestedString = 64
	t.Cleanup(func() { literalMaxNestedString = oldLimit })
	body = wrap(strings.Repeat("a", literalMaxNestedString) + ` echo "hello"`)
	_, _, _, _, ok := LiteralSpan(1, body, `echo "hello"`)
	assert.False(t, ok)
	_, _, _, _, ok = LiteralSpan(1, body, "aaaa")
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
			text, start, end, context, ok := LiteralSpan(1, body, tc.pattern)
			require.True(t, ok)
			assert.Equal(t, tc.pattern, text[start:end])
			assert.Contains(t, text, tc.key)
			snippet := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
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
		text, start, end, context, ok := LiteralSpan(1, body, "value")
		require.True(t, ok)
		snippet := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
		assert.Contains(t, snippet, "api_key")
		assert.Contains(t, snippet, "value")
		assert.Equal(t, "value", text[start:end])
	}
}

func TestLiteralIndentedAssignmentOffsets(t *testing.T) {
	for _, body := range []string{
		`{"command":"  id=plainvalue"}`,
		`tools.exec_command({command:"  id=plainvalue"})`,
	} {
		for _, tc := range []struct{ pattern, span string }{
			{" ", " "},
			{"  ", "  "},
			{" id", " id"},
			{"  id=plainvalue", "  id=plainvalue"},
			{"id=plainvalue", "id=plainvalue"},
			{"plainvalue", "plainvalue"},
		} {
			t.Run(body+tc.pattern, func(t *testing.T) {
				text, start, end, _, ok := LiteralSpan(1, body, tc.pattern)
				require.True(t, ok)
				require.LessOrEqual(t, end, len(text))
				assert.Equal(t, tc.span, text[start:end])
			})
		}
	}
}

func TestLiteralAssignmentSnippetRedaction(t *testing.T) {
	for _, body := range []string{
		`{"command":"SECRET = \"vZ7fK2mQ9xR4pL8sN6cY3wA5\""}`,
		`tools.exec_command({cmd:"SECRET = \"vZ7fK2mQ9xR4pL8sN6cY3wA5\""})`,
	} {
		text, start, end, context, ok := LiteralSpan(1, body, "SECRET")
		require.True(t, ok)
		snippet := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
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
			text, start, end, context, ok := LiteralSpan(src, body, pattern)
			require.True(t, ok, body)
			assert.Contains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), pattern)
			assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), "_"+pattern)
		}
	}
}

func TestLiteralAssignmentRedactionParity(t *testing.T) {
	for _, body := range []string{
		`{"api_key":"NAME=plainvalue"}`,
		`tools.exec_command({api_key:"NAME=plainvalue"})`,
		`const api_key = "NAME=plainvalue"; tools.apply_patch(api_key)`,
	} {
		text, start, end, context, ok := LiteralSpan(1, body, "plainvalue")
		require.True(t, ok)
		assert.Contains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), "plainvalue")
	}
}

func TestLiteralJSONString(t *testing.T) {
	const pattern = `echo "hello"`
	encode := func(value string) string {
		b, err := json.Marshal(value)
		require.NoError(t, err)
		return string(b)
	}
	for _, src := range []int{1, 2, 3} {
		body := encode(pattern)
		for depth := range literalMaxReparse + 2 {
			text, start, end, _, ok := LiteralSpan(src, body, pattern)
			require.Equal(t, depth <= literalMaxReparse, ok)
			if ok {
				assert.Equal(t, pattern, text[start:end])
			}
			_, _, _, _, raw := LiteralSpan(src, body, body)
			assert.True(t, raw)
			body = encode(body)
		}
	}
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, body := range []string{
		`{"api_key":` + encode(encode(secret)) + `}`,
		`{"api_key":` + encode(`[`+encode(encode(secret))+`]`) + `}`,
		`tools.exec_command({api_key:` + encode(encode(secret)) + `})`,
	} {
		text, start, end, context, ok := LiteralSpan(1, body, secret)
		require.True(t, ok)
		assert.Equal(t, secret, text[start:end])
		assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), secret)
	}
}

func TestLiteralJSONStringSizeLimit(t *testing.T) {
	oldLimit := literalMaxNestedString
	literalMaxNestedString = 64
	t.Cleanup(func() { literalMaxNestedString = oldLimit })
	body, err := json.Marshal(strings.Repeat("a", literalMaxNestedString) + `echo "hello"`)
	require.NoError(t, err)
	_, _, _, _, decoded := LiteralSpan(2, string(body), `echo "hello"`)
	assert.False(t, decoded)
	_, _, _, _, raw := LiteralSpan(2, string(body), "aaaa")
	assert.True(t, raw)
}

func TestLiteralJSONStringTrailingText(t *testing.T) {
	for _, src := range []int{1, 2, 3} {
		body := `"hello" and goodbye`
		text, start, end, _, ok := LiteralSpan(src, body, "hello")
		require.True(t, ok)
		assert.Equal(t, body, text)
		assert.Equal(t, "hello", text[start:end])
		_, _, _, _, ok = LiteralSpan(src, `"\u0068ello" suffix`, "hello")
		assert.False(t, ok)
	}
}

func TestLiteralNestedShortKeyRedaction(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	nested, err := json.Marshal(`{"id":"\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}`)
	require.NoError(t, err)
	for _, body := range []string{
		`{"api_key":` + string(nested) + `}`,
		`tools.exec_command({api_key:` + string(nested) + `})`,
	} {
		text, start, end, context, ok := LiteralSpan(1, body, secret)
		require.True(t, ok)
		assert.Equal(t, secret, text[start:end])
		assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), secret)
	}
}

func TestLiteralNestedContainerRedaction(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, body := range []string{
		`{"api_key":{"id":"\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
		`{"api_key":[{"id":"\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}]}`,
		`{"api_key":{"id":"id=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
		`{"api_key":{"id":" id=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
		`{"api_key":{"id":"\t\nid=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
		`{"api_key":"{\"id\":\"id=\\u0076Z7fK2mQ9xR4pL8sN6cY3wA5\"}"}`,
		`tools.exec_command({api_key:"id=vZ7fK2mQ9xR4pL8sN6cY3wA5"})`,
	} {
		t.Run(body, func(t *testing.T) {
			text, start, end, context, ok := LiteralSpan(1, body, secret)
			require.True(t, ok)
			assert.Equal(t, secret, text[start:end])
			assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), secret)
		})
	}
}

func TestLiteralNestedContainerOrdinaryAssignment(t *testing.T) {
	const pattern = `model_reasoning_effort = "xhigh"`
	for _, body := range []string{
		`{"api_key":{"id":"model_reasoning_effort = \"xhigh\""}}`,
		`{"api_key":[{"id":"model_reasoning_effort = \"xhigh\""}]}`,
		`{"api_key":{"id":"unrelated"},"command":"model_reasoning_effort = \"xhigh\""}`,
	} {
		text, start, end, context, ok := LiteralSpan(1, body, pattern)
		require.True(t, ok)
		assert.Equal(t, pattern, text[start:end])
		assert.Contains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), pattern)
	}
}

func TestLiteralAssignmentKeyMustStartWithLetter(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, body := range []string{
		`{"api_key":{"x":"_id=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
		`{"api_key":{"x":"  _abc=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
		`{"api_key":{"x":"__=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			text, start, end, context, ok := LiteralSpan(1, body, secret)
			require.True(t, ok)
			assert.Equal(t, secret, text[start:end])
			assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), secret)
		})
	}
}

func TestLiteralAssignmentKeepsMatchedDecodedText(t *testing.T) {
	const body = `{"api_key":{"id":"  id=plainvalue"}}`
	for _, pattern := range []string{" id", "  id", "id", "i", "id=plainvalue", "  id=plainvalue"} {
		t.Run(pattern, func(t *testing.T) {
			text, start, end, context, ok := LiteralSpan(1, body, pattern)
			require.True(t, ok)
			assert.Equal(t, pattern, text[start:end])
			assert.Contains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), pattern)
		})
	}
}

func TestLiteralIndentedAssignmentKeepsMatchAndMasksNestedSecret(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, ident := range []string{"id", "_id"} {
		body := `{"api_key":{"x":"  ` + ident + `=\u0076Z7fK2mQ9xR4pL8sN6cY3wA5"}}`
		pattern := "  " + ident + "=" + secret
		t.Run(ident, func(t *testing.T) {
			text, start, end, context, ok := LiteralSpan(1, body, pattern)
			require.True(t, ok)
			assert.Equal(t, pattern, text[start:end])
			masked := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
			assert.Contains(t, masked, "  "+ident+"=")
			assert.NotContains(t, masked, secret)
			revealed := (ContentSearchFilter{RevealSecrets: true}).BuildSnippetWithContext(text, start, end, context)
			assert.Contains(t, revealed, pattern)
		})
	}
}

func TestLiteralAssignmentWithNonLetterField(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, key := range []string{"_key", "123key", "-", "x-y", "空", "", "a.b", "\"", "\n"} {
		for _, ident := range []string{"id", "_id"} {
			body, err := json.Marshal(map[string]string{key: ident + "=" + secret})
			require.NoError(t, err)
			pattern := ident + "=" + secret
			t.Run(key+"/"+ident, func(t *testing.T) {
				text, start, end, context, ok := LiteralSpan(1, string(body), pattern)
				require.True(t, ok)
				assert.Equal(t, pattern, text[start:end])
				masked := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
				assert.Contains(t, masked, ident+"=")
				assert.NotContains(t, masked, secret)
				revealed := (ContentSearchFilter{RevealSecrets: true}).BuildSnippetWithContext(text, start, end, context)
				assert.Contains(t, revealed, pattern)
			})
		}
	}
}

func TestLiteralAssignmentCollision(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, value := range []string{
		"abc=_Q7h2L8v4Y9m3W5k6P1c0B3tF=" + secret,
		"abc=Q7h2L8v4Y9m3W5k6P1c0B3tF=" + secret,
		"abc=Q7h2L8v4Y9m3W5k6P1c0B3tF=Q7h2L8v4Y9m3W5k6P1c0B3tF=" + secret,
		"abc=Q7h2L8v4Y9m3W5k6P1c0B3tF=id=" + secret,
		"abc=7h2L8v4Y9m3W5k6P1c0B3tF=" + secret,
		"abc=Q7h2L8v4Y9m3W5k6P1c0B3tF=1d=" + secret,
		"abc=12=" + secret,
		"abc=1=2=3=" + secret,
	} {
		body, err := json.Marshal(map[string]string{"api_key": value})
		require.NoError(t, err)
		text, start, end, context, ok := LiteralSpan(1, string(body), value)
		require.True(t, ok)
		assert.Equal(t, value, text[start:end])
		assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), secret[:len(secret)-4])
		assert.Contains(t, (ContentSearchFilter{RevealSecrets: true}).BuildSnippetWithContext(text, start, end, context), value)
	}
}

func TestLiteralRedactionUnusualFieldsAndNestedAssignments(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	for _, tc := range []struct{ key, value string }{
		{"x", secret},
		{"123", secret},
		{"_", secret},
		{"空", secret},
		{"command", "abc=id = " + secret},
		{"command", "run abc=id = " + secret},
		{"command", "abc=" + strings.Repeat("id=", 20) + secret},
	} {
		t.Run(tc.key+tc.value[:min(10, len(tc.value))], func(t *testing.T) {
			body, err := json.Marshal(map[string]string{tc.key: tc.value})
			require.NoError(t, err)
			text, start, end, context, ok := LiteralSpan(1, string(body), secret)
			require.True(t, ok)
			assert.NotContains(t, (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context), secret[:len(secret)-4])
			assert.Contains(t, (ContentSearchFilter{RevealSecrets: true}).BuildSnippetWithContext(text, start, end, context), secret)
		})
	}
}

func TestLiteralSnippetKeepsAssetsAndUnrelatedText(t *testing.T) {
	asset := "asset://ae4b3280e56e2faf83f414a6e3dabe9d5fbe18976544c05fed121accb85b53fc.png"
	for _, tc := range []struct{ value, match string }{
		{asset, asset},
		{strings.Repeat("ordinary: ", 20) + "visible result", "visible result"},
		{strings.Repeat("id=", 20) + "vZ7fK2mQ9xR4pL8sN6cY3wA5", "id="},
	} {
		body, err := json.Marshal(map[string]string{"command": tc.value})
		require.NoError(t, err)
		text, start, end, context, ok := LiteralSpan(1, string(body), tc.match)
		require.True(t, ok)
		snippet := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
		assert.Contains(t, snippet, tc.match)
		assert.NotContains(t, snippet, "vZ7fK2mQ9xR4pL8sN6cY3wA5")
	}
}

func TestLiteralInsertionsBoundedByWindow(t *testing.T) {
	const secret = "vZ7fK2mQ9xR4pL8sN6cY3wA5"
	pad := strings.Repeat("k:v=", 80)
	for name, value := range map[string]string{
		"separators after":   "visible result " + pad,
		"separators around":  pad + "visible result " + pad,
		"assignment, before": "cfg=" + pad + "visible result",
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"command": value})
			require.NoError(t, err)
			text, start, end, context, ok := LiteralSpan(1, string(body), "visible result")
			require.True(t, ok)
			assert.Equal(t, "visible result", text[start:end])
			assert.LessOrEqual(t, len(context.Insertions), 2*(ContentSnippetRadius+len("visible result"))+2)
		})
	}

	// A nested secret that starts far before the window and runs into it is
	// still masked, and text around it stays visible.
	long := secret + strings.Repeat("aB3dE5gH7jK9mN1pQ", 20)
	value := "note: " + strings.Repeat("ordinary text. ", 80) + "id=" + long + " visible tail"
	body, err := json.Marshal(map[string]string{"command": value})
	require.NoError(t, err)
	text, start, end, context, ok := LiteralSpan(1, string(body), "visible tail")
	require.True(t, ok)
	snippet := (ContentSearchFilter{}).BuildSnippetWithContext(text, start, end, context)
	assert.Contains(t, snippet, "visible tail")
	assert.NotContains(t, snippet, "aB3dE5gH7jK9mN1pQ")
	assert.LessOrEqual(t, len(context.Insertions), 2*(ContentSnippetRadius+len("visible tail"))+2)
}

func BenchmarkLiteralInsertionsBoundedByWindow(b *testing.B) {
	pad := strings.Repeat("k:v=", 50_000)
	for name, value := range map[string]string{
		"separators after":   "visible result " + pad,
		"separators around":  pad + "visible result " + pad,
		"assignment, before": "cfg=" + pad + "visible result",
	} {
		b.Run(name, func(b *testing.B) {
			body, err := json.Marshal(map[string]string{"command": value})
			require.NoError(b, err)
			input := string(body)
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				LiteralSpan(1, input, "visible result")
			}
		})
	}
}
