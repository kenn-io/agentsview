// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import ScreenshotSearchSettings from "./ScreenshotSearchSettings.svelte";
import { ImageTextService, type ImagetextImageTextStatus } from "../../api/generated/index";
import { ApiError } from "../../api/runtime.js";

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    ImageTextService: { getApiV1ImageText: vi.fn(), putApiV1ImageText: vi.fn() },
  };
});

const get = vi.mocked(ImageTextService.getApiV1ImageText);
const put = vi.mocked(ImageTextService.putApiV1ImageText);

const tinyNote =
  "Without an NVIDIA card or Apple silicon, a faster reader is used. " +
  "It can miss small text and IDs.";

function status(over: Partial<ImagetextImageTextStatus> = {}): ImagetextImageTextStatus {
  return {
    configured: false,
    download_bytes: 0,
    enabled: false,
    eta_milliseconds: 0,
    left: 0,
    paused: false,
    scanning: false,
    tiny: false,
    ...over,
  };
}

async function settle(ms = 0): Promise<void> {
  await vi.advanceTimersByTimeAsync(ms);
}

async function show(value: ImagetextImageTextStatus): Promise<void> {
  get.mockResolvedValue(value);
  render(ScreenshotSearchSettings);
  await settle();
}

const chip = () => document.querySelector(".kit-chip")?.textContent?.trim();
const line = () =>
  document.querySelector(".kit-search-by-meaning__line")?.textContent?.trim() ?? "";
const buttons = () => screen.queryAllByRole("button").map((b) => b.textContent?.trim());

describe("ScreenshotSearchSettings", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    get.mockReset();
    put.mockReset();
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  const on = { enabled: true, left: 1240 };

  it("shows the failed attempt in local time until reading recovers", async () => {
    const at = new Date(2026, 4, 7, 15, 12).toISOString();
    await show(status({ ...on, last_failure: { at, message: "Download failed" } }));
    expect(screen.getByRole("alert").textContent).toBe(
      "Last try failed at 3:12 PM: Download failed",
    );
    get.mockResolvedValue(status({ ...on, left: 1239 }));
    await settle(5000);
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it.each([
    {
      name: "off with GLM-OCR",
      value: status({ download_bytes: 1_500_000_000 }),
      want: ["Off", "Downloads up to 1.5 GB", "Turn on"],
    },
    {
      name: "off with the faster reader",
      value: status({ download_bytes: 71_000_000, tiny: true }),
      want: ["Off", `Downloads up to 71 MB. ${tinyNote}`, "Turn on"],
    },
    {
      name: "off with files present",
      value: status(),
      want: ["Off", "Already on this computer", "Turn on"],
    },
    {
      name: "off with the faster reader present",
      value: status({ tiny: true }),
      want: ["Off", `Already on this computer. ${tinyNote}`, "Turn on"],
    },
    {
      name: "off with a configured server",
      value: status({ configured: true }),
      want: ["Off", "Uses your configured server", "Turn on"],
    },
    {
      name: "downloading, over paused and scanning",
      value: status({ ...on, download_bytes: 1_500_000_000, paused: true, scanning: true }),
      want: ["Turning on", "Downloading, about 1.5 GB", undefined],
    },
    {
      name: "first scan",
      value: status({ enabled: true, scanning: true }),
      want: ["On", "Looking for screenshots", "Pause"],
    },
    {
      name: "reading with a time",
      value: status({ ...on, eta_milliseconds: 5_580_000 }),
      want: ["On", "1,240 screenshots left · about 1 hour 30 minutes", "Pause"],
    },
    {
      name: "reading with under an hour left",
      value: status({ ...on, eta_milliseconds: 725_000 }),
      want: ["On", "1,240 screenshots left · about 12 minutes", "Pause"],
    },
    {
      name: "reading without a time",
      value: status({ enabled: true, left: 1 }),
      want: ["On", "1 screenshot left", "Pause"],
    },
    { name: "done", value: status({ enabled: true }), want: ["On", "", "Pause"] },
    {
      name: "paused during the first scan",
      value: status({ ...on, paused: true, scanning: true }),
      want: ["Paused", "", "Resume"],
    },
  ])("shows $name", async ({ value, want: [wantChip, wantLine, wantButton] }) => {
    await show(value);

    expect(chip()).toBe(wantChip);
    expect(line()).toBe(wantLine);
    expect(buttons()).toEqual(wantButton ? [wantButton] : []);
    expect(screen.queryByRole("progressbar")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("shows only the server's reason when unavailable, and stops asking", async () => {
    get.mockRejectedValue(
      new ApiError(501, "Screenshot search requires a writable local archive."),
    );
    render(ScreenshotSearchSettings);
    await settle();
    await settle(120_000);

    expect(document.body.textContent?.trim()).toBe(
      "Screenshot search requires a writable local archive.",
    );
    expect(buttons()).toEqual([]);
    expect(get).toHaveBeenCalledTimes(1);
  });

  it("turns on, pauses, and resumes", async () => {
    await show(status({ download_bytes: 71_000_000 }));
    for (const step of [
      { click: "Turn on", paused: false, shows: "Pause" },
      { click: "Pause", paused: true, shows: "Resume" },
      { click: "Resume", paused: false, shows: "Pause" },
    ]) {
      const next = status({ ...on, paused: step.paused });
      put.mockResolvedValueOnce(next);
      get.mockResolvedValue(next);
      await fireEvent.click(screen.getByRole("button", { name: step.click }));
      await settle();

      expect(put).toHaveBeenLastCalledWith({ paused: step.paused });
      expect(buttons()).toEqual([step.shows]);
    }
  });

  it("disables the button while saving and shows a failed request", async () => {
    await show(status(on));
    let fail: (error: Error) => void = () => {};
    put.mockReturnValueOnce(new Promise((_, reject) => (fail = reject)));

    await fireEvent.click(screen.getByRole("button", { name: "Pause" }));
    expect(document.querySelector("fieldset")?.disabled).toBe(true);

    fail(new ApiError(500, "saving screenshot search settings"));
    await settle();

    expect(document.querySelector("fieldset")?.disabled).toBe(false);
    expect(screen.getByRole("alert").textContent).toBe("saving screenshot search settings");
    expect(chip()).toBe("On");

    const at = new Date().toISOString();
    get.mockResolvedValue(status({ ...on, last_failure: { at, message: "Download failed" } }));
    await settle(5000);
    expect(screen.getByText("saving screenshot search settings")).toBeTruthy();
    expect(screen.getByText(/Last try failed at .*: Download failed/)).toBeTruthy();
  });

  it.each([
    { name: "reading", value: status({ enabled: true, left: 3 }), every: 5000 },
    { name: "scanning", value: status({ enabled: true, scanning: true }), every: 5000 },
    { name: "downloading", value: status({ enabled: true, download_bytes: 1 }), every: 5000 },
    {
      name: "paused during the first scan",
      value: status({ enabled: true, paused: true, scanning: true, left: 3 }),
      every: 60_000,
    },
    { name: "off", value: status(), every: 60_000 },
  ])("asks again every $every ms while $name", async ({ value, every }) => {
    await show(value);

    await settle(every - 1);
    expect(get).toHaveBeenCalledTimes(1);
    await settle(1);
    expect(get).toHaveBeenCalledTimes(2);
  });

  it("stops asking while the page is hidden", async () => {
    await show(status({ enabled: true, left: 3 }));
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    await settle(120_000);
    expect(get).toHaveBeenCalledTimes(1);

    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    await settle();
    expect(get).toHaveBeenCalledTimes(2);
    hidden.mockRestore();
  });
});
