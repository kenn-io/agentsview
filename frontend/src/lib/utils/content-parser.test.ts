import { describe, it, expect } from "vite-plus/test";
import {
  parseContent,
  parseMessageContent,
  parseSkillInvocation,
  isToolOnly,
  enrichSegments,
  hasVisibleSegments,
  parseTypedPrompt,
  splitHarnessFolds,
} from "./content-parser.js";
import type { DbMessage as Message, DbToolCall as ToolCall } from "../api/generated/index.js";

let nextId = 1;

function makeMsg(overrides: Partial<Message> & { content: string }): Message {
  const defaults: Message = {
    has_context_tokens: false,
    has_output_tokens: false,
    id: nextId++,
    session_id: "s1",
    ordinal: 0,
    role: "assistant",
    content: "",
    has_tool_use: false,
    has_thinking: false,
    thinking_text: "",
    content_length: 0,
    model: "",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    timestamp: "2024-01-01T00:00:00Z",
    is_system: false,
  };
  return { ...defaults, ...overrides };
}

describe("parseContent", () => {
  it("returns empty array for empty string", () => {
    expect(parseContent("")).toEqual([]);
  });

  it("preserves leading whitespace in plain text", () => {
    const segments = parseContent("  - Indented list item");
    expect(segments).toEqual([{ type: "text", content: "  - Indented list item" }]);
  });

  it("removes trailing whitespace in plain text", () => {
    const segments = parseContent("Text with trailing space   \n");
    expect(segments).toEqual([{ type: "text", content: "Text with trailing space" }]);
  });

  it("keeps blockquote markers in prose as one text segment", () => {
    const content = "blabla1\n\n> blabla2\n\nblabla3\n\n> blabla4\n\nblabla5";
    expect(parseContent(content)).toEqual([{ type: "text", content }]);
  });

  it("preserves leading whitespace before blocks", () => {
    const segments = parseContent("  Indented text\n[Thinking]\n...");
    expect(segments[0]).toEqual({
      type: "text",
      content: "  Indented text",
    });
    expect(segments[1]).toMatchObject({ type: "thinking" });
  });

  it("handles whitespace in gaps between blocks", () => {
    const text = "[Thinking]\nfoo\n[Bash]\necho hi";
    const segments = parseContent(text);
    expect(segments.map((s) => s.type)).toEqual(["thinking", "tool"]);
  });

  it("preserves leading whitespace in tail text", () => {
    const segments = parseContent("```code\ncontent\n```\n  Trailing text");
    expect(segments).toHaveLength(2);
    expect(segments[0]).toMatchObject({ type: "code" });
    expect(segments[1]).toEqual({
      type: "text",
      content: "\n  Trailing text",
    });
  });

  it("skips code blocks inside tool blocks", () => {
    const text = "[Bash]\n```sh\necho hi\n```\n\nsome text after";
    const segments = parseContent(text);
    const types = segments.map((s) => s.type);
    expect(types).not.toContain("code");
    expect(types).toContain("tool");
  });

  it("extracts code block language as label", () => {
    const segments = parseContent("```typescript\nconst x = 1;\n```");
    expect(segments).toEqual([
      {
        type: "code",
        content: "const x = 1;\n",
        label: "typescript",
      },
    ]);
  });

  function codeBlock(content: string) {
    return parseContent(content).find((s) => s.type === "code");
  }

  it.each([
    [
      "spaces",
      "  ```diff\n  -old\n  +new\n     kept\n \tkept\n  ```",
      "diff",
      "-old\n+new\n   kept\n\tkept\n",
    ],
    ["tabs", "\t```diff\n\t-old\n\t+new\n\t```", "diff", "-old\n+new\n"],
    [
      "an info string",
      "  ```DIFF config.yml\n  -old\n  +new\n  ```",
      "DIFF config.yml",
      "-old\n+new\n",
    ],
    ["another language", "  ```python\n  print(1)\n  ```", "python", "  print(1)\n"],
  ])("handles fence indentation with %s", (_name, source, label, content) => {
    expect(codeBlock(source)).toMatchObject({ label, content });
  });

  it("keeps nested shorter fences inside longer code blocks", () => {
    const content =
      '````markdown\nSome context paragraph.\n\n```qmd\nauthor: "Jane Doe"\n```\n\nMore context here.\n````';
    const segments = parseContent(content);
    expect(segments).toEqual([
      {
        type: "code",
        content:
          'Some context paragraph.\n\n```qmd\nauthor: "Jane Doe"\n```\n\nMore context here.\n',
        label: "markdown",
      },
    ]);
  });

  it("keeps inline same-length backtick runs inside code blocks", () => {
    const content = '```javascript\nconst fence = "```";\n[Thinking]\nnot parsed\n```\nAfter';
    const segments = parseContent(content);
    expect(segments).toEqual([
      {
        type: "code",
        content: 'const fence = "```";\n[Thinking]\nnot parsed\n',
        label: "javascript",
      },
      {
        type: "text",
        content: "\nAfter",
      },
    ]);
  });

  it("omits label for code blocks without language", () => {
    const segments = parseContent("```\nplain code\n```");
    expect(segments[0]).toEqual({
      type: "code",
      content: "plain code\n",
      label: undefined,
    });
  });

  it("extracts tool name and args as label", () => {
    const segments = parseContent("[Read /foo/bar.ts]\nfile");
    expect(segments[0]).toEqual({
      type: "tool",
      content: "file",
      label: "Read /foo/bar.ts",
    });
  });

  it("parses codex tool markers and normalizes label", () => {
    const segments = parseContent("[exec_command]\n$ rg --files");
    expect(segments[0]).toEqual({
      type: "tool",
      content: "$ rg --files",
      label: "Bash",
    });
  });

  it("parses patch markers emitted for apply-patch tools", () => {
    const segments = parseContent("[Patch: src/app.ts]\n@@\n-old\n+new");
    expect(segments[0]).toEqual({
      type: "tool",
      content: "@@\n-old\n+new",
      label: "Edit : src/app.ts",
    });
  });

  it("drops overlapping matches", () => {
    const text = "[Thinking]\nI think\n[Bash]\necho ok";
    const segments = parseContent(text);
    // Both blocks should parse without overlap
    expect(segments.map((s) => s.type)).toEqual(["thinking", "tool"]);
  });
});

describe("parseContent - folded harness envelopes", () => {
  const fold = (text: string) => parseContent(text, false, undefined, undefined, true);
  const folds = (text: string) => fold(text).filter((segment) => segment.type === "xml-fold");
  const instructions =
    "<t3_code_instructions>\n## Interaction mode\n\n[Thinking] not thinking\n</t3_code_instructions>";
  const instructionsBody = "## Interaction mode\n\n[Thinking] not thinking";
  const request = (body: string) => `<user_request>\n${body}\n</user_request>`;
  const tail =
    "<runtime_info>harness</runtime_info>\n\n<pull_request_linking>\nlinks\n</pull_request_linking>";
  const muse = tail;
  const guidance = "Use short sentences.\n\n[T3 Code a26600e6ef9f2f8a]";
  const acp = "<t3_code_instructions>\n" + guidance + "\n</t3_code_instructions>";

  it("folds first-turn ACP instructions and runtime blocks but keeps feedback visible", () => {
    const prompt = request("Example");
    expect(fold(prompt + "\n\n" + acp + "\n" + tail + "\nFeedback")).toEqual([
      { type: "text", content: prompt },
      { type: "xml-fold", label: "t3_code_instructions", content: guidance },
      { type: "xml-fold", label: "runtime_info", content: "harness" },
      { type: "xml-fold", label: "pull_request_linking", content: "links" },
      { type: "text", content: "Feedback" },
    ]);
  });

  it("folds only the final ACP instructions after a request quoting a whole turn", () => {
    const prompt = request("Explain this:\n" + request("Example") + "\n\n" + acp);
    const text = prompt + "\n\n" + acp;
    const block = { type: "xml-fold", label: "t3_code_instructions", content: guidance };
    expect(fold(text)).toEqual([{ type: "text", content: prompt }, block]);
    expect(parseTypedPrompt(text)).toEqual([{ type: "text", content: prompt + "\n\n" }, block]);
  });

  it.each([
    request("Example") + "\n\n" + instructions,
    request("Example") + "\n\n" + acp.replace("a266", "xxxx"),
    request("Example") + "\n\n" + acp + "\nExplain this.",
    request("Example") + " " + acp,
    "Quote:\n" + request("Example") + "\n\n" + acp,
    request("Example") + "\n\n" + tail,
  ])("leaves lookalikes unfolded: %s", (text) => {
    expect(folds(text)).toEqual([]);
  });

  it("keeps a pasted second envelope and thinking marker literal", () => {
    const pasted = muse + "\n[Thinking] keep this";
    expect(fold(muse + "\n" + pasted).slice(2)).toEqual([{ type: "text", content: pasted }]);
  });

  it("folds the leading block and keeps the typed request as text", () => {
    expect(fold(`${instructions}\n\n${request("Fix the flaky test")}`)).toEqual([
      { type: "xml-fold", label: "t3_code_instructions", content: instructionsBody },
      { type: "text", content: request("Fix the flaky test") },
    ]);
  });

  it.each([
    ["on the next lines", "\n\n"],
    ["on the same line", " "],
  ])("folds the blocks that end the message after the request %s", (_, gap) => {
    expect(fold(`${instructions}\n\n${request("Fix it")}${gap}${tail}`)).toEqual([
      { type: "xml-fold", label: "t3_code_instructions", content: instructionsBody },
      { type: "text", content: request("Fix it") },
      { type: "xml-fold", label: "runtime_info", content: "harness" },
      { type: "xml-fold", label: "pull_request_linking", content: "links" },
    ]);
  });

  it("folds the leading pair when the typed text follows the last closing tag on its line", () => {
    expect(fold(`${muse}Review the change.`)).toEqual([
      { type: "xml-fold", label: "runtime_info", content: "harness" },
      { type: "xml-fold", label: "pull_request_linking", content: "links" },
      { type: "text", content: "Review the change." },
    ]);
  });

  it("folds the leading pair when the typed text starts on the next line", () => {
    expect(fold(`${muse}\nReview the change.`)).toEqual([
      { type: "xml-fold", label: "runtime_info", content: "harness" },
      { type: "xml-fold", label: "pull_request_linking", content: "links" },
      { type: "text", content: "Review the change." },
    ]);
  });

  it.each([
    ["the pair with text after it", `${tail}\nmore typed text`],
    [
      "the pair reversed",
      "<pull_request_linking>\nlinks\n</pull_request_linking>\n\n<runtime_info>harness</runtime_info>",
    ],
    ["half of the pair", "<runtime_info>harness</runtime_info>"],
    ["a question", "Why was this injected?"],
  ])("leaves a whole message as text when %s follows the request", (_, after) => {
    const text = `${instructions}\n\n${request("Fix it")}\n\n${after}`;
    expect(folds(text)).toEqual([]);
  });

  it("leaves a trailing pair after a request with no instructions block as text", () => {
    expect(folds(`${request("Fix it")}\n\n${tail}`)).toEqual([]);
  });

  it("keeps a second pair typed after the leading pair's text as text", () => {
    const typed = `Compare this:\n${muse}`;
    expect(folds(`${muse}${typed}`)).toHaveLength(2);
    expect(fold(`${muse}${typed}`).at(-1)).toEqual({ type: "text", content: typed });
  });

  it("keeps a tag typed right after the leading pair as text", () => {
    const typed = "<runtime_info>my example</runtime_info> is the tag.";
    expect(fold(`${muse}${typed}`).at(-1)).toEqual({ type: "text", content: typed });
    expect(folds(`${muse}${typed}`)).toHaveLength(2);
  });

  it.each([
    ["a lone opener", "<runtime_info>\nKeep this sentence visible.", "Keep this sentence visible."],
    ["a complete element", "<runtime_info>my example</runtime_info>\nKeep this.", "my example"],
    ["an unclosed fence", "```sql\nselect 1;", "select 1;"],
    ["an unclosed fence that a later fence could close", "```\nfirst", "first"],
    ["a fence holding backticks", "```literal```\n`a", "literal"],
    ["a thinking marker", "Why does [Thinking] appear?", "appear?"],
    ["a quoted closing tag", "Explain </user_request> here", "Explain"],
  ])("never folds or spans %s inside the typed request", (_, body, kept) => {
    const tailWithFence =
      "<runtime_info>Use\n```\npwd\n```</runtime_info>\n\n<pull_request_linking>\nlinks\n</pull_request_linking>";
    const text = `${instructions}\n\n${request(body)}\n${tailWithFence}`;
    expect(folds(text).map((segment) => segment.label)).toEqual([
      "t3_code_instructions",
      "runtime_info",
      "pull_request_linking",
    ]);
    const unfolded = fold(text).filter((segment) => segment.type !== "xml-fold");
    expect(unfolded.map((segment) => segment.content).join("\n")).toContain(kept);
    expect(unfolded.map((segment) => segment.content).join("\n")).not.toMatch(
      /harness|pwd|links|Interaction mode/,
    );
  });

  it.each([
    ["a fence", "```xml\n<runtime_info>x</runtime_info>\n```"],
    ["inline code", "\\` literal `a\n<runtime_info>x</runtime_info>\nb`"],
    ["prose", "Here is the tag:\n<runtime_info>x</runtime_info>"],
    ["indentation", "    <t3_code_instructions>example</t3_code_instructions>"],
    ["a lone runtime element", "<runtime_info>example</runtime_info> is the tag to change."],
    [
      "a quoted closing tag",
      "Explain </user_request>\n<runtime_info>x</runtime_info>\n\n<pull_request_linking>y</pull_request_linking>",
    ],
    ["an unclosed block", "<t3_code_instructions>\nno end"],
    [
      "a pasted turn whose follow-up names the closing tag",
      "<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n<user_request>\nFix it\n</user_request>\nExplain the last tag </user_request>",
    ],
    [
      "a pasted turn whose follow-up ends with the closing tag on its own line",
      "<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n<user_request>\nFix it\n</user_request>\nExplain this last tag:\n</user_request>",
    ],
    [
      "a request opener with text on its line",
      "<t3_code_instructions>\nMy example rule\n</t3_code_instructions>\n\n<user_request>Explain the rule above.\n</user_request>",
    ],
    [
      "an indented request",
      "<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n    <user_request>\nFix it\n</user_request>",
    ],
    [
      "a request that never closes",
      "<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n<user_request>\nFix it",
    ],
    [
      "a newline",
      "\n<t3_code_instructions>\nrules\n</t3_code_instructions>\n\n<user_request>\nFix it\n</user_request>",
    ],
    [
      "a byte order mark",
      "\uFEFF<runtime_info>a</runtime_info>\n\n<pull_request_linking>b</pull_request_linking>Hi",
    ],
    [
      "a block with no request after it",
      "<t3_code_instructions>my example</t3_code_instructions>\nPlease explain this element.",
    ],
    ["an unlisted tag", "<rules>\nbody\n</rules>"],
  ])("leaves a message that starts with %s unfolded", (_, content) => {
    expect(folds(content)).toEqual([]);
  });

  it("adds no empty text between or after folds", () => {
    const pair = "<runtime_info>a</runtime_info> <pull_request_linking>b</pull_request_linking>";
    expect(fold(`${pair}Hi`).map((segment) => segment.type)).toEqual([
      "xml-fold",
      "xml-fold",
      "text",
    ]);
    const onlyFolds = makeMsg({ role: "user", content: `${pair}\n  ` });
    expect(hasVisibleSegments(onlyFolds, (type) => type === "user")).toBe(false);
  });

  it("folds a trailing pair that quotes the request's closing tag at a line start", () => {
    const quoting =
      "<runtime_info>\nsee\n</user_request>\n</runtime_info>\n\n<pull_request_linking>\nlinks\n</pull_request_linking>";
    expect(
      folds(`${instructions}\n\n${request("Fix it")}\n\n${quoting}`).map(
        (segment) => segment.label,
      ),
    ).toEqual(["t3_code_instructions", "runtime_info", "pull_request_linking"]);
  });

  it("strips CRLF line breaks around a folded body in every layout", () => {
    const head =
      "<t3_code_instructions>\r\nrules\r\n</t3_code_instructions>\r\n\r\n<user_request>\r\nx\r\n</user_request>";
    const crlfPair =
      "<runtime_info>\r\nharness\r\n</runtime_info>\r\n\r\n<pull_request_linking>\r\nlinks\r\n</pull_request_linking>";
    const contents = (text: string) => folds(text).map((segment) => segment.content);
    expect(contents(head)).toEqual(["rules"]);
    expect(contents(`${head}\r\n\r\n${crlfPair}`)).toEqual(["rules", "harness", "links"]);
    expect(contents(`${crlfPair}Review it`)).toEqual(["harness", "links"]);
  });

  it("folds a real turn whose request quotes a line-start closing tag before the trailing pair", () => {
    const body = "Look at this:\n```xml\n</user_request>\n```";
    const text = `${instructions}\n\n${request(body)}\n\n${tail}`;
    expect(folds(text).map((segment) => segment.label)).toEqual([
      "t3_code_instructions",
      "runtime_info",
      "pull_request_linking",
    ]);
    expect(fold(text).find((segment) => segment.type === "code")?.content).toBe(
      "</user_request>\n",
    );
  });

  it("keeps a follow-up typed after a fenced envelope example visible", () => {
    const body = "```xml\n</user_request>\n<runtime_info>\n```\nKeep my follow-up visible.";
    const text = `${instructions}\n\n${request(body)}\n\n${tail}`;
    const unfolded = fold(text).filter((segment) => segment.type !== "xml-fold");
    expect(unfolded.map((segment) => segment.content).join("\n")).toContain(
      "Keep my follow-up visible.",
    );
  });

  it("leaves an Antigravity turn whose request quotes a line-start closing tag as text", () => {
    expect(folds(`${instructions}\n\n${request("Quote:\n</user_request>\nend")}`)).toEqual([]);
  });

  it("keeps a marker inside a fold from pairing with text after it", () => {
    const text =
      "<t3_code_instructions>\nMention [Thinking] here\n</t3_code_instructions>\n\n<user_request>\n```ts\nconst answer = 42;\n```\n\nWhy did [/Thinking] fail?\n</user_request>";
    expect(fold(text).map((segment) => segment.type)).toEqual(["xml-fold", "text", "code", "text"]);
  });

  it("caches folded and unfolded parses of one message apart", () => {
    const id = 990001;
    const text = `${instructions}\n\n${request("Fix it")}`;
    expect(parseContent(text, false, id, text.length, false)[0]?.type).toBe("text");
    expect(parseContent(text, false, id, text.length, true)[0]?.type).toBe("xml-fold");
  });

  it.each([
    ["indentation", "    const a = 1;\n    const b = 2;"],
    ["quoted request tags", request("quoted")],
  ])("keeps %s in the text sent with Muse blocks", (_, typed) => {
    expect(splitHarnessFolds(`${muse}\n\n${typed}\n`).text).toBe(typed);
  });

  it("folds nothing unless asked, as for assistant messages", () => {
    const text = `${instructions}\n\n${request("Fix it")}`;
    expect(parseContent(text).some((segment) => segment.type === "xml-fold")).toBe(false);
  });

  it("shows a user turn's folds only while both the user and system filters are on", () => {
    const onlyFolds = makeMsg({ role: "user", content: muse });
    expect(hasVisibleSegments(onlyFolds, (type) => type === "system" || type === "user")).toBe(
      true,
    );
    expect(hasVisibleSegments(onlyFolds, (type) => type === "system")).toBe(false);
    expect(hasVisibleSegments(onlyFolds, (type) => type === "user")).toBe(false);
    const content = `${instructions}\n\n${request("Fix it")}`;
    const assistant = makeMsg({ role: "assistant", content });
    expect(hasVisibleSegments(assistant, (type) => type === "system")).toBe(false);
    expect(hasVisibleSegments(assistant, (type) => type === "assistant")).toBe(true);
  });
});

describe("parseContent - thinking blocks", () => {
  it("separates thinking from following text at blank line", () => {
    const text = "[Thinking]\nsome thoughts\n\nHere is my response";
    const segments = parseContent(text, false);
    expect(segments).toHaveLength(2);
    expect(segments[0]).toMatchObject({
      type: "thinking",
      content: "some thoughts",
    });
    expect(segments[1]).toMatchObject({
      type: "text",
      content: "Here is my response",
    });
  });

  it("merges consecutive thinking blocks into one", () => {
    const text = "[Thinking]\nfirst thought\n[Thinking]\nsecond thought";
    const segments = parseContent(text, false);
    const thinking = segments.filter((s) => s.type === "thinking");
    expect(thinking).toHaveLength(1);
    expect(thinking[0]!.content).toContain("first thought");
    expect(thinking[0]!.content).toContain("second thought");
  });

  it("does not merge thinking blocks separated by text", () => {
    const text = "[Thinking]\nthought one\n\nSome text\n[Thinking]\nthought two";
    const segments = parseContent(text, false);
    const thinking = segments.filter((s) => s.type === "thinking");
    expect(thinking).toHaveLength(2);
  });

  it("shows response text when thinking is stripped", () => {
    const text = "[Thinking]\nanalysis\n\nThe answer is 42.";
    const segments = parseContent(text, false);
    const textSegs = segments.filter((s) => s.type === "text");
    expect(textSegs).toHaveLength(1);
    expect(textSegs[0]!.content).toBe("The answer is 42.");
  });

  it("keeps all reasoning after a fenced thinking example", () => {
    const text = "~~~\n[Thinking]\n~~~\n[Thinking]\nfirst\n\nsecond\n[/Thinking]\nReply";
    expect(parseContent(text)).toMatchObject([
      { type: "code", content: "[Thinking]\n" },
      { type: "thinking", content: "first\n\nsecond" },
      { type: "text", content: "\nReply" },
    ]);
  });

  it("uses [/Thinking] end marker to delimit content", () => {
    const text = "[Thinking]\nmy thoughts\n[/Thinking]\n\nResponse text";
    const segments = parseContent(text, false);
    expect(segments).toHaveLength(2);
    expect(segments[0]).toMatchObject({
      type: "thinking",
      content: "my thoughts",
    });
    expect(segments[1]).toMatchObject({
      type: "text",
      content: "Response text",
    });
  });

  it("handles end marker with no blank line before text", () => {
    const text =
      "[Thinking]\nthoughts\n[/Thinking]\n" + "[Thinking]\nmore\n[/Thinking]\n\nResponse";
    const segments = parseContent(text, false);
    const thinking = segments.filter((s) => s.type === "thinking");
    expect(thinking).toHaveLength(1);
    expect(thinking[0]!.content).toContain("thoughts");
    expect(thinking[0]!.content).toContain("more");
    const textSegs = segments.filter((s) => s.type === "text");
    expect(textSegs).toHaveLength(1);
    expect(textSegs[0]!.content).toBe("Response");
  });

  it("preserves blank lines inside marked thinking block", () => {
    const text = "[Thinking]\npara1\n\npara2\n[/Thinking]";
    const segments = parseContent(text, false);
    expect(segments).toHaveLength(1);
    expect(segments[0]!.type).toBe("thinking");
    expect(segments[0]!.content).toContain("para1");
    expect(segments[0]!.content).toContain("para2");
  });

  it("preserves bracket lines inside marked thinking", () => {
    const text = "[Thinking]\nI see [Read: foo] in the code\n" + "[/Thinking]\n\nResponse";
    const segments = parseContent(text, false);
    const thinking = segments.filter((s) => s.type === "thinking");
    expect(thinking).toHaveLength(1);
    expect(thinking[0]!.content).toContain("[Read: foo]");
    const textSegs = segments.filter((s) => s.type === "text");
    expect(textSegs).toHaveLength(1);
    expect(textSegs[0]!.content).toBe("Response");
  });
});

describe("parseContent - inline code spans", () => {
  it("does not match [Thinking] inside backtick code span", () => {
    const text = "handling of `[Thinking]`, `[Tool call]`, `[Tool result]`.";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
    expect(segments[0]!.content).toContain("`[Thinking]`");
  });

  it("does not match [Bash] inside backtick code span", () => {
    const text = "Run `[Bash]` to execute commands.";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
    expect(segments[0]!.content).toContain("`[Bash]`");
  });

  it("still matches real markers outside code spans", () => {
    const text = "Mentioned `[Thinking]` in docs.\n[Bash]\n$ echo hi";
    const segments = parseContent(text, true);
    const types = segments.map((s) => s.type);
    expect(types).toContain("text");
    expect(types).toContain("tool");
    expect(types).not.toContain("thinking");
  });

  it("handles double-backtick code spans", () => {
    const text = "Use ``[Thinking]`` as a marker.";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
  });

  it("handles double-backtick span containing single backtick", () => {
    const text = "Example: `` `[Thinking]` `` in docs.";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
  });

  it("handles triple-backtick inline span", () => {
    const text = "Use ``` [Bash] ``` as inline code.";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
  });

  it("handles triple-backtick inline span at line start", () => {
    const text = "``` [Bash] ```\nnext line";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
  });

  it("does not confuse fenced code blocks with inline spans", () => {
    const text = "```sh\necho [Bash]\n```\n\n[Bash]\n$ echo real";
    const segments = parseContent(text, true);
    const types = segments.map((s) => s.type);
    expect(types).toContain("code");
    expect(types).toContain("tool");
  });

  it("continues scanning after unmatched backtick run", () => {
    const text = "Some `` unmatched double then `[Thinking]` single";
    const segments = parseContent(text, true);
    expect(segments.every((s) => s.type === "text")).toBe(true);
    expect(segments[0]!.content).toContain("`[Thinking]`");
  });
});

describe("isToolOnly", () => {
  it("returns false for user messages", () => {
    const msg = makeMsg({ role: "user", content: "[Bash]\nhi" });
    expect(isToolOnly(msg)).toBe(false);
  });

  it("returns false for assistant without tool use", () => {
    const msg = makeMsg({ content: "just text" });
    expect(isToolOnly(msg)).toBe(false);
  });

  it("returns true when content is only tool blocks", () => {
    const msg = makeMsg({
      has_tool_use: true,
      content: "[Bash]\necho hi",
    });
    expect(isToolOnly(msg)).toBe(true);
  });

  it("returns true for multiple tool blocks", () => {
    const msg = makeMsg({
      has_tool_use: true,
      content: "[Read]\nfile.ts\n\n[Edit]\nchanges",
    });
    expect(isToolOnly(msg)).toBe(true);
  });

  it("returns false for plain text assistant messages", () => {
    const msg = makeMsg({ content: "Hello, how can I help?" });
    expect(isToolOnly(msg)).toBe(false);
  });

  it("returns false when text remains after stripping", () => {
    const msg = makeMsg({
      has_tool_use: true,
      content: "Some explanation\n[Bash]\necho hi",
    });
    expect(isToolOnly(msg)).toBe(false);
  });

  it("ignores thinking blocks when checking tool-only", () => {
    const msg = makeMsg({
      has_tool_use: true,
      content: "[Thinking]\nhmm\n[Bash]\necho hi",
    });
    expect(isToolOnly(msg)).toBe(true);
  });

  it("treats codex markers as tool-only content", () => {
    const msg = makeMsg({
      has_tool_use: true,
      content: "[exec_command]\n$ pwd",
    });
    expect(isToolOnly(msg)).toBe(true);
  });
});

describe("parseContent - hasToolUse flag", () => {
  it("skips tool blocks when hasToolUse is false", () => {
    const text = "Some text mentioning [Read: main.go] in prose";
    const segments = parseContent(text, false);
    expect(segments.every((s) => s.type !== "tool")).toBe(true);
    expect(segments[0]!.content).toContain("[Read: main.go]");
  });

  it("still parses thinking blocks when hasToolUse is false", () => {
    const text = "[Thinking]\nsome thoughts\n\n[Read: main.go] in text";
    const segments = parseContent(text, false);
    expect(segments[0]!.type).toBe("thinking");
    // The [Read: ...] should be plain text, not a tool block
    const textSegs = segments.filter((s) => s.type === "text");
    expect(textSegs.some((s) => s.content.includes("[Read: main.go]"))).toBe(true);
  });

  it("still parses code blocks when hasToolUse is false", () => {
    const text = "```js\nconst x = 1\n```\n\n[Bash]\necho hi";
    const segments = parseContent(text, false);
    expect(segments[0]!.type).toBe("code");
    // [Bash] should be plain text
    const textSegs = segments.filter((s) => s.type === "text");
    expect(textSegs.some((s) => s.content.includes("[Bash]"))).toBe(true);
  });

  it("parses tool blocks normally when hasToolUse is true (default)", () => {
    const segments = parseContent("[Bash]\n$ echo hi");
    expect(segments[0]!.type).toBe("tool");
  });

  it.each(["Find: *.[ch]", "Read: app/[id]/page.tsx"])("keeps brackets in %s", (tool) => {
    expect(parseContent(`[${tool}]\noutput`)).toMatchObject([
      { type: "tool", label: tool.replace(":", " :"), content: "output" },
    ]);
  });

  it("does not cross-contaminate cache between modes", () => {
    const text = "[Read: file.txt]\nsome output";
    // Parse with tools first — should produce a tool segment
    const withTools = parseContent(text, true);
    expect(withTools[0]!.type).toBe("tool");
    // Parse same text without tools — should be plain text
    const noTools = parseContent(text, false);
    expect(noTools.every((s) => s.type !== "tool")).toBe(true);
    // Reverse order: parse without tools first
    const text2 = "[Edit: other.go]\nreplacement";
    const noTools2 = parseContent(text2, false);
    expect(noTools2.every((s) => s.type !== "tool")).toBe(true);
    const withTools2 = parseContent(text2, true);
    expect(withTools2[0]!.type).toBe("tool");
  });
});

describe("parseContent - Skill tool", () => {
  it("recognizes Skill as a tool block", () => {
    const segments = parseContent("[Skill: superpowers:brainstorming]\nprompt text");
    expect(segments[0]).toEqual({
      type: "tool",
      content: "prompt text",
      label: "Skill : superpowers:brainstorming",
    });
  });

  it("treats Skill-only content as tool-only", () => {
    const msg = makeMsg({
      has_tool_use: true,
      content: "[Skill: commit]\ndo the thing",
    });
    expect(isToolOnly(msg)).toBe(true);
  });
});

describe("parseContent - TaskCreate/TaskUpdate/SendMessage tools", () => {
  it("recognizes TaskCreate as a tool block", () => {
    const segments = parseContent("[TaskCreate: Fix bug]");
    expect(segments[0]!.type).toBe("tool");
    expect(segments[0]!.label).toBe("TaskCreate : Fix bug");
  });

  it("recognizes TaskUpdate as a tool block", () => {
    const segments = parseContent("[TaskUpdate: #5 completed]");
    expect(segments[0]!.type).toBe("tool");
  });

  it("recognizes TaskGet as a tool block", () => {
    const segments = parseContent("[TaskGet: #3]");
    expect(segments[0]!.type).toBe("tool");
    expect(segments[0]!.label).toBe("TaskGet : #3");
  });

  it("recognizes TaskList as a tool block", () => {
    const segments = parseContent("[TaskList]");
    expect(segments[0]!.type).toBe("tool");
    expect(segments[0]!.label).toBe("TaskList");
  });

  it("recognizes SendMessage as a tool block", () => {
    const segments = parseContent("[SendMessage: message to researcher]");
    expect(segments[0]!.type).toBe("tool");
    expect(segments[0]!.label).toBe("SendMessage : message to researcher");
  });
});

describe("enrichSegments", () => {
  it("returns segments unchanged when no tool_calls", () => {
    const segments = parseContent("[Bash]\n$ echo hi");
    const result = enrichSegments(segments);
    expect(result).toBe(segments);
  });

  it("returns segments unchanged for empty tool_calls", () => {
    const segments = parseContent("[Bash]\n$ echo hi");
    const result = enrichSegments(segments, []);
    expect(result).toBe(segments);
  });

  it("attaches toolCall to matching tool segment", () => {
    const segments = parseContent("[Bash]\n$ echo hi");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "Bash",
      category: "Bash",
      input_json: '{"command":"echo hi","description":""}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.toolCall).toBe(tc);
  });

  it("replaces truncated Bash content with full command", () => {
    // Simulate the \n\n truncation: regex stops at blank line
    const content =
      "[Bash: Create commit]\n$ git commit -m \"$(cat <<'EOF')\n   Commit message here.";
    const orphaned = '\n\n   Co-Authored-By: Claude <noreply@anthropic.com>\n   EOF\n   )"';
    const segments = parseContent(content + orphaned);

    const fullCommand =
      "git commit -m \"$(cat <<'EOF')\n   Commit message here.\n\n   Co-Authored-By: Claude <noreply@anthropic.com>\n   EOF\n   )\"";
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "Bash",
      category: "Bash",
      input_json: JSON.stringify({
        command: fullCommand,
        description: "Create commit",
      }),
    };

    const result = enrichSegments(segments, [tc]);
    // Should have the full command as content
    expect(result[0]!.content).toBe(`$ ${fullCommand}`);
    // Orphaned text should be absorbed
    const textSegments = result.filter((s) => s.type === "text");
    for (const ts of textSegments) {
      // No orphaned fragment from the command should remain
      expect(ts.content).not.toContain("Co-Authored-By");
    }
  });

  it("replaces truncated Codex Bash content with full cmd", () => {
    const firstLine = "cat > file.toml <<'EOF'";
    const fullCmd = `${firstLine}\n[package]\nname = "foo"\nEOF`;
    // Backend truncates to first line; regex sees [Bash]\n$ first-line
    const segments = parseContent(`[exec_command]\n$ ${firstLine}`);

    const tc: ToolCall = {
      call_index: 0,
      tool_name: "exec_command",
      category: "Bash",
      input_json: JSON.stringify({ cmd: fullCmd }),
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe(`$ ${fullCmd}`);
    expect(result[0]!.toolCall).toBe(tc);
  });

  it("does not replace single-line Bash content", () => {
    const segments = parseContent("[Bash]\n$ echo hi");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "Bash",
      category: "Bash",
      input_json: '{"command":"echo hi"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe("$ echo hi");
  });

  it("attaches toolCall to Task segment", () => {
    const segments = parseContent("[Task: run tests (type)]\n");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "Task",
      category: "Task",
      input_json: JSON.stringify({
        prompt: "Run all unit tests and report failures",
        subagent_type: "test-runner",
        description: "run tests",
      }),
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.toolCall).toBe(tc);
  });

  it("matches multiple tool calls in order", () => {
    const segments = parseContent("[Read /foo.ts]\ncontents\n[Edit /foo.ts]\nchanges");
    const tc1: ToolCall = {
      call_index: 0,
      tool_name: "Read",
      category: "Read",
      input_json: '{"file_path":"/foo.ts"}',
    };
    const tc2: ToolCall = {
      call_index: 1,
      tool_name: "Edit",
      category: "Edit",
      input_json: '{"file_path":"/foo.ts"}',
    };
    const result = enrichSegments(segments, [tc1, tc2]);
    expect(result[0]!.toolCall).toBe(tc1);
    expect(result[1]!.toolCall).toBe(tc2);
  });

  it("skips non-tool segments when matching", () => {
    const segments = parseContent("Some text\n[Bash]\n$ echo hi");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "Bash",
      category: "Bash",
      input_json: '{"command":"echo hi"}',
    };
    const result = enrichSegments(segments, [tc]);
    // Text segment stays unchanged
    expect(result[0]!.type).toBe("text");
    expect(result[0]!.toolCall).toBeUndefined();
    // Tool segment gets the toolCall
    expect(result[1]!.toolCall).toBe(tc);
  });

  it("appends remaining tool_calls when more exist than tool segments", () => {
    const segments = parseContent("[Bash]\n$ echo hi");
    const tc1: ToolCall = {
      call_index: 0,
      tool_name: "Bash",
      category: "Bash",
      input_json: '{"command":"echo hi"}',
    };
    const tc2: ToolCall = { call_index: 1, tool_name: "Read", category: "Read" };
    const result = enrichSegments(segments, [tc1, tc2]);
    expect(result[0]!.toolCall).toBe(tc1);
    expect(result).toHaveLength(2);
    expect(result[1]!.toolCall).toBe(tc2);
    expect(result[1]!.type).toBe("tool");
  });

  it("creates tool segments from structured tool_calls when no text markers exist (pi/omp style)", () => {
    // Pi/omp sessions: content is plain text, tool calls are structured JSON
    const segments = parseContent("I'll read the file.");
    const tc1: ToolCall = {
      call_index: 0,
      tool_name: "read",
      category: "Read",
      input_json: '{"path":"/foo.ts"}',
    };
    const tc2: ToolCall = {
      call_index: 1,
      tool_name: "write",
      category: "Write",
      input_json: '{"path":"/bar.ts","content":"x"}',
    };
    const result = enrichSegments(segments, [tc1, tc2]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(2);
    expect(toolSegs[0]!.toolCall).toBe(tc1);
    expect(toolSegs[0]!.label).toBe("Read");
    expect(toolSegs[1]!.toolCall).toBe(tc2);
    expect(toolSegs[1]!.label).toBe("Write");
  });

  it("creates tool segments from structured tool_calls when content is empty (pi/omp tool-only message)", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "bash",
      category: "Bash",
      input_json: '{"command":"ls"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result).toHaveLength(1);
    expect(result[0]!.type).toBe("tool");
    expect(result[0]!.toolCall).toBe(tc);
    expect(result[0]!.label).toBe("Bash");
  });
});

describe("enrichSegments - pi tool aliasing", () => {
  function makeStructuredSegments(toolCalls: ToolCall[]): ReturnType<typeof enrichSegments> {
    // Pi sessions have plain text content; tool calls come from structured JSON
    const segments = parseContent("I'll work on the file.");
    return enrichSegments(segments, toolCalls);
  }

  it("aliases str_replace to Edit label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "str_replace",
      category: "Edit",
      input_json: '{"path":"/src/app.ts","old_string":"x","new_string":"y"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Edit");
  });

  it("aliases run_command to Bash label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "run_command",
      category: "Bash",
      input_json: '{"command":"npm test"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Bash");
  });

  it("aliases create_file to Write label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "create_file",
      category: "Write",
      input_json: '{"path":"/src/new.ts","content":"export const x = 1;"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Write");
  });

  it("aliases read_file to Read label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "read_file",
      category: "Read",
      input_json: '{"path":"/src/app.ts"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Read");
  });

  it("expands multi-line run_command to $ command format", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "run_command",
      category: "Bash",
      input_json: JSON.stringify({ command: "line1\nline2" }),
    };
    const result = enrichSegments(segments, [tc]);
    expect(result).toHaveLength(1);
    expect(result[0]!.content).toBe("$ line1\nline2");
  });

  it("expands single-line run_command to $ command format", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "run_command",
      category: "Bash",
      input_json: JSON.stringify({ command: "mkdir -p dist" }),
    };
    const result = enrichSegments(segments, [tc]);
    expect(result).toHaveLength(1);
    expect(result[0]!.content).toBe("$ mkdir -p dist");
  });

  it("sets empty content for non-Bash pi tools so ToolBlock uses fallbackContent", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "str_replace",
      category: "Edit",
      input_json: '{"path":"/src/app.ts","old_str":"x","new_str":"y"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs[0]!.content).toBe("");
  });
});

describe("enrichSegments - pi lowercase native tool aliases", () => {
  function makeStructuredSegments(toolCalls: ToolCall[]): ReturnType<typeof enrichSegments> {
    const segments = parseContent("Working on files.");
    return enrichSegments(segments, toolCalls);
  }

  it("aliases lowercase bash to Bash label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "bash",
      category: "Bash",
      input_json: '{"command":"ls -la","agent__intent":"List files"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Bash");
  });

  it("aliases lowercase read to Read label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "read",
      category: "Read",
      input_json: '{"path":"/src/app.ts"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Read");
  });

  it("aliases lowercase write to Write label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "write",
      category: "Write",
      input_json: '{"path":"/src/new.ts","content":"x"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Write");
  });

  it("aliases lowercase edit to Edit label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "edit",
      category: "Edit",
      input_json: '{"path":"/src/app.ts","edits":[]}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Edit");
  });

  it("aliases lowercase grep to Grep label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "grep",
      category: "Grep",
      input_json: '{"pattern":"TODO","path":"/src"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Grep");
  });

  it("aliases lowercase glob to Glob label", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "glob",
      category: "Glob",
      input_json: '{"pattern":"**/*.ts"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Glob");
  });

  it("aliases find to Read label and extracts pattern preview", () => {
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "find",
      category: "Read",
      input_json: '{"pattern":"*.go"}',
    };
    const result = makeStructuredSegments([tc]);
    const toolSegs = result.filter((s) => s.type === "tool");
    expect(toolSegs).toHaveLength(1);
    expect(toolSegs[0]!.label).toBe("Read");
    expect(toolSegs[0]!.content).toBe("*.go");
  });

  it("expands lowercase bash command to $ format", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "bash",
      category: "Bash",
      input_json: '{"command":"npm test","agent__intent":"Run tests"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe("$ npm test");
  });

  it("expands multi-line lowercase bash to $ format", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "bash",
      category: "Bash",
      input_json: JSON.stringify({ command: "git commit -m \"$(cat <<'EOF')\nMessage\nEOF\n)\"" }),
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toContain("$ git commit");
  });
});

describe("enrichSegments - Read path preview", () => {
  it("sets content to file path for lowercase read tool", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "read",
      category: "Read",
      input_json: '{"path":"/src/auth.go","agent__intent":"Reading auth module"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe("/src/auth.go");
  });

  it("sets content to file path for read_file tool", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "read_file",
      category: "Read",
      input_json: '{"path":"/src/main.go"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe("/src/main.go");
  });

  it("prefers path over file_path for read tool (pi field name)", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "read",
      category: "Read",
      input_json: '{"path":"/src/app.ts","file_path":"/src/other.ts"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe("/src/app.ts");
  });

  it("leaves content empty for read tool with no path", () => {
    const segments = parseContent("");
    const tc: ToolCall = {
      call_index: 0,
      tool_name: "read",
      category: "Read",
      input_json: '{"agent__intent":"reading something"}',
    };
    const result = enrichSegments(segments, [tc]);
    expect(result[0]!.content).toBe("");
  });
});

describe("parseContent + enrichSegments segment typing pipeline", () => {
  it("produces all four segment types from mixed content", () => {
    const text =
      "[Thinking]\nhmm\n[/Thinking]\n\n" +
      "Here is my analysis.\n\n" +
      "```ts\nconst x = 1;\n```\n\n" +
      "[Bash]\n$ echo done";
    const segs = parseContent(text, true);
    const types = segs.map((s) => s.type);
    expect(types).toContain("thinking");
    expect(types).toContain("text");
    expect(types).toContain("code");
    expect(types).toContain("tool");
  });
});

describe("hasVisibleSegments", () => {
  /** Helper: create a visibility predicate from a set of visible types */
  function visibilityFrom(visible: Set<string>): (type: string) => boolean {
    return (type: string) => visible.has(type);
  }

  const allBlocksVisible = visibilityFrom(
    new Set(["user", "assistant", "thinking", "tool", "code", "system"]),
  );

  it("boundary card answers to the system filter, not its user role", () => {
    const m = makeMsg({
      role: "user",
      content: "<task-notification>\n<status>completed</status>\n</task-notification>",
      is_system: true,
      source_subtype: "task_notification",
    });
    const noSystem = visibilityFrom(new Set(["user", "assistant", "thinking", "tool", "code"]));
    const noUser = visibilityFrom(new Set(["assistant", "thinking", "tool", "code", "system"]));

    expect(hasVisibleSegments(m, noSystem)).toBe(false);
    expect(hasVisibleSegments(m, noUser)).toBe(true);
  });

  it("skill invocation row answers to the system filter, not its user role", () => {
    const m = makeMsg({
      role: "user",
      content: "[Skill: review]\nReferences are relative to /skills/review.\n[/Skill]",
      is_system: true,
      source_subtype: "skill_invocation",
    });
    const noSystem = visibilityFrom(new Set(["user", "assistant", "thinking", "tool", "code"]));
    const noUser = visibilityFrom(new Set(["assistant", "thinking", "tool", "code", "system"]));

    expect(hasVisibleSegments(m, noSystem)).toBe(false);
    expect(hasVisibleSegments(m, noUser)).toBe(true);
  });

  it("boundary card ignores the filters its body would parse into", () => {
    const body = "```sh\nexit 2\n```";
    const noCode = visibilityFrom(new Set(["user", "assistant", "thinking", "tool", "system"]));
    // Control: with a generic predicate and no MessageList placeholder
    // override, the same code-only body is hidden. The card itself renders a
    // label and a one-line preview, so the code predicate must not reach it.
    const plain = makeMsg({ role: "user", content: body });
    const card = makeMsg({
      role: "user",
      content: body,
      is_system: true,
      source_subtype: "stop_hook",
    });

    expect(hasVisibleSegments(plain, noCode)).toBe(false);
    expect(hasVisibleSegments(card, noCode)).toBe(true);
  });

  it("compact boundary is not governed by the system filter", () => {
    const m = makeMsg({
      role: "user",
      content: "Session summary",
      is_system: true,
      is_compact_boundary: true,
      source_subtype: "compact_boundary",
    });
    const noSystem = visibilityFrom(new Set(["user", "assistant", "thinking", "tool", "code"]));

    expect(hasVisibleSegments(m, noSystem)).toBe(true);
  });

  it("tool-only message hidden when tool filter is off", () => {
    const m = makeMsg({
      content: "[Bash]\n$ echo hi",
      has_tool_use: true,
    });
    const noTool = visibilityFrom(new Set(["user", "assistant", "thinking", "code"]));
    expect(hasVisibleSegments(m, noTool)).toBe(false);
  });

  it("tool-only message visible when tool filter is on", () => {
    const m = makeMsg({
      content: "[Bash]\n$ echo hi",
      has_tool_use: true,
    });
    expect(hasVisibleSegments(m, allBlocksVisible)).toBe(true);
  });

  it("assistant text message hidden when assistant filter is off", () => {
    const m = makeMsg({
      content: "Here is my response.",
    });
    const noAssistant = visibilityFrom(new Set(["user", "thinking", "tool", "code"]));
    expect(hasVisibleSegments(m, noAssistant)).toBe(false);
  });

  it("assistant text hidden but code/tool segments still visible", () => {
    const m = makeMsg({
      content: "Let me explain.\n\n[Bash]\n$ ls",
      has_tool_use: true,
    });
    const noAssistant = visibilityFrom(new Set(["user", "thinking", "tool", "code"]));
    // The tool segment should keep the message visible
    expect(hasVisibleSegments(m, noAssistant)).toBe(true);
  });

  it("thinking-only message hidden when thinking filter is off", () => {
    const m = makeMsg({
      content: "[Thinking]\ndeep thoughts\n[/Thinking]",
      has_thinking: true,
    });
    const noThinking = visibilityFrom(new Set(["user", "assistant", "tool", "code"]));
    expect(hasVisibleSegments(m, noThinking)).toBe(false);
  });

  it("thinking-only message visible when thinking filter is on", () => {
    const m = makeMsg({
      content: "[Thinking]\ndeep thoughts\n[/Thinking]",
      has_thinking: true,
    });
    expect(hasVisibleSegments(m, allBlocksVisible)).toBe(true);
  });

  it("message with mixed segments (text + tool) partially visible when only tool hidden", () => {
    const m = makeMsg({
      content: "Let me check.\n\n[Bash]\n$ ls",
      has_tool_use: true,
    });
    const noTool = visibilityFrom(new Set(["user", "assistant", "thinking", "code"]));
    // Text segment maps to "assistant" which is visible
    expect(hasVisibleSegments(m, noTool)).toBe(true);
  });

  it("message with mixed segments (text + tool) partially visible when only assistant hidden", () => {
    const m = makeMsg({
      content: "Let me check.\n\n[Bash]\n$ ls",
      has_tool_use: true,
    });
    const noAssistant = visibilityFrom(new Set(["user", "thinking", "tool", "code"]));
    // Tool segment is still visible
    expect(hasVisibleSegments(m, noAssistant)).toBe(true);
  });

  it("user message hidden when user filter is off", () => {
    const m = makeMsg({
      role: "user",
      content: "Please help me with this.",
    });
    const noUser = visibilityFrom(new Set(["assistant", "thinking", "tool", "code"]));
    expect(hasVisibleSegments(m, noUser)).toBe(false);
  });

  it("user message visible when user filter is on", () => {
    const m = makeMsg({
      role: "user",
      content: "Please help me with this.",
    });
    expect(hasVisibleSegments(m, allBlocksVisible)).toBe(true);
  });

  it("empty assistant message stays visible when role filter allows", () => {
    const m = makeMsg({
      content: "",
    });
    expect(hasVisibleSegments(m, allBlocksVisible)).toBe(true);
  });

  it("empty assistant message hidden when assistant filter is off", () => {
    const m = makeMsg({
      content: "",
    });
    const noAssistant = visibilityFrom(new Set(["user", "thinking", "tool", "code"]));
    expect(hasVisibleSegments(m, noAssistant)).toBe(false);
  });

  it("empty user message stays visible when user role filter allows", () => {
    const m = makeMsg({
      role: "user",
      content: "",
    });
    const onlyUser = visibilityFrom(new Set(["user"]));
    expect(hasVisibleSegments(m, onlyUser)).toBe(true);
  });

  it("message with thinking + tool visible when either is visible", () => {
    const m = makeMsg({
      content: "[Thinking]\nhmm\n[Bash]\n$ echo hi",
      has_tool_use: true,
      has_thinking: true,
    });
    const onlyThinking = visibilityFrom(new Set(["thinking"]));
    expect(hasVisibleSegments(m, onlyThinking)).toBe(true);
    const onlyTool = visibilityFrom(new Set(["tool"]));
    expect(hasVisibleSegments(m, onlyTool)).toBe(true);
    // In a typed prompt the same marker is the person's own text.
    const prompt = makeMsg({ role: "user", content: "[Thinking]\nwhy this marker?\n[/Thinking]" });
    expect(hasVisibleSegments(prompt, visibilityFrom(new Set(["user"])))).toBe(true);
  });

  it("message with thinking + tool hidden when neither is visible", () => {
    const m = makeMsg({
      content: "[Thinking]\nhmm\n[Bash]\n$ echo hi",
      has_tool_use: true,
      has_thinking: true,
    });
    const noThinkingNoTool = visibilityFrom(new Set(["user", "assistant", "code"]));
    expect(hasVisibleSegments(m, noThinkingNoTool)).toBe(false);
  });

  it("code block message visible when code filter is on", () => {
    const m = makeMsg({
      content: "```js\nconst x = 1;\n```",
    });
    const onlyCode = visibilityFrom(new Set(["code"]));
    expect(hasVisibleSegments(m, onlyCode)).toBe(true);
  });

  it("generic code predicate hides a code-only message without the placeholder override", () => {
    const m = makeMsg({
      content: "```js\nconst x = 1;\n```",
    });
    const noCode = visibilityFrom(new Set(["user", "assistant", "thinking", "tool"]));
    expect(hasVisibleSegments(m, noCode)).toBe(false);
  });

  it("message with text + code visible when only code is visible", () => {
    const m = makeMsg({
      content: "Here is the code:\n\n```ts\nconst x = 1;\n```",
    });
    const onlyCode = visibilityFrom(new Set(["code"]));
    expect(hasVisibleSegments(m, onlyCode)).toBe(true);
  });

  it("everything hidden returns false for all segment types", () => {
    const m = makeMsg({
      content: "Hello\n[Thinking]\nhmm\n[Bash]\n$ ls",
      has_tool_use: true,
      has_thinking: true,
    });
    const nothingVisible = visibilityFrom(new Set<string>());
    expect(hasVisibleSegments(m, nothingVisible)).toBe(false);
  });

  it("skill segment hidden when parent role filter is off", () => {
    const m = makeMsg({
      content: "[Skill: commit]\nRunning commit skill\n[/Skill]",
    });
    const noAssistant = visibilityFrom(new Set(["user", "thinking", "tool", "code"]));
    expect(hasVisibleSegments(m, noAssistant)).toBe(false);
  });

  it("skill segment visible when parent role filter is on", () => {
    const m = makeMsg({
      content: "[Skill: commit]\nRunning commit skill\n[/Skill]",
    });
    expect(hasVisibleSegments(m, allBlocksVisible)).toBe(true);
  });

  it("user skill segment hidden when user filter is off", () => {
    const m = makeMsg({
      role: "user",
      content: "[Skill: commit]\nRunning commit skill\n[/Skill]",
    });
    const noUser = visibilityFrom(new Set(["assistant", "thinking", "tool", "code"]));
    expect(hasVisibleSegments(m, noUser)).toBe(false);
  });

  it("assistant skill visible when role is on but tool filter is off", () => {
    const m = makeMsg({
      content: "[Skill: commit]\nRunning commit skill\n[/Skill]",
    });
    const noTool = visibilityFrom(new Set(["user", "assistant", "thinking", "code"]));
    expect(hasVisibleSegments(m, noTool)).toBe(true);
  });

  it("user skill visible when role is on but tool filter is off", () => {
    const m = makeMsg({
      role: "user",
      content: "[Skill: commit]\nRunning commit skill\n[/Skill]",
    });
    const noTool = visibilityFrom(new Set(["user", "assistant", "thinking", "code"]));
    expect(hasVisibleSegments(m, noTool)).toBe(true);
  });
});

describe("Codex Cloud tool markers", () => {
  // Codex Cloud stores each call's marker as the message text; the tool
  // block renders the call, so no marker may surface as prose.
  it.each([
    ["Bash", "[Bash]\n$ /bin/bash -lc \"python - <<'PY'\nprint(1)\nPY\""],
    ["two-file edit", "[Edit: /workspace/project-a/a.go]\n[Edit: /workspace/project-a/b.go]"],
    ["MCP", "[Tool: mcp__notes__create_note]"],
    ["web search", "[Tool: web_search]\nzstd frames"],
    ["unknown item", "[Other: unknownType]"],
  ])("leaves no prose for a %s marker", (_name, content) => {
    const msg = makeMsg({ content, content_length: content.length, has_tool_use: true });
    expect(isToolOnly(msg)).toBe(true);
    expect(parseContent(content, true).filter((segment) => segment.type !== "tool")).toEqual([]);
  });
});

describe("parseSkillInvocation", () => {
  it("reads the whole body when it contains a literal closing marker", () => {
    const content =
      "[Skill: review]\nUse `[/Skill]` like this:\n\n```\n[/Skill]\n```\n\nDone.\n[/Skill]";
    expect(parseSkillInvocation(content)).toEqual({
      type: "skill",
      label: "review",
      content: "Use `[/Skill]` like this:\n\n```\n[/Skill]\n```\n\nDone.",
    });
  });

  it("returns null for content outside the envelope", () => {
    expect(parseSkillInvocation("plain text")).toBeNull();
    expect(parseSkillInvocation("[Skill: x]\nbody")).toBeNull();
  });
});

describe("parseTypedPrompt", () => {
  const fence = "```sh\nls\n```";
  const picture = "![image](data:image/gif;base64,R0lGODlh)";
  const typed = (text: string) =>
    parseTypedPrompt(text).map((segment) => [segment.type, segment.content]);

  it("keeps a leading line break, trailing spaces, and Markdown as typed", () => {
    const content = "\n  __init__.py `x` # no  ";
    expect(typed(content)).toEqual([["text", content]]);
  });

  it("keeps blank lines typed around a fence and drops the fence's own breaks", () => {
    expect(typed(`a\n\n  ${fence}\n\n  b`)).toEqual([
      ["text", "a\n\n"],
      ["code", "ls\n"],
      ["text", "\n  b"],
    ]);
  });

  it("recognises a fence with CRLF line endings", () => {
    expect(typed("a\r\n```sh\r\nls\r\n```\r\nb")).toEqual([
      ["text", "a\r\n"],
      ["code", "ls\r\n"],
      ["text", "b"],
    ]);
  });

  it("shows a picture after a closed fence and keeps one inside as code", () => {
    expect(typed(`${fence}\n${picture}`)).toEqual([
      ["code", "ls\n"],
      ["images", picture],
    ]);
    expect(typed(`\`\`\`\n${picture}\n\`\`\``)).toEqual([["code", `${picture}\n`]]);
    expect(typed(`\`\`\`\nls\n${picture}`)).toEqual([
      ["text", "```\nls\n"],
      ["images", picture],
    ]);
  });
});

describe("transcript markers", () => {
  it("keeps prose and Bash separate after Grep searches for an opening bracket", () => {
    expect(parseContent("[Grep: \\[]\n\nNext step.\n\n[Bash]\n$ pwd")).toMatchObject([
      { type: "tool", label: "Grep : \\[" },
      { type: "text", content: "Next step." },
      { type: "tool", label: "Bash", content: "$ pwd" },
    ]);
  });

  it.each(["[Grep: [A-Z][a-z]+]", "[Grep: handlers[name](]"])(
    "recognizes %s as a tool",
    (content) => {
      expect(parseContent(content)).toMatchObject([{ type: "tool" }]);
    },
  );

  it.each([
    "[Read [one] and [two]](url)",
    "[Read the guide]: http://example.org",
    "[Findings] keep this.",
    "[Read more][g]",
    "[Read the [beta] guide](url)",
  ])("keeps %s as prose", (content) => {
    expect(parseContent(content)).toEqual([{ type: "text", content }]);
  });

  it("recognizes an escaped bracket in a search pattern", () => {
    expect(parseContent("[Grep: \\](abc)]")).toMatchObject([{ type: "tool" }]);
  });

  it("bounds reasoning after a literal backtick in code", () => {
    const text = "~~~\n`\n~~~\n[Thinking]\n`\n```\n[/Thinking]\n```js\n42\n```";
    expect(parseContent(text).map((s) => s.type)).toEqual(["code", "thinking", "code"]);
  });

  it("recognizes OpenHands TaskTracker", () => {
    expect(parseContent("[TaskTracker]")).toMatchObject([{ type: "tool", label: "TaskTracker" }]);
  });

  it.each([
    ["Thinking", "Thinking"],
    ["Skill: test", "Skill"],
  ])("bounds fences inside %s", (open, close) => {
    const text = `[${open}]\n\`\`\`\n[/${close}]\n[Bash]\n$ pwd\n\n\`\`\`js\n42\n\`\`\``;
    expect(parseContent(text).map((s) => s.type)).toEqual([close.toLowerCase(), "tool", "code"]);
  });

  it("ends Bash at a CRLF blank line before a fence", () => {
    const text = "[Bash]\r\n$ pwd\r\n\r\n~~~txt\r\nexample\r\n~~~\r\nNext.";
    expect(parseContent(text)).toMatchObject([
      { type: "tool", label: "Bash", content: "$ pwd" },
      { type: "code", content: "example\r\n" },
      { type: "text", content: "\nNext." },
    ]);
  });

  it.each(["Read more", "Edit on GitHub", "Task force", "Find: examples"])(
    "keeps the %s link before Bash",
    (caption) => {
      const prose = `[${caption}](https://example.org/guide) explains this.`;
      const msg = makeMsg({
        content: prose + "\n\n[Bash]\n$ pwd",
        has_tool_use: true,
        tool_calls: [
          { call_index: 0, tool_name: "Bash", category: "Bash", input_json: '{"command":"pwd"}' },
        ],
      });
      expect(enrichSegments(parseMessageContent(msg), msg.tool_calls)).toMatchObject([
        { type: "text", content: prose },
        { type: "tool", label: "Bash", toolCall: msg.tool_calls![0] },
      ]);
      expect(hasVisibleSegments(msg, (type) => type === "assistant")).toBe(true);
    },
  );

  it("keeps user thinking markers literal", () => {
    const content = "Note\n[Thinking]\nexample";
    expect(parseMessageContent(makeMsg({ role: "user", content }))).toEqual([
      { type: "text", content },
    ]);
  });

  it.each([
    "```js\r\nconst answer = 42;\r\n```",
    "~~~txt\n[Thinking]\nexample\n[/Thinking]\n~~~",
    "~~~txt\r\n[Bash]\r\n~~~",
  ])("keeps markers in code: %s", (fence) => {
    expect(parseContent(fence + "\r\nNext.")).toMatchObject([
      { type: "code" },
      { type: "text", content: "\nNext." },
    ]);
  });

  it("does not pair inline ticks across fences", () => {
    const content = '```python\nquote = "`"\n```\n\n[Bash]\n$ echo `pwd`';
    expect(parseContent(content)).toMatchObject([
      { type: "code" },
      { type: "tool", label: "Bash" },
    ]);
  });
});

it.each(["\n", "\r\n"])("keeps the fence after multiline inline thinking intact (%j)", (nl) => {
  const prose = ["`example", "[Thinking]`"].join(nl);
  const code = ["[/Thinking]", "[Bash]", ""].join(nl);
  expect(parseContent([prose, "```txt", code + "```"].join(nl))).toMatchObject([
    { type: "text", content: prose },
    { type: "code", content: code },
  ]);
});

it.each([
  ["Thinking", "Thinking"],
  ["Skill: x", "Skill"],
])("keeps the fence after inline %s intact", (open, close) => {
  const text = "`[" + open + "]`\n```txt\n[/" + close + "]\n[Bash]\n```";
  expect(parseContent(text).map((s) => s.type)).toEqual(["text", "code"]);
});
