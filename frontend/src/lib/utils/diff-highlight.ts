import { diffWordsWithSpace } from "diff";

const escapeHtml = (text: string) =>
  text.replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;");

type Line = { text: string; ending: string; kind: "plain" | "meta" | "del" | "add"; html?: string };

function pairLines(removed: Line[], added: Line[]): [Line, Line][] {
  const words = (line: Line) => new Set(line.text.slice(1).match(/[\p{L}\p{N}_]+/gu) ?? []);
  const removedWords = removed.map(words);
  const counts = new Map<string, number>();
  for (const line of removedWords) {
    for (const word of line) counts.set(word, (counts.get(word) ?? 0) + 1);
  }
  const index = new Map<string, { lines: number[]; next: number }>();
  added.forEach((line, i) => {
    for (const word of words(line)) {
      if (!index.has(word)) index.set(word, { lines: [], next: 0 });
      index.get(word)!.lines.push(i);
    }
  });

  // Match distinctive words first (repeated ones can't identify a pair), then pair leftovers in order.
  const candidates = removedWords.flatMap((line, i) => {
    let best: string | undefined;
    let score = Infinity;
    for (const word of line) {
      const matches = index.get(word);
      if (
        matches &&
        (counts.get(word) === 1 || matches.lines.length === 1) &&
        counts.get(word)! + matches.lines.length < score
      ) {
        best = word;
        score = counts.get(word)! + matches.lines.length;
      }
    }
    return best === undefined ? [] : [{ i, word: best, score }];
  });
  candidates.sort((a, b) => a.score - b.score);
  const used = new Set<number>();
  const pairs: [Line, Line][] = [];
  for (const candidate of candidates) {
    const matches = index.get(candidate.word)!;
    while (matches.next < matches.lines.length && used.has(matches.lines[matches.next]!))
      matches.next++;
    const j = matches.lines[matches.next++];
    if (j === undefined) continue;
    used.add(j);
    pairs.push([removed[candidate.i]!, added[j]!]);
  }
  const left = removed.filter((line) => !pairs.some(([r]) => r === line));
  const rest = added.filter((_, i) => !used.has(i));
  return pairs.concat(left.length === rest.length ? left.map((line, i) => [line, rest[i]!]) : []);
}

export function diffToHtml(code: string): string {
  const parts = code.split(/(\r\n|\r|\n)/);
  const lines: Line[] = [];
  for (let i = 0; i < parts.length; i += 2) {
    const text = parts[i]!;
    let kind: Line["kind"] = "plain";
    if (text.startsWith("@@")) {
      kind = "meta";
    } else if (text.startsWith("-")) {
      kind = "del";
    } else if (text.startsWith("+")) {
      kind = "add";
    }
    lines.push({ text, ending: parts[i + 1] ?? "", kind });
  }

  for (let i = 0; i < lines.length; i++) {
    if (lines[i]!.kind !== "del") continue;
    let end = i;
    while (end < lines.length && lines[end]!.kind === "del") end++;
    let addedEnd = end;
    while (addedEnd < lines.length && lines[addedEnd]!.kind === "add") addedEnd++;
    for (const [removed, added] of pairLines(lines.slice(i, end), lines.slice(end, addedEnd))) {
      const changes = diffWordsWithSpace(removed.text.slice(1), added.text.slice(1), {
        maxEditLength: 200,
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
