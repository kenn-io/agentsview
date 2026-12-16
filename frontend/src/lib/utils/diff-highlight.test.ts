// @vitest-environment jsdom
import { describe, expect, it } from "vite-plus/test";
import { diffToHtml } from "./diff-highlight.js";

function render(code: string) {
  const root = document.createElement("div");
  root.innerHTML = diffToHtml(code);
  expect(root.textContent).toBe(code);
  return root;
}

describe("diffToHtml", () => {
  it.each([
    ["-alpha = 1\n-x = 1\n+alpha = 2\n+y = 2", ["1", "x", "1"], ["2", "y", "2"]],
    ["-value = 1\n-value = 2\n+value = 3\n+value = 4", ["1", "2"], ["3", "4"]],
  ])("highlights equal-length lines in %s", (code, removed, added) => {
    const root = render(code);
    expect(
      [...root.querySelectorAll(".fence-diff-word-del")].map((word) => word.textContent),
    ).toEqual(removed);
    expect(
      [...root.querySelectorAll(".fence-diff-word-add")].map((word) => word.textContent),
    ).toEqual(added);
  });

  it.each([
    "-unused = true\n-timeout = 30\n+timeout = 60",
    "-timeout = 30\n+unused = true\n+timeout = 60",
    "-timeout: 30\n-extra\n+timeout: 60",
    "-const unused = true\n-const timeout = 30\n+const timeout = 60",
  ])("pairs corresponding lines with an extra line before or after", (code) => {
    const root = render(code);
    const removed = root.querySelector(".fence-diff-word-del");
    const added = root.querySelector(".fence-diff-word-add");
    expect(removed?.textContent).toBe("30");
    expect(added?.textContent).toBe("60");
    expect(removed?.parentElement?.classList.contains("fence-diff-del")).toBe(true);
    expect(added?.parentElement?.classList.contains("fence-diff-add")).toBe(true);
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(
      code.split("\n").filter((line) => line.startsWith("-")).length,
    );
    expect(root.querySelectorAll(".fence-diff-word-del")).toHaveLength(1);
    expect(root.querySelectorAll(".fence-diff-word-add")).toHaveLength(1);
  });

  it("keeps line colors when a comparison exceeds the edit limit", () => {
    const oldLine = Array.from({ length: 120 }, (_, i) => `old${i}`).join(" ");
    const newLine = Array.from({ length: 120 }, (_, i) => `new${i}`).join(" ");
    const root = render(`-${oldLine}\n+${newLine}`);
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(1);
    expect(root.querySelectorAll(".fence-diff-add")).toHaveLength(1);
    expect(root.querySelectorAll(".fence-diff-word-del, .fence-diff-word-add")).toHaveLength(0);
  });

  it("colors changes that resemble headers before another hunk", () => {
    const root = render("@@ -1 +1 @@\n--- old\n+++ new\n@@ -5 +5 @@");
    expect(root.querySelector(".fence-diff-del")?.textContent).toBe("--- old\n");
    expect(root.querySelector(".fence-diff-add")?.textContent).toBe("+++ new\n");
    expect(root.querySelector(".fence-diff-word-add")).not.toBeNull();
  });

  it("escapes markup and preserves line endings", () => {
    const root = render("-<b>&\r\n+new\n context\r-old\r+<i>&\n");
    expect(root.querySelector(".fence-diff-word-del")?.textContent).toBe("<b>&");
    expect(root.querySelectorAll(".fence-diff-word-add")[1]?.textContent).toBe("<i>&");
  });
});
