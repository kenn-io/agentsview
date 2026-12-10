import { describe, expect, it } from "vite-plus/test";
import {
  isRawLookupInput,
  resolveRawLookup,
  resolveSessionId,
  sessionLookupPartial,
} from "./go-to-session.js";

const UUID = "123e4567-e89b-12d3-a456-426614174000";

describe("resolveSessionId", () => {
  it("trims the input and preserves a local canonical ID", () => {
    expect(resolveSessionId(`  ${UUID}  `, [`codex:${UUID}`], false)).toEqual({
      kind: "resolved",
      id: `codex:${UUID}`,
    });
  });

  it("resolves a remote canonical ID with a host delimiter", () => {
    const id = `build-host~codex:${UUID}`;
    expect(resolveSessionId(UUID, [id], false)).toEqual({ kind: "resolved", id });
  });

  it("resolves an opaque session ID", () => {
    const id = "test-session-project-reclassification-nested";
    expect(resolveSessionId(id, [id], false)).toEqual({ kind: "resolved", id });
  });

  it("treats a matching opaque ID as exact among partial results", () => {
    const id = "session-name-123";
    expect(resolveSessionId(id, ["session-name-1234", id], false)).toEqual({
      kind: "resolved",
      id,
    });
  });

  it("reports an empty value", () => {
    expect(resolveSessionId("", [`codex:${UUID}`], false)).toEqual({ kind: "empty" });
  });

  it("preserves opaque ID casing while normalizing bare UUID lookup", () => {
    expect(sessionLookupPartial(" test-session-ABC ")).toBe("test-session-ABC");
    expect(sessionLookupPartial(` ${UUID.toUpperCase()} `)).toBe(UUID);
  });

  it("reports an unknown UUID when no canonical candidate matches", () => {
    expect(resolveSessionId(UUID, ["codex:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"], false)).toEqual({
      kind: "unknown",
    });
  });

  it("does not match a UUID that only appears inside a host name", () => {
    expect(resolveSessionId(UUID, [`${UUID}.example.test~codex:other`], false)).toEqual({
      kind: "unknown",
    });
  });

  it("deduplicates repeated canonical IDs", () => {
    const id = `claude:${UUID}`;
    expect(resolveSessionId(UUID, [id, id, id], false)).toEqual({ kind: "resolved", id });
  });

  it("keeps duplicate provider suffixes ambiguous", () => {
    expect(resolveSessionId(UUID, [`claude:${UUID}`, `host~codex:${UUID}`], false)).toEqual({
      kind: "ambiguous",
    });
  });

  it("does not resolve a capped response at the 1000-result boundary", () => {
    const candidates = Array.from({ length: 999 }, (_, index) => `other-${index}`);
    candidates.push(`codex:${UUID}`);
    expect(resolveSessionId(UUID, candidates, true)).toEqual({ kind: "capped" });
  });
});

describe("resolveRawLookup", () => {
  it("resolves the one session the server returned, even when its ID doesn't end in the input", () => {
    expect(resolveRawLookup(["antigravity-cli:ed025b1d"])).toEqual({
      kind: "resolved",
      id: "antigravity-cli:ed025b1d",
    });
  });

  it("reports several sessions as ambiguous and none as unknown", () => {
    expect(resolveRawLookup(["a", "b"])).toEqual({ kind: "ambiguous" });
    expect(resolveRawLookup([])).toEqual({ kind: "unknown" });
  });
});

describe("isRawLookupInput", () => {
  it("accepts UUIDs, T3 links, and opaque T3 thread IDs", () => {
    expect(isRawLookupInput(` ${UUID} `)).toBe(true);
    expect(isRawLookupInput(`https://app.t3.codes/threads/a/${UUID}`)).toBe(true);
    expect(isRawLookupInput("thread:delegated-task:command%3Amcp%3Aabc")).toBe(true);
  });

  it("rejects arbitrary text", () => {
    expect(isRawLookupInput("foo")).toBe(false);
    expect(isRawLookupInput("ed025b1d")).toBe(false);
  });
});
