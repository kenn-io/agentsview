// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { setLocale } from "../../i18n/index.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { ui } from "../../stores/ui.svelte.js";

const mocks = vi.hoisted(() => ({
  fetchMarkdownExport: vi.fn(),
  copyToClipboard: vi.fn(),
}));

vi.mock("../../api/client.js", () => ({ fetchMarkdownExport: mocks.fetchMarkdownExport }));
vi.mock("../../utils/clipboard.js", () => ({ copyToClipboard: mocks.copyToClipboard }));

import TranscriptControls from "./TranscriptControls.svelte";

function copyButton(): HTMLButtonElement | null {
  return document.querySelector<HTMLButtonElement>('button[aria-label="Copy as Markdown"]');
}

describe("TranscriptControls copy as Markdown", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    setLocale("en");
    ui.showAllBlocks();
    sessions.activeSessionId = "sess-123";
    mocks.fetchMarkdownExport.mockReset().mockResolvedValue("# Session: demo\n");
    mocks.copyToClipboard.mockReset().mockResolvedValue(true);
    vi.spyOn(console, "error").mockImplementation(() => {});
  });

  afterEach(() => {
    if (component) unmount(component);
    component = undefined;
    document.body.innerHTML = "";
    ui.showAllBlocks();
    sessions.activeSessionId = null;
    vi.restoreAllMocks();
  });

  it("fetches the export without the hidden block types and copies it", async () => {
    ui.setBlockVisible("tool", false);
    ui.setBlockVisible("thinking", false);
    component = mount(TranscriptControls, { target: document.body });
    await tick();

    copyButton()!.click();
    await vi.waitFor(() => expect(mocks.copyToClipboard).toHaveBeenCalledWith("# Session: demo\n"));
    expect(mocks.fetchMarkdownExport).toHaveBeenCalledWith("sess-123", ["thinking", "tool"]);
  });

  it("copies the full export while every block shows", async () => {
    component = mount(TranscriptControls, { target: document.body });
    await tick();

    copyButton()!.click();
    await vi.waitFor(() => expect(mocks.copyToClipboard).toHaveBeenCalled());
    expect(mocks.fetchMarkdownExport).toHaveBeenCalledWith("sess-123", []);
  });

  it("copies nothing when the export fails", async () => {
    mocks.fetchMarkdownExport.mockRejectedValue(new Error("boom"));
    component = mount(TranscriptControls, { target: document.body });
    await tick();

    copyButton()!.click();
    await vi.waitFor(() => expect(console.error).toHaveBeenCalled());
    expect(mocks.copyToClipboard).not.toHaveBeenCalled();
    await vi.waitFor(() =>
      expect(document.querySelector('button[aria-label="Couldn\'t copy"]')).toBeTruthy(),
    );
    expect(document.querySelector('[role="status"]')?.textContent?.trim()).toBe("Couldn't copy");
  });

  it("confirms a copy and ignores clicks while one is running", async () => {
    let finish: (v: string) => void = () => {};
    mocks.fetchMarkdownExport.mockReturnValue(new Promise<string>((r) => (finish = r)));
    component = mount(TranscriptControls, { target: document.body });
    await tick();

    copyButton()!.click();
    copyButton()!.click();
    finish("# Session: demo\n");
    await vi.waitFor(() =>
      expect(document.querySelector('button[aria-label="Copied!"]')).toBeTruthy(),
    );
    expect(mocks.fetchMarkdownExport).toHaveBeenCalledTimes(1);
    expect(document.querySelector('[role="status"]')?.textContent?.trim()).toBe("Copied!");
  });

  it("is hidden without an open session", async () => {
    sessions.activeSessionId = null;
    component = mount(TranscriptControls, { target: document.body });
    await tick();

    expect(copyButton()).toBeNull();
  });
});
