import { diffWordsWithSpace } from "diff";

const escapeHtml = (text: string) =>
  text.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;");

type Line = { text: string; ending: string; kind: "plain" | "meta" | "del" | "add"; html?: string };

export function diffToHtml(code: string): string {
  const parts = code.split(/(\r\n|\r|\n)/);
  const lines: Line[] = [];
  for (let i = 0; i < parts.length; i += 2) {
    const text = parts[i]!;
    let kind: Line["kind"] = "plain";
    if (text.startsWith("@@")) {
      kind = "meta";
    } else if (text.startsWith("--- ") && parts[i + 2]?.startsWith("+++ ") && parts[i + 4]?.startsWith("@@")) {
      kind = "meta";
      lines.push({ text, ending: parts[i + 1] ?? "", kind });
      i += 2;
      lines.push({ text: parts[i]!, ending: parts[i + 1] ?? "", kind: "meta" });
      continue;
    } else if (text.startsWith("-")) {
      kind = "del";
    } else if (text.startsWith("+")) {
      kind = "add";
    }
    lines.push({ text, ending: parts[i + 1] ?? "", kind });
  }

  // Share a time budget across pairs so a large fence can't monopolize the worker.
  const deadline = Date.now() + 100;
  for (let i = 0; i < lines.length; i++) {
    if (lines[i]!.kind !== "del") continue;
    let end = i;
    while (end < lines.length && lines[end]!.kind === "del") end++;
    let addedEnd = end;
    while (addedEnd < lines.length && lines[addedEnd]!.kind === "add") addedEnd++;
    for (let j = 0; j < Math.min(end - i, addedEnd - end); j++) {
      const removed = lines[i + j]!;
      const added = lines[end + j]!;
      const remaining = deadline - Date.now();
      if (remaining <= 0) break;
      const changes = diffWordsWithSpace(removed.text.slice(1), added.text.slice(1), {
        maxEditLength: 1000,
        timeout: remaining,
      });
      if (!changes) continue;
      removed.html =
        "-" +
        changes
          .filter((part) => !part.added)
          .map((part) =>
            part.removed
              ? `<span class="fence-diff-word-del">${escapeHtml(part.value)}</span>`
              : escapeHtml(part.value),
          )
          .join("");
      added.html =
        "+" +
        changes
          .filter((part) => !part.removed)
          .map((part) =>
            part.added
              ? `<span class="fence-diff-word-add">${escapeHtml(part.value)}</span>`
              : escapeHtml(part.value),
          )
          .join("");
    }
    i = addedEnd - 1;
  }
  // Each line is a block holding its own ending, which keeps the text intact.
  // Inline-block lines made scrolling long diffs several times slower.
  return lines
    .map(
      (line) =>
        `<span class="fence-diff-line${line.kind === "plain" ? "" : ` fence-diff-${line.kind}`}">${line.html ?? escapeHtml(line.text)}${line.ending.replaceAll("\r", "&#13;")}</span>`,
    )
    .join("");
}
