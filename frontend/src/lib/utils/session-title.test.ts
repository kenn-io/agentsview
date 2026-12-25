import { describe, expect, it } from "vite-plus/test";
import { isCutPreview, parseSessionTitle, titleRunsText } from "./session-title.js";

const text = (value: string, bold = false, italic = false) => ({
  kind: "text",
  text: value,
  bold,
  italic,
});
const code = (value: string) => ({ kind: "code", text: value });
const skill = (token: string) => ({ kind: "skill", token });

describe("parseSessionTitle", () => {
  it.each([
    ["Promise<void>", "Fix the Promise<void> return type"],
    ["__init__.py", "Add __init__.py to the package"],
    ["snake_case", "Rename to snake_case and keep_going"],
    ["2*3*4", "Compute 2*3*4 please"],
    ["a bare $5 amount and $HOME", "Spend $5 and check $HOME"],
    ["a typed path", "/usr is full"],
  ])("keeps %s as typed", (_, input) => {
    expect(parseSessionTitle(input)).toEqual([text(input)]);
  });

  it("keeps bold, italic, and inline code", () => {
    expect(parseSessionTitle("Make **this** _quick_ with `npm test` and ***both***.")).toEqual([
      text("Make "),
      text("this", true),
      text(" "),
      text("quick", false, true),
      text(" with "),
      code("npm test"),
      text(" and "),
      text("both", true, true),
      text("."),
    ]);
  });

  it("drops block markers so every title is the same size", () => {
    expect(
      parseSessionTitle("## Context\n> quoted\n- item one\n1. step\n```ts\nconst x = 1\n```"),
    ).toEqual([text("Context quoted item one step const x = 1")]);
  });

  it("hides tags and comments but keeps the text inside them", () => {
    expect(
      parseSessionTitle(
        '<some_injected_tag kind="x">Review the diff</some_injected_tag> <!-- note --> now',
      ),
    ).toEqual([text("Review the diff note now")]);
  });

  it("keeps tags inside inline code", () => {
    expect(parseSessionTitle("Why does `<div>` break")).toEqual([
      text("Why does "),
      code("<div>"),
      text(" break"),
    ]);
  });

  it("shows only a link's text", () => {
    expect(
      parseSessionTitle("Read [the docs](https://example.com/a) and <https://example.com>"),
    ).toEqual([text("Read the docs and https://example.com")]);
  });

  it("turns Codex skill tokens anywhere in the title into chips", () => {
    expect(parseSessionTitle("Please run $review then $acme:deploy-app.")).toEqual([
      text("Please run "),
      skill("$review"),
      text(" then "),
      skill("$acme:deploy-app"),
      text("."),
    ]);
  });

  it("turns a Claude Code command envelope into a chip with its arguments", () => {
    expect(
      parseSessionTitle(
        "<command-message>review-pr</command-message>\n<command-name>/review-pr</command-name>\n<command-args>PR **42** now</command-args>",
      ),
    ).toEqual([skill("/review-pr"), text(" PR "), text("42", true), text(" now")]);
  });

  it("keeps command arguments the cut left unclosed", () => {
    const input = "<command-name>/fix</command-name> <command-args>the flaky login test in ci...";
    expect(parseSessionTitle(input, { cut: true })).toEqual([
      skill("/fix"),
      text(" the flaky login test in…"),
    ]);
  });

  it("ends a cut preview at its last whole word and drops stray openers", () => {
    expect(parseSessionTitle("Please **fix the [broken thing in partic...", { cut: true })).toEqual(
      [text("Please fix the broken thing in…")],
    );
  });

  it("drops a tag the cut left half written", () => {
    expect(parseSessionTitle("Summarize this <context source=...", { cut: true })).toEqual([
      text("Summarize this…"),
    ]);
  });

  it("keeps unmatched delimiters as typed when the preview is whole", () => {
    expect(parseSessionTitle("Is **this a bug")).toEqual([text("Is **this a bug")]);
  });

  it("finishes a linked image and keeps its label", () => {
    expect(parseSessionTitle("See [![CI](badge.svg)](build) status")).toEqual([
      text("See CI status"),
    ]);
  });

  it("keeps the code of a flattened fenced block the cut left open", () => {
    expect(
      parseSessionTitle("```ts const total = sum(a, b) and then return the total to th...", {
        cut: true,
      }),
    ).toEqual([text("const total = sum(a, b) and then return the total to…")]);
  });

  it("drops the fence markers of a flattened, closed fenced block", () => {
    expect(parseSessionTitle("Explain ```ts const x = 1 ``` please")).toEqual([
      text("Explain "),
      code("const x = 1"),
      text(" please"),
    ]);
  });

  it("keeps command tags quoted inside a prompt as prose", () => {
    expect(
      parseSessionTitle("Why does <command-name>/model</command-name> show up as the title?"),
    ).toEqual([text("Why does /model show up as the title?")]);
  });

  it("keeps links and emphasis that wrap inline code", () => {
    expect(parseSessionTitle("**Fix `parser`** and read [`docs`](https://example.com)")).toEqual([
      text("Fix ", true),
      code("parser"),
      text(" and read "),
      code("docs"),
    ]);
  });
});

describe("isCutPreview", () => {
  it("recognizes the server's 300-rune cut", () => {
    expect(isCutPreview(`${"é".repeat(300)}...`)).toBe(true);
    expect(isCutPreview(`${"é".repeat(299)}...`)).toBe(true);
    expect(isCutPreview(`${"é".repeat(290)}...`)).toBe(false);
    expect(isCutPreview("é".repeat(303))).toBe(false);
  });
});

describe("titleRunsText", () => {
  it("joins runs and writes chips as their typed token", () => {
    expect(titleRunsText(parseSessionTitle("Run $review on `main`"))).toBe("Run $review on main");
  });
});
