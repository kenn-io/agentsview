// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import GeneratedInsightsPanel from "./GeneratedInsightsPanel.svelte";

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: {
    filters: { includeOneShot: true },
    agents: [],
    projects: [],
    refreshFilterOptions: vi.fn(),
  },
}));

vi.mock("../../stores/sync.svelte.js", () => ({
  sync: { serverVersion: { read_only: false }, stats: null },
}));

vi.mock("../../api/generated/index", () => ({
  InsightsService: { getApiV1Insights: vi.fn().mockResolvedValue({ insights: [] }) },
}));

describe("GeneratedInsightsPanel untouched date", () => {
  let component: ReturnType<typeof mount> | undefined;

  async function open() {
    component = mount(GeneratedInsightsPanel, { target: document.body });
    await tick();
  }

  async function close() {
    if (component) await unmount(component);
    component = undefined;
    document.body.innerHTML = "";
  }

  function shownRange(): string {
    return document.querySelector(".sessions-grid .scope-field button")!.textContent!.trim();
  }

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(2026, 11, 21, 23, 59));
  });

  afterEach(async () => {
    await close();
    vi.useRealTimers();
  });

  it("follows each midnight while the panel is open", async () => {
    await open();
    expect(shownRange()).toContain("Dec 21");

    await vi.advanceTimersByTimeAsync(2 * 60_000);
    expect(shownRange()).toContain("Dec 22");

    await vi.advanceTimersByTimeAsync(24 * 60 * 60_000);
    expect(shownRange()).toContain("Dec 23");
  });

  it("catches up after the clock jumps, as on waking from sleep", async () => {
    await open();

    vi.setSystemTime(new Date(2026, 11, 25, 12, 0));
    await vi.advanceTimersByTimeAsync(1000);

    expect(shownRange()).toContain("Dec 25");
  });

  it("shows today when the panel is reopened days later", async () => {
    await open();
    await close();
    vi.setSystemTime(new Date(2026, 11, 25, 12, 0));

    await open();

    expect(shownRange()).toContain("Dec 25");
  });
});
