package parser

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPUAStart = ""
	testPUAEnd   = ""
	testPUASep   = ""
)

func testCitationRefs() []jsontext.Value {
	return []jsontext.Value{
		jsontext.Value(`{"type":"grouped_webpages","alt":"([Example Docs](https://docs.example.com/a))","prompt_text":null,` +
			`"items":[{"url":"https://docs.example.com/a","title":"A","refs":[` +
			`{"turn_index":0,"ref_type":"search","ref_index":1},{"turn_index":0,"ref_type":"search","ref_index":3}]}]}`),
		jsontext.Value(`{"type":"grouped_webpages","alt":"([Example News](https://news.example.com/b))",` +
			`"items":[{"refs":[{"turn_index":0,"ref_type":"view","ref_index":0}]}]}`),
		jsontext.Value(`{"type":"hidden","alt":null,"prompt_text":null}`),
		jsontext.Value(`{"type":"grouped_webpages","items":"not a list"}`),
	}
}

func TestCleanChatGPTMarkup(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, in, want string
	}{
		{
			name: "plain text is unchanged",
			in:   "Use a < b and x > y.\n\n    indented code stays",
			want: "Use a < b and x > y.\n\n    indented code stays",
		},
		{
			name: "private-use citation resolves through grouped_webpages",
			in:   "Fact one. " + testPUAStart + "cite" + testPUASep + "turn12search3" + testPUASep + "turn12search1" + testPUAEnd + " Next.",
			want: "Fact one. ([Example Docs](https://docs.example.com/a)) Next.",
		},
		{
			name: "unresolved citation is dropped",
			in:   "Fact. " + testPUAStart + "cite" + testPUASep + "turn1search9" + testPUAEnd,
			want: "Fact. ",
		},
		{
			name: "Cite tag with refs list resolves",
			in:   `Fact. <Cite refs={["turn7search1","turn7search3"]}/> And <Cite ref="turn7view0"/>.`,
			want: "Fact. ([Example Docs](https://docs.example.com/a)) And ([Example News](https://news.example.com/b)).",
		},
		{
			name: "Cite tag without metadata and other citations are dropped",
			in:   `Claim <Cite ref="turn2search4"/> memory <MemoryCite /> file <FileCite ref="turn0file1" line_range_start={1} line_range_end={3}/>.`,
			want: "Claim  memory  file .",
		},
		{
			name: "entities become their text",
			in: `Try <Entity category="software" value="Example Synth" disambig="a plugin"/> or ` +
				testPUAStart + "entity" + testPUASep + `["product","Example Board","a keyboard"]` + testPUAEnd + ".",
			want: "Try Example Synth or Example Board.",
		},
		{
			name: "links become markdown links",
			in: `See <Link url="https://example.com/v" title="the video"/> and ` +
				testPUAStart + "url" + testPUASep + "the paper" + testPUASep + "https://example.org/p" + testPUAEnd + ".",
			want: "See [the video](https://example.com/v) and [the paper](https://example.org/p).",
		},
		{
			name: "widgets keep their text without indentation",
			in: "Status:\n\n<box gap={1}>\n  <text color=\"secondary\" size=\"xs\">Physical RAM</text>\n" +
				"  <grid columns={2} gap={3}>\n    <grid-item>\n      <title size=\"xl\" tabularNums>16 GB</title>\n" +
				"    </grid-item>\n    **Swap in use**\n  </grid>\n</box>\n\nAfter.",
			want: "Status:\n\nPhysical RAM\n**16 GB**\n**Swap in use**\n\nAfter.",
		},
		{
			name: "bold text spans and list items",
			in:   "<text weight=\"bold\">Heading</text>\n<list marker=\"bullet\">\n  <list-item>one</list-item>\n  <list-item>two</list-item>\n</list>",
			want: "**Heading**\n- one\n- two",
		},
		{
			name: "CodeBlock becomes a fence and its body is not cleaned",
			in:   "Run:\n\n<CodeBlock language=\"bash\">echo \"<box>\" \\\n  && ls</CodeBlock>\n\nDone.",
			want: "Run:\n\n```bash\necho \"<box>\" \\\n  && ls\n```\n\nDone.",
		},
		{
			name: "images, charts, maps and drawings are dropped",
			in: "Look:\n\n<AsyncImage query=\"a photo\" aspectRatio=\"16:9\" maxHeight={240}/>\n\n" +
				"<caption>A caption</caption>\n\n<Chart content={{\"type\":\"bar\",\"data\":[{\"x\":\"}\"}]}}/>\n\n" +
				"<svg viewBox=\"0 0 10 10\"><text x=\"1\">label</text></svg>\n\n" +
				testPUAStart + "genui" + testPUASep + `{"map_widget":{"points":[]}}` + testPUAEnd + "\n\nEnd.",
			want: "Look:\n\nA caption\n\nEnd.",
		},
		{
			name: "writing block keeps paragraphs",
			in:   "Draft:\n\n<WritingBlock id=\"1\" variant=\"standard\">First paragraph.\n\nSecond paragraph.</WritingBlock>",
			want: "Draft:\n\nFirst paragraph.\n\nSecond paragraph.",
		},
		{
			name: "fenced and inline code are untouched",
			in:   "Use `<Entity value=\"x\"/>` here.\n\n```jsx\n<box gap={1}>\n  <Cite ref=\"turn0search1\"/>\n</box>\n```\n<Entity value=\"y\"/>",
			want: "Use `<Entity value=\"x\"/>` here.\n\n```jsx\n<box gap={1}>\n  <Cite ref=\"turn0search1\"/>\n</box>\n```\ny",
		},
		{
			name: "real HTML is left alone",
			in:   "<details><summary>More</summary>\n<table><tr><td>a</td></tr></table>\n</details>",
			want: "<details><summary>More</summary>\n<table><tr><td>a</td></tr></table>\n</details>",
		},
		{
			name: "HTML col does not hold later code inside a widget",
			in:   "<table>\n<colgroup><col span=\"2\"></colgroup>\n<tr><td>a</td><td>b</td></tr>\n</table>\n\nExample:\n\n    keep <Entity value=\"x\"/> literal\n        indented",
			want: "<table>\n<colgroup><col span=\"2\"></colgroup>\n<tr><td>a</td><td>b</td></tr>\n</table>\n\nExample:\n\n    keep <Entity value=\"x\"/> literal\n        indented",
		},
		{
			name: "uppercase HTML attributes do not make col a widget",
			in:   "<table>\n<colgroup><col SPAN=\"2\"></colgroup>\n</table>\n\nExample:\n\n    keep <Entity value=\"x\"/> literal",
			want: "<table>\n<colgroup><col SPAN=\"2\"></colgroup>\n</table>\n\nExample:\n\n    keep <Entity value=\"x\"/> literal",
		},
		{
			name: "uppercase HTML stays",
			in:   "<TABLE><TR><TD>a</TD></TR></TABLE>\n<B>bold</B> and <details OPEN><summary>s</summary>body</details>",
			want: "<TABLE><TR><TD>a</TD></TR></TABLE>\n<B>bold</B> and <details OPEN><summary>s</summary>body</details>",
		},
		{
			name: "HTML link does not hold later code inside a component",
			in:   "<link rel=\"stylesheet\" href=\"a.css\">\n<LINK REL=\"icon\" HREF=\"b.png\">\n\nExample:\n\n    keep <Entity value=\"x\"/> literal",
			want: "<link rel=\"stylesheet\" href=\"a.css\">\n<LINK REL=\"icon\" HREF=\"b.png\">\n\nExample:\n\n    keep <Entity value=\"x\"/> literal",
		},
		{
			name: "Link component with a url in any case",
			in:   "See <LINK URL=\"https://example.com/v\" TITLE=\"the video\"/>.",
			want: "See [the video](https://example.com/v).",
		},
		{
			name: "component names match in any case",
			in:   "Use <ENTITY value=\"x\"/> and <entity value=\"y\"/>.\n\n<codeblock language=\"go\">\nfmt.Println(1)\n</CODEBLOCK>",
			want: "Use x and y.\n\n```go\nfmt.Println(1)\n```",
		},
		{
			name: "col inside a widget or with JSX attributes is a widget",
			in:   "<row>\n<col>**Plan A**</col>\n<col width={6}>**Plan B**</col>\n</row>",
			want: "**Plan A**\n**Plan B**",
		},
		{
			name: "col inside a JSX table is a widget",
			in:   "<table header-row={true}>\n<col>Plan A</col>\n</table>",
			want: "Plan A",
		},
		{
			name: "col inside a draft is HTML",
			in:   "<WritingBlock>\n<table><colgroup><col span=\"2\"></colgroup></table>\n</WritingBlock>",
			want: "<table><colgroup><col span=\"2\"></colgroup></table>",
		},
		{
			name: "HTML link with an unquoted attribute is left alone",
			in:   `See <a href="https://example.com" target=_blank>docs</a> and <Entity value=examples/>.`,
			want: `See <a href="https://example.com" target=_blank>docs</a> and examples.`,
		},
		{
			name: "JSX table is component markup",
			in:   "<table header-row={true}>\n  <table-row>\n    <table-cell>a</table-cell>\n  </table-row>\n</table>",
			want: "a",
		},
		{
			name: "unquoted attribute values",
			in:   "<row align=start gap=3>\n<box flex=1>**Plan A**\n$0 a month</box>\n</row>",
			want: "**Plan A**\n$0 a month",
		},
		{
			name: "tag cut off at the end of an interrupted answer",
			in:   "Partial answer. <Cite ref=\"turn1sea",
			want: "Partial answer. ",
		},
		{
			name: "checkboxes",
			in:   "<checkbox checked={true} onChange={() => {}}>Done</checkbox>\n<checkbox checked={false}>Todo</checkbox>",
			want: "[x] Done\n[ ] Todo",
		},
		{
			name: "inline code spans lines and needs a closing run of the same length",
			in:   "Use `<Entity\nvalue=\"x\"/>` and ``a ` <Entity value=\"y\"/> ``, then <Entity value=\"z\"/>.",
			want: "Use `<Entity\nvalue=\"x\"/>` and ``a ` <Entity value=\"y\"/> ``, then z.",
		},
		{
			name: "unclosed backticks do not hide later markup",
			in:   "A ``` b <Entity value=\"x\"/>",
			want: "A ``` b x",
		},
		{
			name: "draft close tag inside multiline inline code stays literal",
			in: "<box>\n  <WritingBlock>\n  Example: `a </WritingBlock>\n" +
				"  </WritingBlock>\n  b` <Entity value=\"draft\"/>.\n  </WritingBlock>\n" +
				"    <text>After <Entity value=\"widget\"/>.</text>\n</box>",
			want: "Example: `a </WritingBlock>\n</WritingBlock>\nb` draft.\nAfter widget.",
		},
		{
			name: "escaped and malformed draft closers keep later draft code protected",
			in: "<box>\n  <WritingBlock>\n  Literal \\</WritingBlock> and </WritingBlock invalid>.\n\n" +
				"      <Entity value=\"sample\"/>\n  </WritingBlock>\n  <text>After <Entity value=\"widget\"/>.</text>\n</box>",
			want: "Literal \\</WritingBlock> and </WritingBlock invalid>.\n\n    <Entity value=\"sample\"/>\nAfter widget.",
		},
		{
			name: "converted markup leaves trailing spaces in multiline inline code",
			in:   "<Entity value=\"Example\"/>: `a  \nb` <Entity value=\"done\"/>.  ",
			want: "Example: `a  \nb` done.",
		},
		{
			name: "widget trimming preserves spaces within multiline inline code",
			in:   "<box>\n  <text>Example: `a  \n  b  \n  `</text>  \n</box>",
			want: "Example: `a  \n  b  \n  `",
		},
		{
			name: "draft trimming preserves multiline inline code after removing wrapper indent",
			in:   "<box>\n  <WritingBlock>\n  Example: `a  \n    b  \n    ` <Entity value=\"done\"/>.  \n  </WritingBlock>\n</box>",
			want: "Example: `a  \n  b  \n  ` done.",
		},
		{
			name: "CodeBlock cut off by an interrupted answer stays code",
			in:   "Run:\n\n<CodeBlock language=\"jsx\"><Entity value=\"x\"/>\n<box>",
			want: "Run:\n\n```jsx\n<Entity value=\"x\"/>\n<box>\n```",
		},
		{
			name: "CodeBlock fence outlasts backtick runs in the code",
			in:   "<CodeBlock language=\"md\">```\nnot the end\n```</CodeBlock>\nAfter <Entity value=\"x\"/>.",
			want: "````md\n```\nnot the end\n```\n````\nAfter x.",
		},
		{
			name: "citation spanning several items and groups",
			in:   `A <Cite refs={["turn1search1","turn1view0"]}/> B <Cite ref="turn1search3"/> C <Cite refs={["turn1search1","turn1search3"]}/>.`,
			want: "A ([Example Docs](https://docs.example.com/a)) ([Example News](https://news.example.com/b)) B ([Example Docs](https://docs.example.com/a)) C ([Example Docs](https://docs.example.com/a)).",
		},
		{
			name: "writing block keeps nested lists and indented code",
			in:   "<WritingBlock id=\"1\">\n- one\n  - nested\n\n      code line\n</WritingBlock>",
			want: "- one\n  - nested\n\n      code line",
		},
		{
			name: "writing block drops only the layout indentation",
			in:   "<box>\n  <WritingBlock id=\"1\">\n  - one\n    - nested\n  </WritingBlock>\n</box>",
			want: "- one\n  - nested",
		},
		{
			name: "writing block inside a widget preserves indented code",
			in:   "<box>\n  <WritingBlock>\n  Example:\n\n      <Entity value=\"x\"/>\n  </WritingBlock>\n  <text>Then <Entity value=\"y\"/>.</text>\n</box>",
			want: "Example:\n\n    <Entity value=\"x\"/>\nThen y.",
		},
		{
			name: "writing block keeps indented code through a nested wrapper",
			in:   "<box>\n  <WritingBlock>\n  <text>\n  Example:\n\n      <Entity value=\"x\"/>\n  </text>\n  </WritingBlock>\n  <text>Then <Entity value=\"y\"/>.</text>\n</box>",
			want: "Example:\n\n    <Entity value=\"x\"/>\nThen y.",
		},
		{
			name: "writing block keeps nested lists through nested wrappers",
			in:   "<box>\n  <WritingBlock>\n  <box>\n  <text>\n  - one\n    - nested <Entity value=\"x\"/>\n  </text>\n  </box>\n  </WritingBlock>\n</box>",
			want: "- one\n  - nested x",
		},
		{
			name: "indented CodeBlock in a widget keeps its fence local",
			in:   "<box>\n\n    <CodeBlock language=\"md\">\n```\n<Entity value=\"x\"/>\n</CodeBlock>\n    <text>Then <Entity value=\"y\"/>.</text>\n</box>",
			want: "````md\n```\n<Entity value=\"x\"/>\n````\nThen y.",
		},
		{
			name: "indented CodeBlock in Markdown code stays literal",
			in:   "Example:\n\n    <CodeBlock>\n    <Entity value=\"x\"/>\n    </CodeBlock>\n\nThen <Entity value=\"y\"/>.",
			want: "Example:\n\n    <CodeBlock>\n    <Entity value=\"x\"/>\n    </CodeBlock>\n\nThen y.",
		},
		{
			name: "widget preserves a four-space fence after a blank line",
			in:   "<box>\n  Example:\n\n    ```jsx\n    <Entity value=\"x\"/>\n      <Cite/>\n    ```\n    <text>Then <Entity value=\"y\"/>.</text>\n</box>",
			want: "Example:\n\n```jsx\n<Entity value=\"x\"/>\n  <Cite/>\n```\nThen y.",
		},
		{
			name: "shorter fence inside widget code does not hide subsequent markup",
			in:   "<box>\n  Example:\n\n    ````md\n```\n    <Entity value=\"x\"/>\n    ````\n  <text>Then <Entity value=\"y\"/>.</text>\n</box>",
			want: "Example:\n\n````md\n```\n<Entity value=\"x\"/>\n````\nThen y.",
		},
		{
			name: "fences inside blockquotes and list items are untouched",
			in:   "> ```jsx\n> <Entity value=\"x\"/>\n> ```\n\n- item\n\n      ```\n      <Entity value=\"y\"/>\n      ```\n<Entity value=\"z\"/>",
			want: "> ```jsx\n> <Entity value=\"x\"/>\n> ```\n\n- item\n\n      ```\n      <Entity value=\"y\"/>\n      ```\nz",
		},
		{
			name: "escaped tags stay literal",
			in:   `Write \<Entity value="x"/> to get <Entity value="x"/>, and \\<Entity value="y"/>.`,
			want: `Write \<Entity value="x"/> to get x, and \\y.`,
		},
		{
			name: "writing block keeps indentation on lines with markup",
			in: "<box>\n  <WritingBlock id=\"1\">- see <Entity value=\"x\"/>\n    - nested <Link url=\"https://example.com\" title=\"e\"/>\n" +
				"        indented <Entity value=\"y\"/>\n  </WritingBlock>\n</box>",
			want: "- see x\n  - nested [e](https://example.com)\n      indented y",
		},
		{
			name: "indented code outside widgets is untouched",
			in:   "Example:\n\n    <Entity value=\"x\"/>\n\nAfter <Entity value=\"y\"/>.",
			want: "Example:\n\n    <Entity value=\"x\"/>\n\nAfter y.",
		},
		{
			name: "quote-like line inside a fence does not close it",
			in:   "```\n> ```\n<Entity value=\"x\"/>\n```\n<Entity value=\"y\"/>",
			want: "```\n> ```\n<Entity value=\"x\"/>\n```\ny",
		},
		{
			name: "list continuation fence spans blank lines",
			in:   "- item\n\n    ```\n    <Entity value=\"x\"/>\n\n    <Entity value=\"y\"/>\n    ```\n\n<Entity value=\"z\"/>",
			want: "- item\n\n    ```\n    <Entity value=\"x\"/>\n\n    <Entity value=\"y\"/>\n    ```\n\nz",
		},
		{
			name: "fence inside a widget keeps the code's own indentation",
			in:   "<box>\n  ```js\n  if (a) {\n    <Entity value=\"x\"/>\n  }\n  ```\n</box>",
			want: "```js\nif (a) {\n  <Entity value=\"x\"/>\n}\n```",
		},
		{
			name: "nested list item with inline markup keeps its indentation",
			in:   "- top\n  - nested <Entity value=\"x\"/>\n    - deeper <Link url=\"https://example.com\" title=\"e\"/> <Cite ref=\"turn0search9\"/>",
			want: "- top\n  - nested x\n    - deeper [e](https://example.com)",
		},
		{
			name: "layout tag indentation is still removed outside widgets",
			in:   "Intro\n\n  <text weight=\"bold\">Bold</text> tail\n\nAfter.",
			want: "Intro\n\n**Bold** tail\n\nAfter.",
		},
		{
			name: "backticked svg and CodeBlock are inline code",
			in:   "Draw with `<svg>` then keep this <Entity value=\"x\"/>.\n\nWrap in `<CodeBlock>` and keep this prose.",
			want: "Draw with `<svg>` then keep this x.\n\nWrap in `<CodeBlock>` and keep this prose.",
		},
		{
			name: "fenced svg and escaped CodeBlock open no element",
			in:   "```html\n<svg viewBox=\"0 0 1 1\">\n```\n\\<CodeBlock> is text, <Entity value=\"x\"/>.",
			want: "```html\n<svg viewBox=\"0 0 1 1\">\n```\n\\<CodeBlock> is text, x.",
		},
		{
			name: "a less-than sign with no closing bracket keeps the rest",
			in:   "The condition is A <B and C.",
			want: "The condition is A <B and C.",
		},
		{
			name: "unknown tag cut off without a value keeps its text",
			in:   "Compare A <B and C",
			want: "Compare A <B and C",
		},
		{
			name: "known component cut off without a value is dropped",
			in:   "Partial <Entity category",
			want: "Partial ",
		},
		{
			name: "stray and unterminated markers are removed",
			in:   "a" + testPUAEnd + "b" + testPUASep + "c" + testPUAStart + "cite",
			want: "abccite",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, cleanChatGPTMarkup(tt.in, testCitationRefs()))
		})
	}
}

func TestCleanChatGPTMarkupWithoutMarkupReturnsInput(t *testing.T) {
	t.Parallel()
	in := "no markup at all\n\n\n  spacing kept  "
	assert.Equal(t, in, cleanChatGPTMarkup(in, nil))
}

func TestParseChatGPTConversationCleansAnswerMarkup(t *testing.T) {
	t.Parallel()
	result, err := ParseChatGPTConversation([]byte(`{
  "conversation_id": "conv-markup", "title": "Markup",
  "create_time": 1700000000.0, "update_time": 1700000060.0,
  "current_node": "a",
  "mapping": {
    "root": {"id": "root", "parent": null, "children": ["u"], "message": null},
    "u": {"id": "u", "parent": "root", "children": ["a"], "message": {
      "id": "msg-u", "create_time": 1700000010.0, "author": {"role": "user"},
      "content": {"content_type": "text", "parts": ["Explain <Entity value=\"x\"/> literally"]},
      "status": "finished_successfully", "metadata": {}}},
    "a": {"id": "a", "parent": "u", "children": [], "message": {
      "id": "msg-a", "create_time": 1700000020.0, "author": {"role": "assistant"},
      "content": {"content_type": "text", "parts": [
        "Use <Entity category=\"software\" value=\"Example Synth\"/>. citeturn5search1turn5search3"]},
      "status": "finished_successfully",
      "metadata": {"model_slug": "gpt-6", "content_references": [
        {"type": "grouped_webpages", "alt": "([Example Docs](https://docs.example.com/a))",
         "items": [{"refs": [{"turn_index": 0, "ref_type": "search", "ref_index": 1},
                             {"turn_index": 0, "ref_type": "search", "ref_index": 3}]}]},
        {"type": "sources_footnote", "alt": "", "sources": []}]}}}
  }
}`))
	require.NoError(t, err)
	require.Len(t, result.Messages, 2)
	assert.Equal(t, `Explain <Entity value="x"/> literally`, result.Messages[0].Content)
	assert.Equal(t, "Use Example Synth. ([Example Docs](https://docs.example.com/a))", result.Messages[1].Content)
	assert.Equal(t, len(result.Messages[1].Content), result.Messages[1].ContentLength)
	assert.Empty(t, result.Messages[0].PriorContent, "user text is not converted")
	assert.Equal(t, "Use <Entity category=\"software\" value=\"Example Synth\"/>. \ue200cite\ue202turn5search1\ue202turn5search3\ue201",
		result.Messages[1].PriorContent, "the earlier parse kept the markup")
}

func TestAssembleTextPartsCleansAcrossParts(t *testing.T) {
	t.Parallel()
	parts := []jsontext.Value{
		jsontext.Value(`"Code:\n` + "```" + `jsx\n<Entity value=\"x\"/>"`),
		jsontext.Value(`"<Entity value=\"y\"/>\n` + "```" + `"`),
		jsontext.Value(`"Then <Entity value=\"z\"/>."`),
	}
	content, prior := assembleTextParts(parts, nil, true, false, nil)
	assert.Equal(t, "Code:\n```jsx\n<Entity value=\"x\"/>\n<Entity value=\"y\"/>\n```\nThen z.", content)
	assert.Equal(t, "Code:\n```jsx\n<Entity value=\"x\"/>\n<Entity value=\"y\"/>\n```\nThen <Entity value=\"z\"/>.", prior)
}
