// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from "vite-plus/test";
import { fetchMarkdownExport, getExportUrl, getMarkdownExportUrl } from "./client.js";

import { ApiError } from "./runtime.js";
import { SessionsService } from "./generated/index.js";

const storage = {
  getItem: vi.fn().mockReturnValue(""),
  setItem: vi.fn(),
  removeItem: vi.fn(),
  clear: vi.fn(),
};

describe("markdown export URLs", () => {
  beforeEach(() => {
    vi.stubGlobal("localStorage", storage);
    storage.getItem.mockReturnValue("");
    document.head.innerHTML = "";
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it.each([{ hidden: [] }, { hidden: ["thinking", "tool"] }] as const)(
    "fetches visible Markdown with hidden blocks $hidden",
    async ({ hidden }) => {
      const request = vi
        .spyOn(SessionsService, "getApiV1SessionsByIdMd")
        .mockResolvedValueOnce(new Response("visible prose"))
        .mockResolvedValueOnce(new Response("unavailable", { status: 503 }));
      expect(await fetchMarkdownExport("sess-123", hidden)).toBe("visible prose");
      expect(request).toHaveBeenCalledWith(
        { id: "sess-123" },
        { hide: hidden.length ? hidden : undefined, visible: true },
      );
      await expect(fetchMarkdownExport("sess-123", hidden)).rejects.toBeInstanceOf(ApiError);
    },
  );

  it("builds markdown export URL with optional depth", () => {
    expect(getMarkdownExportUrl("sess-123")).toBe("/api/v1/sessions/sess-123/md");
    expect(getMarkdownExportUrl("sess-123", "all")).toBe("/api/v1/sessions/sess-123/md?depth=all");
    expect(getMarkdownExportUrl("sess-123", 1)).toBe("/api/v1/sessions/sess-123/md?depth=1");
  });

  it("adds hidden block types to the markdown export URL in the supplied order", () => {
    expect(getMarkdownExportUrl("sess-123", undefined, ["thinking", "tool"])).toBe(
      "/api/v1/sessions/sess-123/md?hide=thinking&hide=tool",
    );
    expect(getMarkdownExportUrl("sess-123", "all", [])).toBe(
      "/api/v1/sessions/sess-123/md?depth=all",
    );
  });

  it("adds the visible flag to the markdown export URL", () => {
    expect(getMarkdownExportUrl("sess-123", undefined, [], true)).toBe(
      "/api/v1/sessions/sess-123/md?visible=true",
    );
    expect(getMarkdownExportUrl("sess-123", undefined, ["tool"], true)).toBe(
      "/api/v1/sessions/sess-123/md?hide=tool&visible=true",
    );
  });

  it("keeps the configured remote origin in markdown export URLs", () => {
    storage.getItem.mockImplementation((key: string) =>
      key === "agentsview-server-url" ? "https://remote.example.test/agentsview" : "",
    );

    expect(getMarkdownExportUrl("sess-123", "all")).toBe(
      "https://remote.example.test/agentsview/api/v1/sessions/sess-123/md?depth=all",
    );
  });

  it("encodes session IDs as one export path segment", () => {
    const sessionId = "deepseek-harness:child%7E/%25?#";

    expect(getExportUrl(sessionId)).toBe(
      "/api/v1/sessions/deepseek-harness%3Achild%257E%2F%2525%3F%23/export",
    );
    expect(getMarkdownExportUrl(sessionId)).toBe(
      "/api/v1/sessions/deepseek-harness%3Achild%257E%2F%2525%3F%23/md",
    );
  });
});
