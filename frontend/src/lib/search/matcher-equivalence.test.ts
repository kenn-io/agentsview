import { describe, expect, it } from "vite-plus/test";
import { createOccurrenceMatcher, findOccurrences, prepareSearchText } from "./dom-text.js";

describe("shared text matching rule", () => {
  // kit's search/textmatch/textmatchtest/examples.json
  const examples: [query: string, text: string, match: boolean][] = [
    ["muller", "Müller", true],
    ["Müller", "Muller", true],
    ["отчет", "ОТЧЁТ", true],
    ["Ё", "е", true],
    ["o", "Ø", true],
    ["ø", "O", true],
    ["d", "Đ", true],
    ["đ", "D", true],
    ["l", "Ł", true],
    ["ł", "L", true],
    ["strasse", "Straße", true],
    ["ß", "SS", true],
    ["abc123", "ＡＢＣ１２３", true],
    ["Ａ１", "a1", true],
    ["κοσμος", "ΚΌΣΜΟΣ", true],
    ["α", "ᾈ", true],
    ["istanbul", "İstanbul", true],
    ["Ꭰ", "ꭰ", true],
    ["小龙", "李小龙", true],
    ["が", "がっこう", true],
    ["й", "Зайка", true],
    ["q", "q́", true],
    ["नमस", "नमस्ते", true],
    ["ಕೊ", "ಕೊ", true],
    ["s", "Maß", true],
    ["か", "がっこう", false],
    ["が", "かぎ", false],
    ["и", "Зайка", false],
    ["й", "Заика", false],
    ["і", "Київ", false],
    ["ا", "أ", false],
    ["!", "！", false],
  ];
  it.each(examples)("finds %s in %s: %s", (query, text, match) => {
    for (const q of [query.normalize("NFC"), query.normalize("NFD")]) {
      for (const s of [text.normalize("NFC"), text.normalize("NFD")]) {
        expect(findOccurrences(s, q).length > 0, JSON.stringify([q, s])).toBe(match);
      }
    }
  });
  it("highlights the original letters", () => {
    const [street, name] = ["Die Straße", "Herr Müller".normalize("NFD")];
    const slices = (text: string, query: string) =>
      findOccurrences(text, query).map(({ start, end }) => text.slice(start, end));
    expect(slices(street, "strasse")).toEqual(["Straße"]);
    expect(slices(name, "muller")).toEqual(["Müller".normalize("NFD")]);
    expect(slices(name, "ller")).toEqual(["ller"]);
  });
  it("searches tool text by letter case only", () => {
    expect(findOccurrences("Müller", "muller", false, false)).toEqual([]);
    expect(findOccurrences("Müller", "MÜLLER", false, false)).toEqual([{ start: 0, end: 6 }]);
    expect(findOccurrences("ΟΣ", "ος", false, false)).toEqual([]);
  });
});

describe("prepared occurrence matching", () => {
  it("keeps ASCII boundaries, non-overlap and empty-query behavior", () => {
    expect(findOccurrences("aAA aAa", "AA")).toEqual([
      { start: 0, end: 2 },
      { start: 4, end: 6 },
    ]);
    expect(findOccurrences("needle", "  ")).toEqual([]);
    expect(findOccurrences("", "needle")).toEqual([]);
  });
  it("matches either sigma", () => {
    expect(findOccurrences("ΟΣ", "οσ")).toEqual([{ start: 0, end: 2 }]);
    expect(findOccurrences("ΟΣ", "ος")).toEqual([{ start: 0, end: 2 }]);
  });
  it("maps length-changing lowercase and astral letters to original offsets", () => {
    expect(findOccurrences("xİ𐐀😀", "i")).toEqual([{ start: 1, end: 2 }]);
    expect(findOccurrences("xİ𐐀😀", "𐐨")).toEqual([{ start: 2, end: 4 }]);
    expect(findOccurrences("xİ𐐀😀", "😀")).toEqual([{ start: 4, end: 6 }]);
    expect(findOccurrences("😀", "\ud83d")).toEqual([]);
    expect(findOccurrences("ßẞ", "ss")).toEqual([
      { start: 0, end: 1 },
      { start: 1, end: 2 },
    ]);
  });
  it("reuses prepared text across different queries without changing it", () => {
    const text = prepareSearchText("NEEDLE İ needle");
    expect(createOccurrenceMatcher("needle")(text)).toEqual([
      { start: 0, end: 6 },
      { start: 9, end: 15 },
    ]);
    expect(createOccurrenceMatcher("i")(text)).toEqual([{ start: 7, end: 8 }]);
    expect(createOccurrenceMatcher("missing")(text)).toEqual([]);
    expect(createOccurrenceMatcher("needle")(text)).toEqual([
      { start: 0, end: 6 },
      { start: 9, end: 15 },
    ]);
  });
  it("preserves Unicode scalar lowercasing on deterministic mixed input", () => {
    let seed = 721;
    const next = () => (seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0);
    for (let sample = 0; sample < 2000; sample++) {
      const text = Array.from({ length: 20 }, () => String.fromCodePoint(next() % 0x110000)).join(
        "",
      );
      const expected = Array.from(text, (point) => point.toLowerCase()).join("");
      expect(prepareSearchText(text, false).value).toBe(expected);
    }
  });
  it("stores only expansion boundaries for mostly ASCII Unicode blocks", () => {
    const text = "A".repeat(100000) + "ß" + "Z".repeat(100000);
    const prepared = prepareSearchText(text);
    expect(prepared.expansions?.length).toBe(4);
    expect(createOccurrenceMatcher("iz")(prepared)).toEqual([]);
    expect(createOccurrenceMatcher("sz")(prepared)).toEqual([{ start: 100000, end: 100002 }]);
    expect(prepareSearchText("ΟΣ中文𐐀").expansions).toBe(undefined);
  });
});
