package publish

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	goldparser "github.com/yuin/goldmark/v2/parser"
	goldhtml "github.com/yuin/goldmark/v2/renderer/html"
	"golang.org/x/net/html"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// testSession returns a *db.Session with sensible defaults.
// Override fields after calling or via functional options.
func testSession(
	opts ...func(*db.Session),
) *db.Session {
	s := &db.Session{
		ID:           "test-id",
		Project:      "proj",
		Agent:        "claude",
		MessageCount: 0,
		StartedAt:    new("2025-01-15T10:00:00Z"),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// stubServer returns an httptest.Server that responds with
// the given status code and body. Caller must defer ts.Close().
func stubServer(
	t *testing.T, expectedMethod string, expectedToken string, status int, body string,
) *httptest.Server {
	t.Helper()
	return httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, expectedMethod, r.Method)
				assert.Equal(t, "agentsview", r.Header.Get("User-Agent"))
				assert.Equal(t, "token "+expectedToken, r.Header.Get("Authorization"))
				w.WriteHeader(status)
				if body != "" {
					w.Write([]byte(body))
				}
			},
		),
	)
}

// assertErrorContains checks that err is non-nil and contains want.
func assertErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	require.Error(t, err, "expected error containing %q", want)
	assert.Contains(t, err.Error(), want)
}

// assertContextCancelled checks that err is non-nil and
// wraps context.Canceled.
func assertContextCancelled(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err, "expected error for cancelled context")
	if !errors.Is(err, context.Canceled) &&
		!strings.Contains(
			err.Error(), "context canceled",
		) {
		assert.Fail(t,
			"expected context.Canceled",
			"got: %v", err,
		)
	}
}

func TestSessionExportsReplacePromptImageAssets(t *testing.T) {
	t.Parallel()
	session := &db.Session{Project: "project-a", Agent: "claude"}
	ref := "asset://" + strings.Repeat("a", 64) + ".png"
	embedded := "data:image/png;base64,AAEC"
	example := "![image](data:image/png;base64,AQID)"
	msgs := []db.Message{{Role: "user", Content: "![image](" + ref + ")\n![image](" + embedded + ")\n\nReview this screenshot.\n\n" + example}}
	for _, out := range []string{
		SessionHTML(session, msgs),
		generateExportMarkdown(session, msgs, MarkdownOptions{}),
	} {
		assert.Contains(t, out, "[image unavailable]")
		assert.Contains(t, out, "Review this screenshot.")
		assert.NotContains(t, out, ref)
		assert.NotContains(t, out, embedded)
		assert.Contains(t, out, "data:image/png;base64,AQID")
		assert.Equal(t, 2, strings.Count(out, "[image unavailable]"))
	}
}

func TestFormatTimestamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			"RFC3339",
			"2025-01-15T10:30:00Z",
			"2025-01-15 10:30:00 +00:00",
		},
		{
			"RFC3339Nano",
			"2025-06-01T08:15:30.123456789Z",
			"2025-06-01 08:15:30 +00:00",
		},
		{
			"RFC3339_WithOffset",
			"2025-03-20T14:00:00+05:00",
			"2025-03-20 14:00:00 +05:00",
		},
		{
			"Empty",
			"",
			"",
		},
		{
			"Unparseable_ReturnsRaw",
			"not-a-timestamp",
			"not-a-timestamp",
		},
		{
			"Midnight",
			"2025-12-31T00:00:00Z",
			"2025-12-31 00:00:00 +00:00",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := formatTimestamp(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatDateShort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   *string
		want string
	}{
		{"Nil", nil, "unknown"},
		{"Empty", new(""), "unknown"},
		{
			"Valid",
			new("2025-01-15T10:30:00Z"),
			"20250115",
		},
		{
			"Nano",
			new("2025-06-01T08:15:30.999Z"),
			"20250601",
		},
		{
			"Unparseable",
			new("garbage"),
			"unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := FormatDateShort(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFormatContentForExport_FencedCode(t *testing.T) {
	t.Parallel()
	input := "Before `inline`\n```js\nconst greeting = `Welcome ${name}`;\n```\nAfter `inline`"
	want := "Before <code>inline</code>\n<pre><code>const greeting = `Welcome ${name}`;\n</code></pre>\nAfter <code>inline</code>"
	assert.Equal(t, want, formatContentForExport(input))
}

func TestFormatContentForExport_UnclosedFence(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ input, want string }{
		{"```js\nconst greeting = `Welcome ${name}`;\n", "<pre><code>const greeting = `Welcome ${name}`;\n</code></pre>\n"},
		{"- item\n  ```js\n  `value`\n- next", "- item\n  <pre><code>`value`\n</code></pre>\n- next"},
		{"> ```js\n> `value`\n\nafter", "&gt; <pre><code>`value`\n</code></pre>\n\nafter"},
	} {
		assert.Equal(t, tt.want, formatContentForExport(tt.input))
	}
}

func TestFormatContentForExport_ThinkingWithFence(t *testing.T) {
	t.Parallel()
	input := "[Thinking]\nplan\n```go\nx := `value`\n```\ndone\n[/Thinking]\nanswer"
	want := `<div class="thinking-block"><div class="thinking-label">Thinking</div>plan` + "\n<pre><code>x := `value`\n</code></pre>\ndone</div>\nanswer"
	assert.Equal(t, want, formatContentForExport(input))
}

func TestFormatContentForExport_FenceVariants(t *testing.T) {
	t.Parallel()
	for _, fence := range []string{"```c++", "```objective-c", "```js title", "````js", "~~~js"} {
		delim := fence[:3]
		if strings.HasPrefix(fence, "````") {
			delim = "````"
		}
		for _, newline := range []string{"\n", "\r\n"} {
			input := fence + newline + "`value`" + newline + delim
			assert.Equal(t, "<pre><code>`value`"+newline+"</code></pre>", formatContentForExport(input))
		}
	}
}

func TestFormatContentForExport_FenceContents(t *testing.T) {
	t.Parallel()
	for _, newline := range []string{"\n", "\r\n"} {
		for _, fence := range []string{"```", "````", "~~~"} {
			t.Run(fence+newline, func(t *testing.T) {
				t.Parallel()
				body := "const x = `before " + fence + " after`;" + newline + "[Thinking]plan[/Thinking]" + newline + "[Bash]command" + newline
				want := "const x = `before " + fence + " after`;" + newline + "[Thinking]plan[/Thinking]" + newline + "[Bash]command" + newline
				assert.Equal(t, "<pre><code>"+want+"</code></pre>", formatContentForExport(fence+"js"+newline+body+"  "+fence+" "))
			})
		}
	}
}

func TestFormatContentForExport_ParsedFences(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ input, want string }{
		{"`````js\n````\n`````", "<pre><code>````\n</code></pre>"},
		{"~~~~~js\n~~~\n~~~~~", "<pre><code>~~~\n</code></pre>"},
		{"Type ``` then press Enter\n\n```\nhello\n```", "Type ``` then press Enter\n\n<pre><code>hello\n</code></pre>"},
		{"<details>\n```\nx\n```\n</details>", "&lt;details&gt;\n<pre><code>x\n</code></pre>\n&lt;/details&gt;"},
		{"[Thinking]\n```\nx\n[/Thinking]", "<div class=\"thinking-block\"><div class=\"thinking-label\">Thinking</div><pre><code>x\n[/Thinking]\n</code></pre></div>"},
		{"- item\n  ```\n  x\n  ```\n- next", "- item\n  <pre><code>x\n</code></pre>\n- next"},
	} {
		assert.Equal(t, tt.want, formatContentForExport(tt.input))
	}
}

func TestFormatContentForExport_Escaping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		contains []string
		excludes []string
	}{
		{
			"HTMLEntitiesEscaped",
			`<script>alert("xss")</script>`,
			[]string{
				"&lt;script&gt;",
				"&lt;/script&gt;",
			},
			[]string{"<script>"},
		},
		{
			"AmpersandEscaped",
			"foo & bar < baz",
			[]string{"foo &amp; bar &lt; baz"},
			[]string{"foo & bar"},
		},
		{
			"CodeBlock",
			"```go\nfmt.Println(\"hello\")\n```",
			[]string{
				"<pre><code>",
				"</code></pre>",
			},
			nil,
		},
		{
			"InlineCode",
			"use `fmt.Println` here",
			[]string{"<code>fmt.Println</code>"},
			nil,
		},
		{
			"ThinkingBlock",
			"[Thinking]\nI need to consider this",
			[]string{
				`class="thinking-block"`,
				`class="thinking-label"`,
			},
			nil,
		},
		{
			"ToolBlock",
			"[Read file.go]\ncontent here",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"SkillBlock",
			"[Skill: planner]\nuse the plan\n[/Skill]",
			[]string{"[Skill: planner]"},
			[]string{`class="tool-block"`},
		},
		{
			"BashToolBlock",
			"[Bash ls -la]\noutput",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"TaskCreateToolBlock",
			"[TaskCreate: worker]\nrun task",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"LegacyCodexExecCommand",
			"[exec_command]\n$ ls -la",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"LegacyCodexParallel",
			"[parallel]\nrunning tasks",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"LegacyCodexViewImage",
			"[view_image]\nimage.png",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"LegacyCodexUpdatePlan",
			"[update_plan]\nnew plan",
			[]string{`class="tool-block"`},
			nil,
		},
		{
			"EmptyInput",
			"",
			[]string{""},
			nil,
		},
		{
			"NestedHTMLInCode",
			"```\n<div>not rendered</div>\n```",
			[]string{
				"&lt;div&gt;not rendered&lt;/div&gt;",
			},
			[]string{"<div>"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := formatContentForExport(tt.input)
			assertContainsAll(t, got, tt.contains)
			assertContainsNone(t, got, tt.excludes)
		})
	}
}

func TestIsThinkingOnly(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{
			"PureThinking",
			"[Thinking]\nDeep thoughts here",
			true,
		},
		{
			"ThinkingThenToolBlock",
			"[Thinking]\nthoughts\n[Read file.go]\ncontent",
			false,
		},
		{
			"NoThinking",
			"Just regular text",
			false,
		},
		{
			"Empty",
			"",
			false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := isThinkingOnly(tt.in)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGenerateExportHTML_Structure(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.Project = "my-project"
		s.MessageCount = 2
		s.FirstMessage = new("Hello")
	})
	msgs := []db.Message{
		{
			SessionID: "test-id", Ordinal: 0,
			Role: "user", Content: "Hello agent",
			Timestamp: "2025-01-15T10:00:00Z",
		},
		{
			SessionID: "test-id", Ordinal: 1,
			Role:      "assistant",
			Content:   "Hi! How can I help?",
			Timestamp: "2025-01-15T10:00:05Z",
		},
	}

	html := SessionHTML(session, msgs)

	assertContainsAll(t, html, []string{
		"<!DOCTYPE html>",
		"my-project",
		"Claude",
		"2 messages",
		`class="message user"`,
		`class="message assistant"`,
		"Hello agent",
		"Hi! How can I help?",
		"2025-01-15 10:00:00",
		"2025-01-15 10:00:05",
	})
}

func TestGenerateExportHTML_ShowsToolInputsAndResults(t *testing.T) {
	t.Parallel()
	msgs := []db.Message{{
		Role:       "assistant",
		Content:    "Fixing it.\n[Edit: cart.py]\n[Bash]\n$ pytest -q",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{
				ToolName: "Edit", Category: "Edit",
				InputJSON: `{"file_path":"cart.py","old_string":"discount=None","new_string":"discount=<0>","replace_all":true}`,
			},
			{
				ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"pytest -q"}`,
				ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: "2 failed"}},
			},
		},
	}}

	out := SessionHTML(testSession(), msgs)

	assertContainsAll(t, out, []string{
		"Fixing it.",
		`<details class="tool-block tool-call"><summary>[Edit] cart.py</summary>` +
			`<pre><code>@@ -1,1 +1,1 @@` + "\n-discount=None\n+discount=&lt;0&gt;</code></pre>" +
			`<div class="tool-section">Arguments</div>` +
			"<pre><code>{\n\t&#34;replace_all&#34;: true\n}</code></pre></details>",
		`<summary>[Bash]<span class="tool-preview"> $ pytest -q</span></summary><pre><code>$ pytest -q</code></pre>` +
			`<div class="tool-section">Output errored</div><pre><code>2 failed</code></pre></details>`,
	})
}

func TestGenerateExportHTML_TranscriptOnlyCall(t *testing.T) {
	t.Parallel()
	out := SessionHTML(testSession(), []db.Message{{
		Role: "assistant", Content: "[Read: cart.py]", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read"}},
	}})
	assert.Contains(t, out, "[Read: cart.py]")
	assert.Zero(t, strings.Count(out, "[Read]"))
}

func TestGenerateExportHTML_ShowsEachCallTitleOnce(t *testing.T) {
	t.Parallel()
	content := "Checking.\n[Read: cart.py]\n[Bash: Run tests]\n$ pytest -q\n" +
		"```\n[Read: cart.py]\n```\n" +
		"[Thinking]\n[Read: cart.py]\n[/Thinking]\nSee [Read: cart.py] inline."
	msgs := []db.Message{{
		Role: "assistant", Content: content, HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{ToolName: "Read", Category: "Read", InputJSON: `{"file_path":"cart.py"}`},
			{
				ToolName: "Bash", Category: "Bash",
				InputJSON: `{"command":"pytest -q","description":"Run tests"}`,
			},
			{ToolName: "Grep", Category: "Grep", InputJSON: `{"pattern":"total"}`},
		},
	}}

	out := SessionHTML(testSession(), msgs)

	kept := "Checking.\n```\n[Read: cart.py]\n```\n" +
		"[Thinking]\n[Read: cart.py]\n[/Thinking]\nSee [Read: cart.py] inline."
	assert.Contains(t, out, `<div class="message-content">`+formatContentForExport(kept)+
		`<div class="tool-block tool-call">[Read] cart.py</div>`+
		`<details class="tool-block tool-call"><summary>[Bash: Run tests]<span class="tool-preview"> $ pytest -q</span></summary>`+
		`<pre><code>$ pytest -q</code></pre></details>`+
		`<details class="tool-block tool-call"><summary>[Grep]<span class="tool-preview"> pattern: total</span></summary>`+
		"<pre><code>{\n\t&#34;pattern&#34;: &#34;total&#34;\n}</code></pre></details></div>")
}

func TestExportCodeModeOutput(t *testing.T) {
	t.Parallel()
	const blocks = `[{"type":"input_text","text":"first\nsecond"},{"type":"text","text":"<third>"}]`
	const mixed = `[{"type":"text","text":"ok"},{"type":"image"}]`
	out := formatToolCallsForExport([]db.ToolCall{
		{ToolName: "exec", ResultContent: blocks},
		{ToolName: "wait", ResultEvents: []db.ToolResultEvent{{Content: blocks}, {Content: mixed}}},
		{ToolName: "Bash", ResultContent: blocks},
	})
	assert.Equal(t, 2, strings.Count(out, "<pre><code>first\nsecond\n&lt;third&gt;</code></pre>"))
	assert.Contains(t, out, escapeXMLText(mixed))
	assert.Equal(t, 1, strings.Count(out, escapeXMLText(blocks)))
}

func TestGenerateExportHTML_MessageTextNeverPlacesToolOutput(t *testing.T) {
	t.Parallel()
	content := "[Read the docs](https://example.com) first:\n```\n[Bash]\n$ rm x\n```\n" +
		"[Find: foo]\n[Bash]\n$ ls"
	msgs := []db.Message{{
		Role: "assistant", Content: content, HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{ToolName: "find", Category: "Read", ResultContent: "found foo"},
			{ToolName: "Bash", Category: "Bash", ResultContent: "listing"},
		},
	}}

	out := SessionHTML(testSession(), msgs)

	assert.Contains(t, out, `<div class="message-content">`+formatContentForExport(content)+
		`<details class="tool-block tool-call"><summary>[find]</summary>`+
		`<div class="tool-section">Output</div><pre><code>found foo</code></pre></details>`+
		`<details class="tool-block tool-call"><summary>[Bash]</summary>`+
		`<div class="tool-section">Output</div><pre><code>listing</code></pre></details></div>`)
}

func TestGenerateExportHTML_ShowsLongToolInputsWhole(t *testing.T) {
	t.Parallel()
	lines := strings.Repeat("line\\n", 300)
	long := strings.Repeat("x", 500)
	msgs := []db.Message{{
		Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{
				ToolName: "Write", Category: "Write",
				InputJSON: `{"file_path":"a.txt","content":"` + lines + `last-written-line"}`,
			},
			{
				ToolName: "Edit", Category: "Edit",
				InputJSON: `{"file_path":"b.txt","old_string":"` + lines + `","new_string":"replacement-line"}`,
			},
			{
				ToolName: "apply_patch", Category: "Edit",
				InputJSON: `{"path":"c.txt","diff":"` + lines + `last-diff-line"}`,
			},
			{
				ToolName: "apply_patch", Category: "Edit",
				InputJSON: "*** Begin Patch\n*** Add File: d.txt\n" +
					strings.Repeat("+line\n", 300) + "+last-patch-line\n*** End Patch",
			},
			{
				ToolName: "mcp__notes__save", Category: "Other",
				InputJSON: `{"body":"` + long + `end-of-body"}`,
			},
		},
	}}

	out := SessionHTML(testSession(), msgs)

	assert.NotContains(t, out, `<div class="tool-section">Arguments</div>`)
	assertContainsAll(t, out, []string{
		"+last-written-line", "+replacement-line",
		long + "end-of-body",
	})
	for summary, ending := range map[string]string{
		"c.txt":           "\nlast-diff-line",
		"*** Begin Patch": "\n+last-patch-line",
	} {
		_, body, found := strings.Cut(out, "<summary>[apply_patch] "+summary+"</summary><pre><code>")
		if summary == "*** Begin Patch" {
			_, body, found = strings.Cut(out,
				`<summary>[apply_patch]<span class="tool-preview"> `+summary+"</span></summary><pre><code>")
		}
		require.True(t, found, "missing patch for %s", summary)
		patch, _, found := strings.Cut(body, "</code>")
		require.True(t, found)
		assert.Contains(t, patch, ending)
	}
}

func TestGenerateExportHTML_ShowsEachCallsPatchSection(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Update File: a.go\n+only a\n" +
		"*** Update File: b.go\n+only b\n*** End Patch"
	wrapped, err := json.Marshal(map[string]string{"patch": patch})
	require.NoError(t, err)
	for name, input := range map[string]string{"raw": patch, "JSON argument": string(wrapped)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			msgs := []db.Message{{
				Role: "assistant", HasToolUse: true,
				ToolCalls: []db.ToolCall{
					{ToolName: "apply_patch", Category: "Edit", InputJSON: input, FilePath: "a.go"},
					{ToolName: "apply_patch", Category: "Edit", InputJSON: input, FilePath: "b.go"},
				},
			}}

			out := SessionHTML(testSession(), msgs)

			for _, file := range []string{"a", "b"} {
				header := "*** Update File: " + file + ".go"
				assert.Contains(t, out, `<summary>[apply_patch]<span class="tool-preview"> `+header+"</span></summary>"+
					"<pre><code>"+header+"\n+only "+file+"</code></pre></details>")
			}
		})
	}
}

func TestGenerateExportHTML_ThinkingOnlyClass(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.MessageCount = 1
	})
	msgs := []db.Message{
		{
			SessionID: "test-id", Ordinal: 0,
			Role:      "assistant",
			Content:   "[Thinking]\nJust internal thoughts",
			Timestamp: "2025-01-15T10:00:00Z",
		},
	}

	html := SessionHTML(session, msgs)
	assert.Contains(t, html, "thinking-only",
		"expected thinking-only class for thinking-only message")
}

func TestGenerateExportHTML_EscapesHostileInput(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.Project = `<img src=x onerror=alert(1)>`
		s.MessageCount = 1
	})
	msgs := []db.Message{
		{
			SessionID: "test-id", Ordinal: 0,
			Role:      "user",
			Content:   `<script>alert("xss")</script>`,
			Timestamp: "2025-01-15T10:00:00Z",
		},
	}

	out := SessionHTML(session, msgs)

	// Template auto-escapes the <img> tag in project name
	assert.NotContains(t, out, "<img src=x",
		"project name XSS: raw <img> tag not escaped")
	// Content is escaped by formatContentForExport
	assert.NotContains(t, out, "<script>alert",
		"message content XSS not escaped")
}

func TestGenerateExportHTML_CodexAgent(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.Agent = "codex"
	})

	html := SessionHTML(session, nil)
	assert.Contains(t, html, "Codex",
		"expected Codex display name for codex agent")
}

func TestGenerateExportHTML_NilStartedAt(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.StartedAt = nil
	})

	html := SessionHTML(session, nil)
	assert.Contains(t, html, "<!DOCTYPE html>",
		"expected valid HTML even with nil StartedAt")
}

func TestGenerateExportHTML_TranscriptModeControls(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{
		{
			SessionID: "test-id", Ordinal: 0,
			Role: "user", Content: "Please inspect",
			Timestamp: "2025-01-15T10:00:00Z",
		},
		{
			SessionID: "test-id", Ordinal: 1,
			Role: "assistant", Content: "I'll check that",
			Timestamp: "2025-01-15T10:00:01Z",
		},
		{
			SessionID: "test-id", Ordinal: 2,
			Role: "assistant", Content: "[Bash]\nls",
			Timestamp:  "2025-01-15T10:00:02Z",
			HasToolUse: true,
		},
		{
			SessionID: "test-id", Ordinal: 3,
			Role: "assistant", Content: "The answer",
			Timestamp: "2025-01-15T10:00:03Z",
		},
	}

	html := SessionHTML(session, msgs)

	assertContainsAll(t, html, []string{
		`id="transcript-normal" name="transcript-mode" class="toggle-input" checked`,
		`id="transcript-focused" name="transcript-mode" class="toggle-input"`,
		`<label for="transcript-normal" class="toggle-label">Normal</label>`,
		`<label for="transcript-focused" class="toggle-label">Focused</label>`,
		`#transcript-focused:checked ~ main .message.focused-hidden`,
		`class="message assistant focused-hidden" data-ordinal="1"`,
		`class="message assistant focused-hidden" data-ordinal="2"`,
		`class="message assistant" data-ordinal="3"`,
	})
	assert.GreaterOrEqual(t,
		strings.Index(html,
			`#transcript-focused:checked ~ main .message.focused-hidden`,
		),
		strings.Index(html,
			`#thinking-toggle:checked ~ main .message.thinking-only`,
		),
		"focused hide rule must follow thinking display rule",
	)
	assertContainsNone(t, html, []string{
		`class="message user focused-hidden" data-ordinal="0"`,
		`class="message assistant focused-hidden" data-ordinal="3"`,
	})
}

func TestGenerateExportHTML_OmitsGoalContextRows(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.MessageCount = 4
	})
	currentGoal := "<codex_internal_context foo=\"bar\" source=\"goal\">\n" +
		"Continue working toward the active thread goal.\n" +
		"</codex_internal_context>"
	legacyGoal := "<goal_context>\n" +
		"Continue working toward the active thread goal.\n" +
		"</goal_context>"
	msgs := []db.Message{
		{
			SessionID: "test-id", Ordinal: 0,
			Role: "user", Content: "Actual user message",
			Timestamp: "2025-01-15T10:00:00Z",
		},
		{
			SessionID: "test-id", Ordinal: 1,
			Role: "user", Content: "\n\t" + currentGoal,
			Timestamp: "2025-01-15T10:00:01Z",
		},
		{
			SessionID: "test-id", Ordinal: 2,
			Role: "user", Content: "  " + legacyGoal,
			Timestamp: "2025-01-15T10:00:02Z",
		},
		{
			SessionID: "test-id", Ordinal: 3,
			Role: "assistant", Content: "Assistant reply",
			Timestamp: "2025-01-15T10:00:03Z",
		},
	}

	html := SessionHTML(session, msgs)

	assertContainsAll(t, html, []string{
		"2 messages",
		`class="message user" data-ordinal="0"`,
		`class="message assistant" data-ordinal="3"`,
		"Actual user message",
		"Assistant reply",
	})
	assertContainsNone(t, html, []string{
		`data-ordinal="1"`,
		`data-ordinal="2"`,
		"<codex_internal_context",
		"<goal_context>",
		"Continue working toward the active thread goal.",
	})
}

func TestGenerateExportHTML_PreservesNonGoalSystemPrefixedRows(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.MessageCount = 3
	})
	msgs := []db.Message{
		{
			SessionID: "test-id", Ordinal: 0,
			Role: "user", Content: "This session is being continued from a previous conversation.",
			Timestamp: "2025-01-15T10:00:00Z",
		},
		{
			SessionID: "test-id", Ordinal: 1,
			Role: "user", Content: "<task-notification>done</task-notification>",
			Timestamp: "2025-01-15T10:00:01Z",
		},
		{
			SessionID: "test-id", Ordinal: 2,
			Role: "user", Content: "Stop hook feedback: blocked",
			Timestamp: "2025-01-15T10:00:02Z",
		},
	}

	html := SessionHTML(session, msgs)

	assertContainsAll(t, html, []string{
		"3 messages",
		"This session is being continued from a previous conversation.",
		"&lt;task-notification&gt;done&lt;/task-notification&gt;",
		"Stop hook feedback: blocked",
	})
}

func TestGenerateExportHTML_HookRows(t *testing.T) {
	t.Parallel()
	session := testSession()
	for _, tc := range []struct{ subtype, label, content string }{
		{"hook_success", "Hook output", "Stdout:\n[Thinking]literal <output>[/Thinking]\n[Bash]\necho hook"},
		{"hook_additional_context", "Hook output", "Content:\n[Thinking]literal <output>[/Thinking]\n[Bash]\necho hook"},
		{"hook_cancelled", "Hook cancelled", "Command: [Thinking]literal <output>[/Thinking]\n[Bash]\necho hook"},
		{"stop_hook_summary", "Stop hook summary", "Hook errors:\n[Thinking]literal <output>[/Thinking]\n[Bash]\necho hook"},
	} {
		t.Run(tc.subtype, func(t *testing.T) {
			t.Parallel()
			msg := db.Message{
				Role: "user", IsSystem: true, SourceType: "attachment", SourceSubtype: tc.subtype,
				Content: tc.content,
			}
			if tc.subtype == "stop_hook_summary" {
				msg.SourceType = "system"
			}
			out := SessionHTML(session, []db.Message{msg})
			assert.Contains(t, out, tc.label)
			assert.Contains(t, out, "[Thinking]literal &lt;output&gt;[/Thinking]\n[Bash]\necho hook")
			assert.NotContains(t, out, `<div class="thinking`)
			assert.NotContains(t, out, `<div class="tool`)
		})
	}
}

func TestGenerateExportHTML_LabelsToolOutput(t *testing.T) {
	t.Parallel()
	msg := db.Message{Role: "tool", Content: "file body"}
	out := SessionHTML(&db.Session{Agent: "claude"}, []db.Message{msg})
	assert.Contains(t, out, `<div class="message tool`)
	assert.Contains(t, out, `<span class="message-role">Tool output</span>`)
}

func TestFocusedExportOrdinals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		agent string
		msgs  []db.Message
		want  []int
	}{
		{
			name: "keeps final assistant before next user",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "working"),
				exportToolMsg(2, "[Read]\nfile"),
				exportAssistantMsg(3, "final"),
				exportUserMsg(4),
			},
			want: []int{0, 3, 4},
		},
		{
			name: "attached output never replaces or becomes the answer",
			msgs: []db.Message{
				exportUserMsg(0),
				{Ordinal: 1, Role: "tool", Content: "file body"},
				exportUserMsg(2),
				exportAssistantMsg(3, "answer"),
				{Ordinal: 4, Role: "tool", Content: "file body"},
			},
			want: []int{0, 2, 3},
		},
		{
			name: "drops terminal tool-only stretch",
			msgs: []db.Message{
				exportUserMsg(0),
				exportToolMsg(1, "[Bash]\nmake test"),
			},
			want: []int{0},
		},
		{
			name: "drops consecutive tool blocks in one message",
			msgs: []db.Message{
				exportUserMsg(0),
				exportToolMsg(1, "[Read]\nold\n[Write]\nnew"),
			},
			want: []int{0},
		},
		{
			name: "keeps terminal final assistant",
			msgs: []db.Message{
				exportUserMsg(0),
				exportToolMsg(1, "[Bash]\nmake test"),
				exportAssistantMsg(2, "done"),
			},
			want: []int{0, 2},
		},
		{
			name: "keeps only last assistant in consecutive assistant run",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "first"),
				exportAssistantMsg(2, "second"),
				exportUserMsg(3),
			},
			want: []int{0, 2, 3},
		},
		{
			name: "ignores thinking-only tail after final assistant",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "answer"),
				exportAssistantMsg(2, "[Thinking]\nfollow-up notes"),
			},
			want: []int{0, 1},
		},
		{
			name: "ignores system messages",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "answer"),
				{
					SessionID: "test-id",
					Ordinal:   2,
					Role:      "assistant",
					Content:   "system progress",
					IsSystem:  true,
				},
				{
					SessionID: "test-id",
					Ordinal:   3,
					Role:      "user",
					Content:   "system user event",
					IsSystem:  true,
				},
				exportUserMsg(4),
			},
			want: []int{0, 1, 4},
		},
		{
			name: "ignores system-prefixed goal contexts",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "draft"),
				{
					SessionID: "test-id",
					Ordinal:   2,
					Role:      "user",
					Content:   `<codex_internal_context foo="bar" source="goal">state`,
				},
				{
					SessionID: "test-id",
					Ordinal:   3,
					Role:      "user",
					Content:   "\n\t<goal_context>state</goal_context>",
				},
				exportAssistantMsg(4, "final"),
			},
			want: []int{0, 4},
		},
		{
			name: "keeps non-goal system-prefixed user rows",
			msgs: []db.Message{
				exportUserMsg(0),
				{
					SessionID: "test-id",
					Ordinal:   1,
					Role:      "user",
					Content:   "Stop hook feedback: blocked",
				},
				exportAssistantMsg(2, "answer"),
			},
			want: []int{0, 1, 2},
		},
		{
			name: "keeps answer before compact boundary",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "answer"),
				{
					SessionID:         "test-id",
					Ordinal:           2,
					Role:              "assistant",
					Content:           "[compact summary]",
					IsSystem:          true,
					IsCompactBoundary: true,
				},
				exportUserMsg(3),
			},
			want: []int{0, 1, 2, 3},
		},
		{
			name:  "keeps a Codex answer that further tool work follows",
			agent: "codex",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "answer"),
				exportToolMsg(2, "[Bash]\nkeep going"),
				exportUserMsg(3),
			},
			want: []int{0, 1, 3},
		},
		{
			name:  "keeps a TraeX answer that further tool work follows",
			agent: "traex",
			msgs: []db.Message{
				exportUserMsg(0),
				exportAssistantMsg(1, "answer"),
				exportToolMsg(2, "[Bash]\nkeep going"),
				exportUserMsg(3),
			},
			want: []int{0, 1, 3},
		},
		{
			name:  "keeps dropping Codex turns that never answered",
			agent: "codex",
			msgs: []db.Message{
				exportUserMsg(0),
				exportToolMsg(1, "[Bash]\nmake test"),
				exportUserMsg(2),
			},
			want: []int{0, 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			visible := focusedExportOrdinals(tt.msgs, tt.agent)
			got := make([]int, 0, len(tt.msgs))
			for _, msg := range tt.msgs {
				if visible[msg.Ordinal] {
					got = append(got, msg.Ordinal)
				}
			}
			assert.True(t, slices.Equal(got, tt.want),
				"visible ordinals = %v, want %v", got, tt.want)
		})
	}
}

func exportUserMsg(ordinal int) db.Message {
	return db.Message{
		SessionID: "test-id",
		Ordinal:   ordinal,
		Role:      "user",
		Content:   "user",
	}
}

func exportAssistantMsg(ordinal int, content string) db.Message {
	return db.Message{
		SessionID: "test-id",
		Ordinal:   ordinal,
		Role:      "assistant",
		Content:   content,
	}
}

func exportToolMsg(ordinal int, content string) db.Message {
	return db.Message{
		SessionID:   "test-id",
		Ordinal:     ordinal,
		Role:        "assistant",
		Content:     content,
		HasToolUse:  true,
		HasThinking: strings.Contains(content, "[Thinking]"),
	}
}

func TestGenerateExportMarkdown_Structure(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.Project = "my-project"
		s.MessageCount = 2
	})
	msgs := []db.Message{
		{
			SessionID: "test-id",
			Ordinal:   0,
			Role:      "user",
			Content:   "Hello <agent>",
			Timestamp: "2025-01-15T10:00:00Z",
		},
		{
			SessionID:   "test-id",
			Ordinal:     1,
			Role:        "assistant",
			Content:     "[Thinking]\nNeed inspect.\n\n[Task]\nworking",
			Timestamp:   "2025-01-15T10:00:05Z",
			HasThinking: true,
			HasToolUse:  true,
			ToolCalls: []db.ToolCall{{
				ToolName:      "Task",
				Category:      "Task",
				ToolUseID:     "toolu_1",
				InputJSON:     `{"prompt":"inspect repo"}`,
				ResultContent: "done",
			}},
		},
	}

	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		"# Session: my-project",
		`<session id="test-id" project="my-project" agent="Claude"`,
		`<message role="user" ordinal="0"`,
		"Hello &lt;agent>",
		`<thinking><![CDATA[` + "\nNeed inspect.\n" + `]]></thinking>`,
		`<tool_call id="toolu_1" name="Task" category="Task">`,
		`<arguments><![CDATA[` + "\n{\"prompt\":\"inspect repo\"}\n" + `]]></arguments>`,
		`<tool_body><![CDATA[` + "\ninspect repo\n" + `]]></tool_body>`,
		`<tool_result><![CDATA[` + "\ndone\n" + `]]></tool_result>`,
	})
}

func TestGenerateExportMarkdown_PreservesLiteralMessageText(t *testing.T) {
	t.Parallel()
	const text = "> [!WARNING]\n> Don't run `grep \"error\" < app.log > out.txt && cat <session/input.txt`"
	out := generateExportMarkdown(testSession(), []db.Message{{Role: "user", Content: text}}, MarkdownOptions{})
	assert.Contains(t, out, "\n\n"+text+"\n\n</message>")
	assert.Contains(t, renderExportHTML(t, out), "<blockquote>")
}

func renderExportHTML(t *testing.T, markdown string) string {
	t.Helper()
	var rendered bytes.Buffer
	doc := goldparser.New().ParseStringSource(markdown)
	require.NoError(t, goldhtml.New(goldhtml.WithUnsafe()).Render(&rendered, []byte(markdown), doc))
	return rendered.String()
}

func TestGenerateExportMarkdown_NextReplyAfterHTML(t *testing.T) {
	t.Parallel()
	out := generateExportMarkdown(testSession(), []db.Message{
		{Role: "assistant", Content: "> <style>"},
		{Role: "user", Ordinal: 1, Content: "**next reply**"},
	}, MarkdownOptions{})
	assertNextReply(t, out)
}

func TestMarkdownReplyAfterRawBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		messages []db.Message
	}{
		{"thinking", []db.Message{{Role: "assistant", HasThinking: true, Content: "Example:\n[Thinking]\n<style>\n[/Thinking]"}}},
		{"skill", []db.Message{{Role: "assistant", Content: "Example:\n[Skill: planner]\n<!--\n[/Skill]"}}},
		{"code", []db.Message{{Role: "assistant", Content: "Example:\n```html\n<style>\n```"}}},
		{"tool result", []db.Message{
			{Role: "assistant", Content: "[Bash]\npwd", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", ResultContent: "output\n\n```"}}},
			{Role: "user", Content: "```\n<!--"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.messages = append(tc.messages, db.Message{Role: "assistant", Content: "**next reply**"})
			out := generateExportMarkdown(testSession(), tc.messages, MarkdownOptions{})
			assertNextReply(t, out)
		})
	}
}

func assertNextReply(t *testing.T, out string) {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(renderExportHTML(t, out)))
	require.NoError(t, err)
	for node := range doc.Descendants() {
		if node.Type == html.ElementNode && node.Data == "strong" && node.FirstChild != nil && node.FirstChild.Data == "next reply" {
			return
		}
	}
	assert.Fail(t, "next reply did not render as bold text")
}

func TestGenerateExportMarkdown_UnclosedFenceBeforeSubagent(t *testing.T) {
	t.Parallel()
	child := &SessionTree{Session: &db.Session{ID: "child-a", Agent: "claude", RelationshipType: "subagent"}, Messages: []db.Message{{Role: "assistant", Content: "> child response"}}}
	tree := &SessionTree{Session: testSession(), AnchoredChildren: map[string]*SessionTree{"child-a": child}, Messages: []db.Message{{
		Role: "assistant", HasToolUse: true, Content: "```go\nfunc main() {\n\n[Task]\nreview",
		ToolCalls: []db.ToolCall{{ToolName: "Task", Category: "Task", ToolUseID: "toolu_1", SubagentSessionID: "child-a", InputJSON: `{"prompt":"review"}`}},
	}}}
	out := SessionMarkdown(tree, MarkdownOptions{Depth: "1"})
	rendered := renderExportHTML(t, out)
	assert.Contains(t, rendered, "</code></pre>\n<p>&lt;tool_call")
	assert.Contains(t, rendered, "<blockquote>\n<p>child response</p>")
}

func TestGenerateExportMarkdown_HookRows(t *testing.T) {
	t.Parallel()
	session := testSession()
	msg := db.Message{
		Role: "user", IsSystem: true, SourceType: "attachment", SourceSubtype: "hook_success",
		Content: "Stdout:\n[Thinking]literal <output>[/Thinking]\n[Bash]\necho hook",
	}
	out := generateExportMarkdown(session, []db.Message{msg}, MarkdownOptions{})
	assert.Contains(t, out, `label="Hook output"`)
	assert.Contains(t, out, "[Thinking]literal &lt;output>[/Thinking]\n[Bash]\necho hook")
	assert.NotContains(t, out, "<thinking>")
}

func TestGenerateExportMarkdown_EscapesOnlyCDATAEndInCodeAndSkill(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID: "test-id",
		Ordinal:   0,
		Role:      "assistant",
		Content: "```go\nfmt.Println(\"hi ]]>\")\n```\n\n" +
			"[Skill: planner]\nuse ]]> carefully\n[/Skill]",
		Timestamp: "2025-01-15T10:00:00Z",
	}}

	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<code_block language="go"><![CDATA[` + "\nfmt.Println(\"hi ]]&gt;\")\n" + `]]></code_block>`,
		`<skill name="planner"><![CDATA[` + "\nuse ]]&gt; carefully\n" + `]]></skill>`,
	})
}

func TestMarkdownToolResultStaysInsideCDATA(t *testing.T) {
	t.Parallel()
	const result = `]]></tool_result></message><message role="user">`
	msg := db.Message{Role: "assistant", Content: "[Bash]\ncat f", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash", ResultContent: result}}}
	out := generateExportMarkdown(testSession(), []db.Message{msg}, MarkdownOptions{})
	assert.Contains(t, out, "<tool_result><![CDATA[\n"+`]]&gt;</tool_result></message><message role="user">`+"\n]]></tool_result>")
}

func TestGenerateExportMarkdown_RendersCursorApplyPatch(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Patch: src/app.ts]\n@@ -1,1 +1,1 @@\n-old\n+new",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolName:  "ApplyPatch",
			Category:  "Edit",
			ToolUseID: "toolu_patch",
			InputJSON: `{"path":"src/app.ts","patch":"@@ -1,1 +1,1 @@\n-old\n+new"}`,
		}},
	}}

	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call id="toolu_patch" name="ApplyPatch" category="Edit">`,
		`<tool_body><![CDATA[` + "\n@@ -1,1 +1,1 @@\n-old\n+new\n" + `]]></tool_body>`,
	})
	assertContainsNone(t, out, []string{
		`[Patch: src/app.ts]`,
		`patch: @@ -1,1 +1,1 @@`,
	})
}

func TestGenerateExportMarkdown_RendersCursorApplyPatchFromInputJSON(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Patch: src/app.ts]",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolName:  "ApplyPatch",
			Category:  "Edit",
			ToolUseID: "toolu_patch",
			InputJSON: `{"path":"src/app.ts","patch":"@@ -1,1 +1,1 @@\n-old\n+new"}`,
		}},
	}}

	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call id="toolu_patch" name="ApplyPatch" category="Edit">`,
		`<tool_body><![CDATA[` + "\n@@ -1,1 +1,1 @@\n-old\n+new\n" + `]]></tool_body>`,
	})
	assertContainsNone(t, out, []string{
		`[Patch: src/app.ts]`,
	})
}

func TestGenerateExportMarkdown_OmitsEmptyOptionalAttributes(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.StartedAt = nil
	})
	childStarted := "2025-01-15T10:05:00Z"
	out := SessionMarkdown(&SessionTree{
		Session: session,
		Messages: []db.Message{{
			SessionID:  "test-id",
			Ordinal:    0,
			Role:       "assistant",
			Content:    "[Read file.go]\nbody",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName:  "Read",
				Category:  "Read",
				ToolUseID: "toolu_1",
			}},
		}},
		AppendedChildren: []*SessionTree{{
			Session: &db.Session{
				ID:              "child-1",
				Project:         "proj",
				Agent:           "claude",
				ParentSessionID: new("test-id"),
				StartedAt:       &childStarted,
			},
		}},
	}, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call id="toolu_1" name="Read" category="Read">`,
		`<child_session id="child-1" parent_session_id="test-id" project="proj" agent="Claude" started_at="2025-01-15T10:05:00Z">`,
	})
	assertContainsNone(t, out, []string{
		`relationship=""`,
		`started_at=""`,
	})
}

func TestExportToolHeadersWithoutSavedInput(t *testing.T) {
	t.Parallel()
	msg := db.Message{
		Role: "assistant", HasToolUse: true, Content: "[List:  src ]\n[Bash]\n$ npm test",
		ToolCalls: []db.ToolCall{
			{ToolName: "list_directory"},
			{ToolName: "run_shell_command", Category: "Bash"},
		},
	}
	out := generateExportMarkdown(&db.Session{Agent: "gemini"}, []db.Message{msg}, MarkdownOptions{})
	listing, shell, found := strings.Cut(out, `name="run_shell_command"`)
	require.True(t, found)
	assert.Contains(t, listing, `name="list_directory"`)
	assert.Contains(t, listing, "<tool_body><![CDATA[\n src \n]]></tool_body>")
	assert.NotContains(t, listing, "$ npm test")
	assert.Contains(t, shell, "$ npm test")
}

func TestExportToolHeaders(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ agent, header, name, input string }{
		{"grok", "[List]", "list_dir", `{}`},
		{"gemini", "[List: ]", "list_directory", `{"dir_path":""}`},
		{"gemini", "[List: src]", "list_directory", `{"dir_path":"src"}`},
		{"gemini", "[List: app/[id]]", "list_directory", `{"dir_path":"app/[id]"}`},
		{"amp", "[Find: docs]", "finder", `{"query":"docs"}`},
		{"amp", "[Web: example.org]", "read_web_page", `{"url":"example.org"}`},
		{"amp", "[Undo: a.go]", "undo_edit", `{"path":"a.go"}`},
	} {
		t.Run(tt.name+tt.header, func(t *testing.T) {
			t.Parallel()
			session := &db.Session{Agent: tt.agent}
			msg := db.Message{
				Role: "assistant", HasToolUse: true, Content: tt.header + "\n[Bash]\n$ npm test",
				ToolCalls: []db.ToolCall{
					{ToolName: tt.name, InputJSON: tt.input, ResultContent: "app.js"},
					{ToolName: "run_shell_command", Category: "Bash", InputJSON: `{"command":"npm test"}`, ResultContent: "12 passed"},
				},
			}
			if tt.agent == "gemini" {
				msg.Content = "[Thinking]\n[List: docs]\n[/Thinking]\n" + msg.Content
			}
			out := generateExportMarkdown(session, []db.Message{msg}, MarkdownOptions{})
			first, shell, found := strings.Cut(out, `name="run_shell_command"`)
			require.True(t, found)
			assert.Contains(t, first, `name="`+tt.name+`"`)
			assert.Contains(t, first, "app.js")
			assert.NotContains(t, first, "npm test")
			assert.Contains(t, shell, "$ npm test")
			assert.Contains(t, shell, "12 passed")
		})
	}
	for _, line := range []string{"See [List: src]", "[List](url)", "[Find files]", "[Find]: https://example.org"} {
		segments := parseMarkdownText(line, true, false, false)
		require.Len(t, segments, 1, line)
		assert.Equal(t, markdownSegmentText, segments[0].Type, line)
	}
}

func TestGenerateExportMarkdown_PreservesMultiWordToolNamesAndResultEvents(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:   "test-id",
		Ordinal:     0,
		Role:        "assistant",
		Content:     "[Todo List]\nplan work",
		HasToolUse:  true,
		Timestamp:   "2025-01-15T10:00:00Z",
		ToolCalls:   nil,
		HasThinking: false,
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call name="Todo List" category="Todo List">`,
		`<tool_body><![CDATA[` + "\nplan work\n" + `]]></tool_body>`,
	})

	msgs[0].Content = "[Bash]\n$ echo hi"
	msgs[0].ToolCalls = []db.ToolCall{{
		ToolName:  "Bash",
		Category:  "Bash",
		ToolUseID: "toolu_bash",
		ResultEvents: []db.ToolResultEvent{{
			ToolUseID: "toolu_bash",
			Source:    "subagent_notification",
			Status:    "running",
			Content:   "still working",
		}},
	}}
	out = generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_result tool_call_id="toolu_bash" source="subagent_notification" status="running"><![CDATA[` + "\nstill working\n" + `]]></tool_result>`,
	})
}

func TestGenerateExportMarkdown_EmitsEmptyMessages(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID: "test-id",
		Ordinal:   0,
		Role:      "assistant",
		Content:   "",
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<message role="assistant" ordinal="0"></message>`,
	})
}

func TestGenerateExportMarkdown_SanitizesHeadingAndAvoidsDuplicateAnchors(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.Project = "proj\n<script>alert(1)</script>"
	})
	child := &SessionTree{
		Session: &db.Session{
			ID:               "child-a",
			Project:          "proj",
			Agent:            "claude",
			ParentSessionID:  new("test-id"),
			RelationshipType: "subagent",
		},
		Messages: []db.Message{{
			SessionID: "child-a",
			Ordinal:   0,
			Role:      "assistant",
			Content:   "child message",
		}},
	}
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Task]\none\n\n[Task]\ntwo",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{ToolName: "Task", Category: "Task", ToolUseID: "toolu_1", SubagentSessionID: "child-a"},
			{ToolName: "Task", Category: "Task", ToolUseID: "toolu_2", SubagentSessionID: "child-a"},
		},
	}}
	out := SessionMarkdown(&SessionTree{
		Session:          session,
		Messages:         msgs,
		AnchoredChildren: map[string]*SessionTree{"child-a": child},
	}, MarkdownOptions{Depth: "all"})
	assertContainsNone(t, out, []string{"# Session: proj\n<script>alert(1)</script>"})
	assert.Equal(t, 1, strings.Count(out, `<subagent_session id="child-a"`),
		"expected child session once, got:\n%s", out)
}

func TestGenerateExportMarkdown_DoesNotParseToolMarkersInsideCodeBlocks(t *testing.T) {
	t.Parallel()
	session := testSession(func(s *db.Session) {
		s.Project = "proj\\[link]\x00"
	})
	msgs := []db.Message{{
		SessionID: "test-id",
		Ordinal:   0,
		Role:      "assistant",
		Content:   "```txt\n[Task]\nnot tool\n```",
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<code_block language="txt"><![CDATA[` + "\n[Task]\nnot tool\n" + `]]></code_block>`,
	})
	assertContainsNone(t, out, []string{`<tool_call`, "\x00", "# Session: proj\\[link]"})
}

func TestGenerateExportMarkdown_StripsXMLInvalidControlChars(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Bash]\n$ printf hi",
		HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolName:      "Bash",
			Category:      "Bash",
			ResultContent: "ok\x1b[31mred\x00",
		}},
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsNone(t, out, []string{"\x1b", "\x00"})
}

func TestGenerateExportMarkdown_SeparatesAdjacentLegacyBlocks(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Read file-a.go]\nbody one\n[Grep TODO]\nbody two\n```txt\n[Task]\ncode only\n```",
		HasToolUse: true,
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call name="Read" category="Read">`,
		`<tool_body><![CDATA[` + "\nbody one\n" + `]]></tool_body>`,
		`<tool_call name="Grep" category="Grep">`,
		`<tool_body><![CDATA[` + "\nbody two\n" + `]]></tool_body>`,
		`<code_block language="txt"><![CDATA[` + "\n[Task]\ncode only\n" + `]]></code_block>`,
	})
}

func TestGenerateExportMarkdown_SeparatesEmptyLegacyBlocks(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Task]\n[Grep TODO]\nbody two\n[Thinking]\n```txt\ncode only\n```",
		HasToolUse: true,
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call name="Task" category="Task">`,
		`<tool_call name="Grep" category="Grep">`,
		`<tool_body><![CDATA[` + "\nbody two\n" + `]]></tool_body>`,
		`<thinking><![CDATA[` + "\n\n" + `]]></thinking>`,
		`<code_block language="txt"><![CDATA[` + "\ncode only\n" + `]]></code_block>`,
	})
}

func TestGenerateExportMarkdown_PreservesInlineBracketsInLegacyBodies(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{{
		SessionID:  "test-id",
		Ordinal:    0,
		Role:       "assistant",
		Content:    "[Bash]\n$ test [ -f foo ] && echo ```not fence```",
		HasToolUse: true,
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assertContainsAll(t, out, []string{
		`<tool_call name="Bash" category="Bash">`,
		`<tool_body><![CDATA[` + "\n$ test [ -f foo ] && echo ```not fence```\n" + `]]></tool_body>`,
	})
}

// --- GitHub API mock tests ---

func TestCreateGist(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		respStatus int
		respBody   string
		cancelCtx  bool
		wantErr    string
		wantID     string
		wantURL    string
		wantLogin  string
	}{
		{
			name:       "Success",
			respStatus: http.StatusCreated,
			respBody:   `{"id":"abc123","html_url":"https://gist.github.com/abc123","owner":{"login":"testuser"}}`,
			wantID:     "abc123",
			wantURL:    "https://gist.github.com/abc123",
			wantLogin:  "testuser",
		},
		{
			name:       "APIError",
			respStatus: http.StatusUnprocessableEntity,
			respBody:   `{"message":"Validation Failed"}`,
			wantErr:    "422",
		},
		{
			name:       "MalformedJSON",
			respStatus: http.StatusOK,
			respBody:   "not json",
			wantErr:    "parsing",
		},
		{
			name:       "MissingFields",
			respStatus: http.StatusCreated,
			respBody:   `{}`,
		},
		{
			name:       "ContextCancelled",
			respStatus: http.StatusOK,
			respBody:   "",
			cancelCtx:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := stubServer(t, http.MethodPost, "tok", tt.respStatus, tt.respBody)
			defer ts.Close()

			ctx := t.Context()
			if tt.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			got, err := createGistWithURL(
				ctx, ts.URL, "tok", "f.html", "desc", "content", true,
			)

			if tt.cancelCtx {
				assertContextCancelled(t, err)
				return
			}

			if tt.wantErr != "" {
				assertErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			assert.Equal(t, tt.wantID, got.ID)
			assert.Equal(t, tt.wantURL, got.HTMLURL)
			assert.Equal(t, tt.wantLogin, got.Owner.Login)
		})
	}
}

func TestCreateGistVisibility(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		public bool
	}{
		{name: "Public", public: true},
		{name: "Secret", public: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var payload struct {
				Public bool `json:"public"`
			}
			ts := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					assert.NoError(t,
						json.UnmarshalRead(r.Body, &payload))
					w.WriteHeader(http.StatusCreated)
					w.Write([]byte(`{"id":"abc123",` +
						`"html_url":"https://gist.github.com/abc123",` +
						`"owner":{"login":"testuser"}}`))
				},
			))
			defer ts.Close()

			_, err := createGistWithURL(
				t.Context(), ts.URL,
				"tok", "f.html", "desc", "content", tt.public,
			)
			require.NoError(t, err)
			assert.Equal(t, tt.public, payload.Public)
		})
	}
}

func TestResolveGitHubToken(t *testing.T) {
	originalGhAuthTokenOutput := ghAuthTokenOutput
	t.Cleanup(func() { ghAuthTokenOutput = originalGhAuthTokenOutput })

	tests := []struct {
		name       string
		local      bool
		configured string
		env        string
		ghOutput   string
		ghErr      error
		want       string
	}{
		{
			name:       "ConfiguredTokenWins",
			local:      true,
			configured: " saved-token ",
			env:        "env-token",
			ghOutput:   "gh-token\n",
			want:       "saved-token",
		},
		{
			name:     "EnvFallback",
			local:    true,
			env:      " env-token ",
			ghOutput: "gh-token\n",
			want:     "env-token",
		},
		{
			name:     "GitHubCLIFallback",
			local:    true,
			ghOutput: "gh-token\n",
			want:     "gh-token",
		},
		{
			name:  "MissingSources",
			local: true,
			ghErr: errors.New("gh missing"),
			want:  "",
		},
		{
			name:       "ConfiguredTokenAllowedForRemoteCaller",
			configured: " saved-token ",
			env:        "env-token",
			ghOutput:   "gh-token\n",
			want:       "saved-token",
		},
		{
			name:     "EnvFallbackDeniedForRemoteCaller",
			env:      " env-token ",
			ghOutput: "gh-token\n",
			want:     "",
		},
		{
			name:     "GitHubCLIFallbackDeniedForRemoteCaller",
			ghOutput: "gh-token\n",
			want:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AGENTSVIEW_GITHUB_TOKEN", tt.env)
			ghAuthTokenOutput = func(context.Context, string) ([]byte, error) {
				if tt.ghErr != nil {
					return nil, tt.ghErr
				}
				return []byte(tt.ghOutput), nil
			}

			got := ResolveGitHubToken(t.Context(), tt.configured, "github.com", tt.local)

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestValidateGithubToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		respStatus int
		respBody   string
		cancelCtx  bool
		wantErr    string
		wantLogin  string
	}{
		{
			name:       "Success",
			respStatus: http.StatusOK,
			respBody:   `{"login":"octocat"}`,
			wantLogin:  "octocat",
		},
		{
			name:       "Unauthorized",
			respStatus: http.StatusUnauthorized,
			respBody:   "",
			wantErr:    "invalid",
		},
		{
			name:       "ServerError",
			respStatus: http.StatusInternalServerError,
			respBody:   "",
			wantErr:    "500",
		},
		{
			name:       "MalformedJSON",
			respStatus: http.StatusOK,
			respBody:   "{broken",
			wantErr:    "parsing",
		},
		{
			name:       "ContextCancelled",
			respStatus: http.StatusOK,
			respBody:   "",
			cancelCtx:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := stubServer(t, http.MethodGet, "tok", tt.respStatus, tt.respBody)
			defer ts.Close()

			ctx := t.Context()
			if tt.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			login, err := validateGithubTokenWithURL(
				ctx, ts.URL, "tok",
			)

			if tt.cancelCtx {
				assertContextCancelled(t, err)
				return
			}

			if tt.wantErr != "" {
				assertErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			assert.Equal(t, tt.wantLogin, login)
		})
	}
}

func TestGithubHTTPClientUsesIsolatedTransport(t *testing.T) {
	t.Parallel()
	client := githubHTTPClient(10 * time.Second)
	require.NotNil(t, client.Transport)
	assert.NotSame(t, http.DefaultTransport, client.Transport,
		"github API clients must not share the package default transport")
}

func TestGenerateExportMarkdown_HiddenBlocks(t *testing.T) {
	t.Parallel()
	session := &db.Session{ID: "filtered", Project: "demo"}
	messages := []db.Message{
		{Role: "user", Content: "user prose", Ordinal: 0},
		{Role: "assistant", Content: "assistant prose\n\n[Thinking]\nprivate reasoning\n[/Thinking]\n\n```ts\ncode sample\n```\n\n[Bash]\ncommand", HasToolUse: true, Ordinal: 1, ToolCalls: []db.ToolCall{{ToolName: "Bash", ResultContent: "result"}}},
		{Role: "user", IsSystem: true, SourceSubtype: "continuation", Content: "system row", Ordinal: 2},
		{Role: "user", IsSystem: true, SourceType: "attachment", SourceSubtype: "hook_success", Content: "hook row", Ordinal: 3},
		{Role: "user", IsSystem: true, IsCompactBoundary: true, Content: "compact row", Ordinal: 4},
		{Role: "assistant", Content: "[Thinking]\nonly thought\n[/Thinking]", Ordinal: 5},
		{Role: "assistant", Ordinal: 6},
		{Role: "tool", Content: "attached output", Ordinal: 7},
	}
	cases := []struct {
		name       string
		hide       []string
		keep, drop []string
	}{
		{"handoff", []string{"tool", "thinking"}, []string{"user prose", "assistant prose", "code sample"}, []string{"<thinking>", "<tool_call", "<tool_result", "ordinal=\"5\"", "attached output"}},
		{"code", []string{"code"}, []string{"user prose", "assistant prose"}, []string{"code sample"}},
		{"assistant", []string{"assistant"}, []string{"<tool_call", "<thinking>", "code sample", "attached output"}, []string{"assistant prose", "ordinal=\"6\""}},
		{"system", []string{"system"}, []string{"hook row", "compact row"}, []string{"system row"}},
		{"hook", []string{"hook"}, []string{"compact row"}, []string{"hook row"}},
		{"user", []string{"user"}, []string{"assistant prose", "hook row"}, []string{"user prose", "compact row"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hide := map[string]bool{}
			for _, typ := range tc.hide {
				hide[typ] = true
			}
			out := generateExportMarkdown(session, messages, MarkdownOptions{Hide: hide})
			for _, keep := range tc.keep {
				assert.Contains(t, out, keep)
			}
			for _, drop := range tc.drop {
				assert.NotContains(t, out, drop)
			}
		})
	}
}

func TestGenerateExportMarkdown_FilteredChildren(t *testing.T) {
	t.Parallel()
	child := &SessionTree{Session: &db.Session{ID: "child", Project: "demo"}, Messages: []db.Message{{Role: "assistant", Content: "child prose\n\n[Thinking]\nchild reasoning\n[/Thinking]"}}}
	tree := &SessionTree{Session: &db.Session{ID: "parent", Project: "demo"}, Messages: []db.Message{{Role: "assistant", Content: "[Task]\ndelegate", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Task", SubagentSessionID: "child"}}}}, AnchoredChildren: map[string]*SessionTree{"child": child}}
	out := SessionMarkdown(tree, MarkdownOptions{Depth: "all", Hide: map[string]bool{"tool": true}})
	assert.NotContains(t, out, "child prose")
	assert.NotContains(t, out, "<subagent_anchor")
	out = SessionMarkdown(tree, MarkdownOptions{Depth: "all", Hide: map[string]bool{"thinking": true}})
	assert.Contains(t, out, "child prose")
	assert.NotContains(t, out, "child reasoning")
	tree.AppendedChildren = []*SessionTree{child}
	tree.AnchoredChildren = nil
	out = SessionMarkdown(tree, MarkdownOptions{Depth: "all", Hide: map[string]bool{"thinking": true}})
	assert.Contains(t, out, "child prose")
	assert.NotContains(t, out, "child reasoning")
}

func TestGenerateExportMarkdown_HiddenRows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		message db.Message
		hidden  bool
	}{
		{"internal system", db.Message{IsSystem: true, Role: "user", Content: "internal reminder"}, true},
		{"command", db.Message{Role: "user", Content: "<command-name>/clear</command-name>"}, true},
		{"continuation", db.Message{Role: "user", IsSystem: true, SourceSubtype: "continuation", Content: "This session is being continued"}, false},
		{"compact", db.Message{Role: "user", IsSystem: true, IsCompactBoundary: true, Content: "compact"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			session := &db.Session{ID: "demo", Project: "demo"}
			out := generateExportMarkdown(session, []db.Message{tc.message}, MarkdownOptions{Hide: map[string]bool{"tool": true}})
			assert.Equal(t, !tc.hidden, strings.Contains(out, "<message"))
		})
	}
}

func TestGenerateExportMarkdown_FilteredSessionCounts(t *testing.T) {
	t.Parallel()
	tree := &SessionTree{
		Session:          &db.Session{ID: "parent", Project: "demo", MessageCount: 3},
		Messages:         []db.Message{{Role: "user", Content: "visible prompt"}, {Role: "assistant", Content: "[Thinking]\nprivate thought\n[/Thinking]"}, {Role: "user", IsSystem: true, Content: "internal context"}},
		AppendedChildren: []*SessionTree{{Session: &db.Session{ID: "child", Project: "demo", MessageCount: 2}, Messages: []db.Message{{Role: "user", Content: "child prompt"}, {Role: "assistant", Content: "[Thinking]\nchild thought\n[/Thinking]"}}}},
	}
	for _, opts := range []MarkdownOptions{{Visible: true}, {Hide: map[string]bool{"thinking": true}}, {Hide: map[string]bool{"user": true, "assistant": true, "system": true}}} {
		out := SessionMarkdown(tree, opts)
		assert.Contains(t, out, `<session id="parent"`)
		assert.Contains(t, out, `<child_session id="child"`)
		assert.NotContains(t, out, "message_count=")
	}
	full := SessionMarkdown(tree, MarkdownOptions{})
	assert.Contains(t, full, `message_count="3"`)
	assert.Contains(t, full, `message_count="2"`)
}

func TestGenerateExportMarkdown_FilteredMessageFlags(t *testing.T) {
	t.Parallel()
	session := &db.Session{ID: "demo", Project: "demo"}
	msg := db.Message{Role: "assistant", Content: "public prose\n\n[Thinking]\nthought\n[/Thinking]\n\n[Bash]\ncommand", HasThinking: true, HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Bash"}}}
	for _, tc := range []struct {
		name           string
		opts           MarkdownOptions
		thinking, tool bool
	}{
		{"thinking hidden", MarkdownOptions{Hide: map[string]bool{"thinking": true}}, false, true},
		{"tools hidden", MarkdownOptions{Hide: map[string]bool{"tool": true}}, true, false},
		{"both hidden", MarkdownOptions{Hide: map[string]bool{"tool": true, "thinking": true}}, false, false},
		{"prose hidden", MarkdownOptions{Hide: map[string]bool{"assistant": true}}, true, true},
		{"all visible", MarkdownOptions{Visible: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := generateExportMarkdown(session, []db.Message{msg}, tc.opts)
			assert.Contains(t, out, "<message")
			assert.Equal(t, tc.thinking, strings.Contains(out, `has_thinking="true"`))
			assert.Equal(t, tc.tool, strings.Contains(out, `has_tool_use="true"`))
		})
	}
	full := generateExportMarkdown(session, []db.Message{msg}, MarkdownOptions{})
	assert.Contains(t, full, `has_thinking="true"`)
	assert.Contains(t, full, `has_tool_use="true"`)
}

func TestGenerateExportMarkdown_VisibleMatchesFull(t *testing.T) {
	t.Parallel()
	session := &db.Session{Project: "demo"}
	msgs := []db.Message{{Role: "user", Content: "Look ![image](data:image/png;base64,AAEC)"}, {Role: "assistant", Content: "Reply"}}
	assert.Equal(t, generateExportMarkdown(session, msgs, MarkdownOptions{}), generateExportMarkdown(session, msgs, MarkdownOptions{Visible: true}))
}

func TestGenerateExportMarkdown_HiddenCodeLanguage(t *testing.T) {
	t.Parallel()
	session := &db.Session{Project: "demo"}
	msgs := []db.Message{{Role: "assistant", Content: "Visible prose\n\n```c++\nint value = 1;\n```"}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{Hide: map[string]bool{"code": true}})
	assert.Contains(t, out, "Visible prose")
	assert.NotContains(t, out, "int value = 1;")
}

func TestGenerateExportMarkdown_ThinkingLiteralInTool(t *testing.T) {
	t.Parallel()
	session := &db.Session{Project: "demo"}
	msgs := []db.Message{{Role: "assistant", Content: "[Thinking]separate thought[/Thinking]\n\n[Bash]\necho '[Thinking]literal[/Thinking]'", HasToolUse: true, HasThinking: true}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{Hide: map[string]bool{"tool": true}})
	assert.Contains(t, out, "separate thought")
	assert.NotContains(t, out, "echo")
	assert.NotContains(t, out, "literal")
}

func TestGenerateExportMarkdown_ToolOnlyHidden(t *testing.T) {
	t.Parallel()
	session := &db.Session{Project: "demo"}
	msgs := []db.Message{{Role: "assistant", Content: "[Bash]\ncommand", HasToolUse: true}}
	assert.NotContains(t, generateExportMarkdown(session, msgs, MarkdownOptions{Hide: map[string]bool{"tool": true}}), "<message")
}

func TestMarkdownToolFallbackEditLines(t *testing.T) {
	t.Parallel()
	cases := []struct{ old, new, want string }{
		{"red\n", "", "@@ -1,1 +0,0 @@\n-red"},
		{"", "red\n\n", "@@ -0,0 +1,2 @@\n+red\n+"},
		{"\n", "\n", "@@ -1,1 +1,1 @@\n-\n+"},
		{"}", "}\n", "@@ -1,1 +1,1 @@\n-}\n+}"},
		{"}\n", "}", "@@ -1,1 +1,1 @@\n-}\n+}"},
		{"red", "blue\n", "@@ -1,1 +1,1 @@\n-red\n+blue"},
	}
	for _, tc := range cases {
		input, err := json.Marshal(map[string]string{"old_string": tc.old, "new_string": tc.new})
		require.NoError(t, err)
		assert.Equal(t, tc.want, markdownToolFallback(&db.ToolCall{ToolName: "Edit", InputJSON: string(input)}))
	}
}

func TestExportKeepsFencedToolLabels(t *testing.T) {
	t.Parallel()
	calls := []db.ToolCall{{ToolName: "exec", Category: "Bash", InputJSON: "await run()"}}
	const label = "[Bash]\nawait run()"
	for _, example := range []string{"~~~\n" + label + "\n~~~", "```\n" + label, "~\x00~~\n" + label} {
		assert.Equal(t, strings.ReplaceAll(example, "\x00", ""), hideExportToolLabels(label+"\n"+example, "codex", calls))
	}
}

func TestExportCodexCalls(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, label, input string }{
		{"apply_patch", "[Edit: cart.py]", "*** Begin Patch\n*** Update File: cart.py\n@@\n+total\n*** End Patch"},
		{"exec", "[Bash]\nawait run()", "await run()"},
		{"apply_patch", "[Edit: cart.py]", `{"path":"cart.py","kind":{"type":"update","move_path":null},"diff":"+total"}`},
	} {
		tc := db.ToolCall{ToolName: c.name, Category: "Edit", InputJSON: c.input}
		assert.Empty(t, hideExportToolLabels(c.label, "codex", []db.ToolCall{tc}))
		assert.NotContains(t, formatToolCallsForExport([]db.ToolCall{tc}), "Arguments")
	}
}

func TestExportResultEvents(t *testing.T) {
	t.Parallel()
	out := formatToolCallsForExport([]db.ToolCall{
		{ToolName: "wait", ResultContent: "one\ntwo", ResultEvents: []db.ToolResultEvent{
			{AgentID: "a", Content: "one"}, {AgentID: "b", Content: "two"},
		}},
		{ToolName: "wait", ResultContent: "fallback", ResultEvents: []db.ToolResultEvent{{Status: "started"}}},
	})
	assert.Equal(t, 1, strings.Count(out, "one"))
	assert.Equal(t, 1, strings.Count(out, "two"))
	assertContainsAll(t, out, []string{"Output a", "Output b", "fallback"})
}

func TestExportMovedFile(t *testing.T) {
	t.Parallel()
	tc := db.ToolCall{
		ToolName: "apply_patch", Category: "Edit", ToolUseID: "move", FilePath: "a",
		InputJSON: "*** Begin Patch\n*** Update File: a\n*** Move to: b\n@@\n+renamed-line\n*** Update File: c\n@@\n+other-line\n*** End Patch",
	}
	dest, other := tc, tc
	dest.FilePath, dest.ResultContent = "b", "moved"
	other.FilePath = "c"
	out := formatToolCallsForExport([]db.ToolCall{tc, dest, other})
	assert.Equal(t, 1, strings.Count(out, "+renamed-line"))
	assertContainsAll(t, out, []string{"moved", "+other-line"})
}

func TestExportSharedInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []db.ToolCall{
		{ToolName: "Read", InputJSON: `{"path":"a","file_path":"b"}`},
		{ToolName: "Bash", InputJSON: `{"command":"pwd","cmd":"ls"}`},
	} {
		view, _ := exportToolView(tc)
		assert.Equal(t, markdownToolFallback(&tc), view)
	}
}

func TestExportsOmitWithdrawnTurns(t *testing.T) {
	t.Parallel()
	session := testSession()
	msgs := []db.Message{
		{SessionID: "test-id", Ordinal: 0, Role: "user", Content: "use port 8080", IsSystem: true, SourceSubtype: "withdrawn"},
		{SessionID: "test-id", Ordinal: 1, Role: "assistant", Content: "using 8080", IsSystem: true, SourceSubtype: "withdrawn"},
		{SessionID: "test-id", Ordinal: 2, Role: "user", Content: "build finished", IsSystem: true},
		{SessionID: "test-id", Ordinal: 3, Role: "user", Content: "use port 9090"},
	}
	for name, out := range map[string]string{
		"html":     SessionHTML(session, msgs),
		"markdown": generateExportMarkdown(session, msgs, MarkdownOptions{}),
	} {
		assert.NotContains(t, out, "8080", name)
		assert.Contains(t, out, "build finished", name)
		assert.Contains(t, out, "use port 9090", name)
	}
}

func TestGenerateExportMarkdown_BashExplanation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ cmd, text string }{
		{"echo Here\npwd", "The second line shows the current directory."},
		{"for x in a; do\n  echo done\ndone", "done"},
	} {
		encoded, err := json.Marshal(tc.cmd)
		require.NoError(t, err)
		blocks := gjson.Parse(`[
 {"type":"tool_use","id":"demo","name":"Bash","input":{"command":` + string(encoded) + `}},
 {"type":"text","text":"` + tc.text + `"}
 ]`)
		content, _, _, _, tools, calls, _ := parser.ExtractTextContent(t.Context(), blocks)
		require.Len(t, calls, 1)
		for _, key := range []string{"command", "cmd"} {
			call := calls[0]
			msgs := []db.Message{{Role: "assistant", Content: content, HasToolUse: tools, ToolCalls: []db.ToolCall{{
				ToolName: call.ToolName, Category: call.Category, InputJSON: strings.Replace(call.InputJSON, "command", key, 1),
			}}}}
			out := generateExportMarkdown(testSession(), msgs, MarkdownOptions{})
			assert.Contains(t, out, "<tool_body><![CDATA[\n$ "+tc.cmd+"\n]]></tool_body>")
			assert.Contains(t, out, "\n\n"+tc.text+"\n\n</message>")
			if tc.text != "done" {
				assert.Equal(t, 1, strings.Count(out, "\npwd\n"))
				assert.Equal(t, 1, strings.Count(out, tc.text))
			}
		}
	}
}

func TestGenerateExportMarkdown_SeparateSkills(t *testing.T) {
	t.Parallel()
	const body = "Check `[/Skill]` handling.\nList the results."
	msgs := []db.Message{
		{Role: "user", IsSystem: true, SourceSubtype: "skill_invocation", Content: "[Skill: example]\n" + body + "\n[/Skill]"},
		{Role: "user", IsSystem: true, Ordinal: 1, Content: "[Skill: review]\nReview changes.\n[/Skill]\nRemember the deadline.\n[Skill: check]\nCheck results.\n[/Skill]"},
	}
	out := generateExportMarkdown(testSession(), msgs, MarkdownOptions{})
	assert.Contains(t, out, `<skill name="example"><![CDATA[`+"\n"+body+"\n]]></skill>")
	assert.Contains(t, out, `<skill name="review"><![CDATA[
Review changes.
]]></skill>`+"\n```\n\n\nRemember the deadline.\n\n\n```\n"+`<skill name="check"><![CDATA[
Check results.
]]></skill>`)
}

func TestMarkdownExportCodexLocalShell(t *testing.T) {
	t.Parallel()
	session := testSession()
	session.Agent = "codex"
	msgs := []db.Message{{
		Role: "assistant", HasToolUse: true, Content: "[Bash]\n$ echo first\nDone.",
		ToolCalls: []db.ToolCall{{ToolName: "local_shell", Category: "Bash", InputJSON: `{"command":"echo first\necho second"}`}},
	}}
	out := generateExportMarkdown(session, msgs, MarkdownOptions{})
	assert.Contains(t, out, "<tool_body><![CDATA[\n$ echo first\necho second\n]]></tool_body>")
}

// assertContainsAll checks that got contains every string
// in wants.
func assertContainsAll(
	t *testing.T, got string, wants []string,
) {
	t.Helper()
	for _, want := range wants {
		assert.Contains(t, got, want)
	}
}

// assertContainsNone checks that got does not contain any
// string in bads.
func assertContainsNone(
	t *testing.T, got string, bads []string,
) {
	t.Helper()
	for _, bad := range bads {
		assert.NotContains(t, got, bad)
	}
}
