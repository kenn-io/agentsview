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
  it("highlights remaining equal-length lines after a distinctive match", () => {
    const root = render("-alpha = 1\n-x = 1\n+alpha = 2\n+y = 2");
    expect(
      [...root.querySelectorAll(".fence-diff-word-del")].map((word) => word.textContent),
    ).toEqual(["1", "x", "1"]);
    expect(
      [...root.querySelectorAll(".fence-diff-word-add")].map((word) => word.textContent),
    ).toEqual(["2", "y", "2"]);
  });

  it("pairs equal-length runs line by line when no words identify a pair", () => {
    const root = render("-value = 1\n-value = 2\n+value = 3\n+value = 4");
    expect(
      [...root.querySelectorAll(".fence-diff-word-del")].map((word) => word.textContent),
    ).toEqual(["1", "2"]);
    expect(
      [...root.querySelectorAll(".fence-diff-word-add")].map((word) => word.textContent),
    ).toEqual(["3", "4"]);
  });

  it.each([
    "-unused = true\n-timeout = 30\n+timeout = 60",
    "-timeout = 30\n+unused = true\n+timeout = 60",
    "-timeout: 30\n-extra\n+timeout: 60",
  ])("pairs corresponding lines when an extra line precedes them", (code) => {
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
  });

  it("leaves unrelated lines unpaired when they share only common words", () => {
    const root = render(
      "-const unused = true\n-const timeout = 30\n+const timeout = 60\n+const added = false",
    );
    expect(root.querySelectorAll(".fence-diff-word-del")).toHaveLength(1);
    expect(root.querySelector(".fence-diff-word-del")?.textContent).toBe("30");
    expect(root.querySelectorAll(".fence-diff-word-add")).toHaveLength(1);
    expect(root.querySelector(".fence-diff-word-add")?.textContent).toBe("60");
  });

  it("keeps line colors when a comparison exceeds the edit limit", () => {
    const oldLine = Array.from({ length: 120 }, (_, i) => `old${i}`).join(" ");
    const newLine = Array.from({ length: 120 }, (_, i) => `new${i}`).join(" ");
    const root = render(`-before\n+after\n-${oldLine}\n+${newLine}`);
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(2);
    expect(root.querySelectorAll(".fence-diff-add")).toHaveLength(2);
    expect(
      root.querySelectorAll(".fence-diff-del")[1]?.querySelector(".fence-diff-word-del"),
    ).toBeNull();
    // The first pair uses the equal-length fallback.
    expect(root.querySelectorAll(".fence-diff-word-add")).toHaveLength(1);
  });

  it("colors changes that resemble headers before another hunk", () => {
    const root = render("@@ -1 +1 @@\n--- old\n+++ new\n@@ -5 +5 @@");
    expect(root.querySelector(".fence-diff-del")?.textContent).toBe("--- old\n");
    expect(root.querySelector(".fence-diff-add")?.textContent).toBe("+++ new\n");
    expect(root.querySelector(".fence-diff-word-add")).not.toBeNull();
  });

  it("colors triple-minus removals, escapes markup, and preserves line endings", () => {
    const root = render("--- comment\r\n-<script>&\r+safe\n");
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(2);
  });
});
