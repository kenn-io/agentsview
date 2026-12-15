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
  it("marks changed words and leaves extra lines unpaired", () => {
    const root = render("-timeout: 30\n-extra\n+timeout: 60");
    expect(root.querySelector(".fence-diff-word-del")?.textContent).toBe("30");
    expect(root.querySelector(".fence-diff-word-add")?.textContent).toBe("60");
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(2);
    expect(root.querySelectorAll(".fence-diff-word-del")).toHaveLength(1);
  });

  it("recognizes file headers after a bare hunk", () => {
    const root = render("--- a\n+++ b\n@@\n-old\n+new\n--- c\n+++ d\n@@\n-x\n+y");
    expect(root.querySelectorAll(".fence-diff-meta")).toHaveLength(6);
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(2);
  });

  it("treats header-like changes without a following hunk as changes", () => {
    const root = render("--- old\n+++ new");
    expect(root.querySelectorAll(".fence-diff-meta")).toHaveLength(0);
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(1);
    expect(root.querySelector(".fence-diff-word-add")).not.toBeNull();
  });

  it.each(["@@ -1 +1 @@", "@@"])("treats header-like changes inside %s as changes", (hunk) => {
    const root = render(`${hunk}\n--- old\n+++ new`);
    expect(root.querySelector(".fence-diff-del")?.textContent).toBe("--- old\n");
    expect(root.querySelector(".fence-diff-add")?.textContent).toBe("+++ new");
  });

  it("keeps lone removals, markup, and line endings as text", () => {
    const root = render("--- comment\r\n-<script>&\r+safe\n");
    expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(2);
    expect(root.querySelector("script")).toBeNull();
  });
});
