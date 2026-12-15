// @vitest-environment jsdom
import { describe, expect, it, vi } from "vite-plus/test";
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

  it("keeps line colors when a comparison exceeds the edit limit", () => {
    const oldLine = Array.from({ length: 600 }, (_, i) => `old${i}`).join(" ");
    const newLine = Array.from({ length: 600 }, (_, i) => `new${i}`).join(" ");
    vi.useFakeTimers();
    try {
      const root = render(`-before\n+after\n unchanged\n-${oldLine}\n+${newLine}`);
      expect(root.querySelectorAll(".fence-diff-del")).toHaveLength(2);
      expect(root.querySelectorAll(".fence-diff-add")).toHaveLength(2);
      expect(root.querySelectorAll(".fence-diff-del")[1]?.querySelector(".fence-diff-word-del")).toBeNull();
      expect(root.querySelectorAll(".fence-diff-word-add")).toHaveLength(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps line colors when the fence's comparison budget is exhausted", () => {
    const now = vi.spyOn(Date, "now").mockReturnValueOnce(0).mockReturnValue(101);
    try {
      const root = render("-old\n+new");
      expect(root.querySelector(".fence-diff-del")).not.toBeNull();
      expect(root.querySelector(".fence-diff-add")).not.toBeNull();
      expect(root.querySelector(".fence-diff-word-add")).toBeNull();
    } finally {
      now.mockRestore();
    }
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
