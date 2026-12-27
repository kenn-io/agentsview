// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { flushSync, mount, unmount } from "svelte";
import { dismissFlash, getFlashMessage } from "@kenn-io/kit-ui";
// @ts-ignore
import EmbeddingsSettings from "./EmbeddingsSettings.svelte";
import { EmbeddingsService } from "../../api/generated/index";
import type {
  GetApiV1EmbeddingsGenerationsParams,
  VectorBuildStatus,
} from "../../api/generated/index";
import { ApiError } from "../../api/runtime.js";
import { searchStore } from "../../stores/search.svelte.js";
import { setLocale } from "../../i18n/index.js";

vi.mock("../../api/runtime.js", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...orig,
  };
});

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    EmbeddingsService: {
      getApiV1EmbeddingsStatus: vi.fn(),
      getApiV1EmbeddingsGenerations: vi.fn(),
      postApiV1EmbeddingsSetup: vi.fn(),
      deleteApiV1EmbeddingsSetup: vi.fn(),
      postApiV1EmbeddingsBuild: vi.fn(),
    },
  };
});

const embeddingsService = EmbeddingsService as unknown as {
  getApiV1EmbeddingsStatus: ReturnType<typeof vi.fn>;
  getApiV1EmbeddingsGenerations: ReturnType<typeof vi.fn>;
  postApiV1EmbeddingsSetup: ReturnType<typeof vi.fn>;
  deleteApiV1EmbeddingsSetup: ReturnType<typeof vi.fn>;
  postApiV1EmbeddingsBuild: ReturnType<typeof vi.fn>;
};

function runningStatus(
  done: number,
  overrides: Partial<VectorBuildStatus> = {},
): VectorBuildStatus {
  return {
    running: true,
    setup: {
      enabled: true,
      action: "",
      provider: "built-in",
      busy: false,
      installing: false,
      missing_bytes: 0,
      recall_auto_enabled: false,
      downloaded_bytes: 0,
      total_bytes: 0,
    },
    build_id: 1,
    started_at: "2026-07-11T10:00:00Z",
    phase: "embedding",
    done,
    total: 1000,
    eta_milliseconds: 0,
    model: "test-embed-model",
    dimension: 256,
    ...overrides,
  };
}

const BUILDING_GENERATION = {
  id: 1,
  state: "building",
  model: "test-embed-model",
  dimension: 256,
  fingerprint: "fp-1",
  embedded: 10,
  missing: 90,
};

describe("EmbeddingsSettings", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-07-11T10:00:05Z"));
    embeddingsService.getApiV1EmbeddingsStatus.mockReset();
    embeddingsService.getApiV1EmbeddingsGenerations.mockReset();
    embeddingsService.postApiV1EmbeddingsSetup.mockReset();
    embeddingsService.deleteApiV1EmbeddingsSetup.mockReset();
    embeddingsService.postApiV1EmbeddingsBuild.mockReset();
    embeddingsService.getApiV1EmbeddingsGenerations.mockResolvedValue({
      generations: [BUILDING_GENERATION],
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    document.body.innerHTML = "";
  });

  async function settle(ms = 0): Promise<void> {
    await vi.advanceTimersByTimeAsync(ms);
    flushSync();
  }

  it("loads generation coverage without discovering the search endpoint", async () => {
    let discoveries = 0;
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(10));
    embeddingsService.getApiV1EmbeddingsGenerations.mockImplementation(
      async (params: GetApiV1EmbeddingsGenerationsParams = {}) => {
        if (!params.omit_search_endpoint) discoveries++;
        return { generations: [BUILDING_GENERATION] };
      },
    );
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      expect(document.body.textContent).toContain("test-embed-model");
      expect(discoveries).toBe(0);
    } finally {
      unmount(component);
    }
  });

  it("approves only the disclosed download when retrying after Ollama stops", async () => {
    const setup = {
      enabled: false,
      action: "turn-on",
      provider: "ollama",
      missing_bytes: 295000000,
      recall_auto_enabled: false,
      busy: false,
      installing: false,
      downloaded_bytes: 0,
      total_bytes: 0,
    };
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({ running: false, setup });
    embeddingsService.postApiV1EmbeddingsSetup.mockResolvedValue({ started: true });
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      expect(document.body.textContent).toContain("Uses Ollama");
      expect(document.body.textContent).not.toContain("Downloads 295 MB");
      embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({
        running: false,
        setup: {
          ...setup,
          provider: "built-in",
          error: "embedding download declined; approve installation to use local embeddings",
        },
      });
      [...document.body.querySelectorAll("button")]
        .find((b) => b.textContent?.trim() === "Turn on")!
        .click();
      await settle();
      expect(embeddingsService.postApiV1EmbeddingsSetup).toHaveBeenNthCalledWith(1, {
        approved_bytes: 0,
      });
      expect(document.body.textContent).toContain("Downloads 295 MB");
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "download declined",
      );
      [...document.body.querySelectorAll("button")]
        .find((b) => b.textContent?.trim() === "Retry")!
        .click();
      await settle();
      expect(embeddingsService.postApiV1EmbeddingsSetup).toHaveBeenNthCalledWith(2, {
        approved_bytes: 295000000,
      });
    } finally {
      unmount(component);
    }
  });

  it("names the shared server in the on row", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({
      running: false,
      setup: {
        enabled: true,
        action: "",
        provider: "configured",
        server: "embed.example.test:4600",
        missing_bytes: 0,
        recall_auto_enabled: false,
        busy: false,
        installing: false,
        downloaded_bytes: 0,
        total_bytes: 0,
      },
    });
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      const row = document.body.querySelector(".kit-search-by-meaning")!;
      expect(row.textContent).toContain("On · embed.example.test:4600");
      expect(row.textContent).not.toContain("Ollama");
    } finally {
      unmount(component);
    }
  });

  it("shows an enabled Ollama setup as on, with no switch", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({
      running: false,
      setup: {
        enabled: true,
        action: "",
        provider: "ollama",
        missing_bytes: 0,
        recall_auto_enabled: false,
        busy: false,
        installing: false,
        downloaded_bytes: 0,
        total_bytes: 0,
      },
    });
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      const row = document.body.querySelector(".kit-search-by-meaning")!;
      expect(row.textContent).toContain("On · Ollama");
      expect(row.querySelector("button")).toBeNull();
    } finally {
      unmount(component);
    }
  });

  it("keeps setup recovery available while hiding unqueried build details", async () => {
    const setup = {
      enabled: true,
      action: "turn-on",
      provider: "built-in",
      error: "local embeddings: download interrupted",
      busy: false,
      installing: false,
      missing_bytes: 295000000,
      recall_auto_enabled: false,
      downloaded_bytes: 0,
      total_bytes: 0,
    };
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({
      running: false,
      setup,
    });
    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();
    expect(document.body.textContent).toContain(setup.error);
    expect(embeddingsService.getApiV1EmbeddingsGenerations).not.toHaveBeenCalled();
    expect(document.body.textContent).not.toContain("No embedding generations exist yet.");
    const button = [...document.body.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Retry",
    );
    expect(button).toBeTruthy();
    unmount(component);
  });

  it("formats embedded and missing coverage counts the same way", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(200));
    embeddingsService.getApiV1EmbeddingsGenerations.mockResolvedValue({
      generations: [{ ...BUILDING_GENERATION, embedded: 20_000, missing: 30_000 }],
    });

    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();

    const coverage = document.body.querySelector(".gen-coverage")?.textContent ?? "";
    expect(coverage).toContain("20.0K embedded");
    expect(coverage).toContain("30.0K missing");

    unmount(component);
  });

  it("follows a concurrent build after Turn on returns 409 without retaining an error", async () => {
    const setup = {
      enabled: false,
      action: "turn-on",
      provider: "built-in",
      busy: false,
      installing: false,
      missing_bytes: 0,
      recall_auto_enabled: false,
      downloaded_bytes: 0,
      total_bytes: 0,
    };
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({ running: false, setup });
    embeddingsService.postApiV1EmbeddingsSetup.mockImplementation(async () => {
      embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
        runningStatus(1, { setup: { ...setup, enabled: true, action: "" } }),
      );
      throw new ApiError(409, "embedding build already running");
    });
    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();
    [...document.body.querySelectorAll("button")]
      .find((b) => b.textContent?.trim() === "Turn on")!
      .click();
    await settle();
    expect(document.body.textContent).toContain("Indexing");
    expect(document.body.textContent).not.toContain("embedding build already running");
    expect(document.body.querySelector('[role="alert"]')).toBeNull();
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      runningStatus(2, { setup: { ...setup, enabled: true, action: "" } }),
    );
    await settle(2000);
    expect(document.body.textContent).toContain("Indexing 2 of");
    unmount(component);
  });

  it.each([true, false])(
    "shows indexing progress with estimate_ready %s",
    async (estimateReady) => {
      embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
        runningStatus(200, {
          estimate_ready: estimateReady,
          rate_per_second: 50,
          eta_milliseconds: 16_000,
        }),
      );

      const component = mount(EmbeddingsSettings, { target: document.body });
      try {
        await settle();
        const text = document.body.textContent ?? "";
        expect(text).toContain("test-embed-model");
        expect(text).toContain("256");
        expect(text).toContain("Indexing 200 of 1,000 text sections");
        expect(text).toContain("Elapsed 5s");
        if (estimateReady) {
          expect(text).toContain("under a minute left");
          expect(text).toContain("50 text sections/s");
        } else {
          expect(text).not.toContain("under a minute left");
          expect(text).not.toContain("50 text sections/s");
        }
        const progressbars = document.body.querySelectorAll('[role="progressbar"]');
        expect(progressbars).toHaveLength(1);
        expect(progressbars[0]?.getAttribute("aria-valuenow")).toBe("200");
        expect(progressbars[0]?.getAttribute("aria-valuemax")).toBe("1000");
      } finally {
        unmount(component);
      }
    },
  );

  it("formats indexing numbers and time in the selected language, not the browser's", async () => {
    vi.spyOn(navigator, "language", "get").mockReturnValue("en-US");
    vi.spyOn(navigator, "languages", "get").mockReturnValue(["en-US"]);
    setLocale("fr");
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      runningStatus(1200, { total: 3400, estimate_ready: true, eta_milliseconds: 2 * 3_600_000 }),
    );
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      expect(document.body.textContent).toMatch(/Indexation de 1\s200 sur 3\s400/);
      expect(document.body.textContent).toMatch(/environ 2\sheures/);
    } finally {
      unmount(component);
      setLocale("en");
    }
  });

  it("shows the scanning state without inventing totals", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      runningStatus(0, { phase: "scanning", total: 0 }),
    );

    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();

    expect(document.body.textContent).toContain("Scanning");
    expect(document.body.textContent).toContain("the total amount of work is not known yet");
    expect(document.body.textContent).not.toContain("of 0");
    expect(document.body.querySelector('[role="progressbar"]')).toBeNull();

    unmount(component);
  });

  it("switches to the completed summary and refetches generations when the build finishes", async () => {
    let current: VectorBuildStatus = runningStatus(900);
    embeddingsService.getApiV1EmbeddingsStatus.mockImplementation(() => Promise.resolve(current));

    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();
    const generationCallsWhileRunning =
      embeddingsService.getApiV1EmbeddingsGenerations.mock.calls.length;

    current = {
      setup: runningStatus(0).setup,
      running: false,
      build_id: 1,
      started_at: "2026-07-11T10:00:00Z",
      done: 1000,
      total: 1000,
      eta_milliseconds: 0,
      model: "test-embed-model",
      dimension: 256,
      last_result: {
        Fingerprint: "fp-1",
        Activated: true,
        Refresh: { Upserted: 5, Deleted: 0, Unchanged: 100 },
        Repair: {
          scanned: false,
          scan_complete: false,
          documents: 0,
          chunks: 0,
          failed: 0,
          remaining: 0,
          remaining_known: false,
        },
        Fill: { Documents: 12, Chunks: 345, Skipped: 0, Stale: 0 },
      },
    };
    embeddingsService.getApiV1EmbeddingsGenerations.mockResolvedValue({
      generations: [{ ...BUILDING_GENERATION, state: "active", embedded: 100, missing: 0 }],
    });
    await settle(2000);

    const text = document.body.textContent ?? "";
    expect(text).toContain("Completed");
    expect(text).toContain("new generation activated");
    expect(text).toContain("345");
    expect(text).toContain("Active");
    expect(text).toContain("100 embedded");
    expect(embeddingsService.getApiV1EmbeddingsGenerations.mock.calls.length).toBeGreaterThan(
      generationCallsWhileRunning,
    );

    unmount(component);
  });

  it("shows the last build error when idle after a failure", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue({
      running: false,
      done: 0,
      total: 0,
      eta_milliseconds: 0,
      model: "test-embed-model",
      dimension: 256,
      setup: runningStatus(0).setup,
      last_error: "encode batch: connection refused",
    });

    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();

    expect(document.body.textContent).toContain("encode batch: connection refused");
    expect(document.body.querySelector(".kit-search-by-meaning")?.textContent).toMatch(
      /Search by meaning\s+On\s*$/,
    );

    unmount(component);
  });

  it("renders the unavailable state from a 501 and stops polling", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValue(
      new ApiError(501, "vector serving disabled: vectors.write.lock held"),
    );

    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();

    expect(document.body.textContent).toContain(
      "Semantic search embeddings are not available on this server.",
    );
    expect(document.body.textContent).toContain("vector serving disabled: vectors.write.lock held");

    const calls = embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length;
    await settle(10 * 60_000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBe(calls);

    unmount(component);
  });

  it("polls fast while running, slowly while idle, and not at all when hidden or unmounted", async () => {
    let current: VectorBuildStatus = runningStatus(100);
    embeddingsService.getApiV1EmbeddingsStatus.mockImplementation(() => Promise.resolve(current));

    const component = mount(EmbeddingsSettings, { target: document.body });
    await settle();
    const afterMount = embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length;
    expect(afterMount).toBe(1);

    // Active cadence: a running build is polled every 2s.
    await settle(2000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBe(2);

    // Idle cadence: after the build finishes, 2s ticks stop...
    current = {
      setup: runningStatus(0).setup,
      running: false,
      done: 0,
      total: 0,
      eta_milliseconds: 0,
      model: "test-embed-model",
      dimension: 256,
    };
    await settle(2000);
    const idleBase = embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length;
    await settle(10_000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBe(idleBase);
    // ...but a slow poll still notices externally started builds.
    await settle(60_000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBeGreaterThan(idleBase);

    // Hidden page: polling stops entirely.
    Object.defineProperty(document, "hidden", {
      configurable: true,
      get: () => true,
    });
    document.dispatchEvent(new Event("visibilitychange"));
    const hiddenBase = embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length;
    await settle(10 * 60_000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBe(hiddenBase);

    // Visible again: an immediate refresh resumes the loop.
    Object.defineProperty(document, "hidden", {
      configurable: true,
      get: () => false,
    });
    document.dispatchEvent(new Event("visibilitychange"));
    await settle();
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBeGreaterThan(
      hiddenBase,
    );

    // Unmount: no further polling.
    unmount(component);
    const afterUnmount = embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length;
    await settle(10 * 60_000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBe(afterUnmount);
  });

  it("skips generation fetches and keeps polling while setup is busy at startup", async () => {
    let current: VectorBuildStatus = {
      running: false,
      done: 0,
      total: 0,
      eta_milliseconds: 0,
      setup: {
        enabled: true,
        action: "",
        provider: "built-in",
        busy: true,
        installing: false,
        missing_bytes: 0,
        recall_auto_enabled: false,
        downloaded_bytes: 0,
        total_bytes: 0,
      },
    };
    embeddingsService.getApiV1EmbeddingsStatus.mockImplementation(() => Promise.resolve(current));
    embeddingsService.getApiV1EmbeddingsGenerations.mockRejectedValueOnce(
      new ApiError(501, "search by meaning is still starting; try again in a few seconds"),
    );

    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      expect(embeddingsService.getApiV1EmbeddingsGenerations).not.toHaveBeenCalled();

      // Finish startup: busy clears, and the next poll loads generations cleanly.
      embeddingsService.getApiV1EmbeddingsGenerations.mockReset();
      embeddingsService.getApiV1EmbeddingsGenerations.mockResolvedValue({
        generations: [{ ...BUILDING_GENERATION, state: "active", embedded: 100, missing: 0 }],
      });
      current = {
        ...current,
        setup: {
          ...current.setup!,
          busy: false,
        },
        model: "test-embed-model",
        dimension: 256,
      };
      await settle(2000);
      expect(embeddingsService.getApiV1EmbeddingsGenerations).toHaveBeenCalledTimes(1);
      expect(document.body.textContent).toContain("100 embedded");
    } finally {
      unmount(component);
    }
  });

  function click(label: string): void {
    [...document.body.querySelectorAll("button")]
      .find((b) => b.textContent?.trim() === label)!
      .click();
  }

  it("recovers a failed status read on Retry", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValueOnce(new Error("status down"));
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(10));
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      expect(document.body.textContent).toContain("status down");
      click("Retry");
      await settle();
      expect(document.body.textContent).not.toContain("status down");
      expect(document.body.textContent).toContain("test-embed-model");
    } finally {
      unmount(component);
    }
  });

  it("shows the build's progress after Retry build", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      runningStatus(0, { running: false, last_error: "model crashed" }),
    );
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(10));
    embeddingsService.postApiV1EmbeddingsBuild.mockResolvedValue({});
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      click("Retry build");
      await settle();
      expect(embeddingsService.postApiV1EmbeddingsBuild).toHaveBeenCalledWith({});
      expect(document.body.textContent).not.toContain("model crashed");
      expect(document.body.textContent).not.toContain("Retry build");
      expect(document.body.textContent).toContain("Indexing 10 of");
    } finally {
      unmount(component);
    }
  });

  it("shows an already running build after Retry build without a flash", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      runningStatus(0, { running: false, last_error: "model crashed" }),
    );
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(10));
    embeddingsService.postApiV1EmbeddingsBuild.mockRejectedValue(
      new ApiError(409, "an embeddings build is already running"),
    );
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      click("Retry build");
      await settle();
      expect(getFlashMessage()).toBeFalsy();
      expect(document.body.textContent).not.toContain("model crashed");
      expect(document.body.textContent).not.toContain("Retry build");
      expect(document.body.textContent).toContain("Indexing 10 of");
    } finally {
      dismissFlash();
      unmount(component);
    }
  });

  it("flashes why Retry build could not start a build and keeps the button", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      runningStatus(0, { running: false, last_error: "model crashed" }),
    );
    embeddingsService.postApiV1EmbeddingsBuild.mockRejectedValue(
      new ApiError(500, "model not found"),
    );
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      click("Retry build");
      await settle();
      expect(getFlashMessage()).toBe("model not found");
      expect(document.body.textContent).toContain("model crashed");
      expect(document.body.textContent).toContain("Retry build");
    } finally {
      dismissFlash();
      unmount(component);
    }
  });

  function turnOffButton(): HTMLButtonElement | undefined {
    return [...document.body.querySelectorAll("button")].find(
      (b) => b.textContent?.trim() === "Turn off",
    );
  }

  const onSetup = { ...runningStatus(0).setup!, can_turn_off: true };
  const idle = (setup: Partial<typeof onSetup> = {}) =>
    runningStatus(0, { running: false, setup: { ...onSetup, ...setup } });

  it.each([
    ["on", idle(), true],
    ["on a server", idle({ provider: "configured", server: "embed.example.test:4600" }), true],
    ["on Ollama", idle({ provider: "ollama" }), true],
    ["indexing", runningStatus(10, { setup: onSetup }), true],
    ["failed start", idle({ action: "turn-on", error: "download interrupted" }), true],
    ["downloading", idle({ busy: true }), false],
    ["installing", runningStatus(0, { setup: { ...onSetup, installing: true } }), false],
    ["not allowed", idle({ can_turn_off: false }), false],
  ])("offers Turn off when %s: %#", async (_name, current, offered) => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(current);
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      expect(turnOffButton() !== undefined).toBe(offered);
    } finally {
      unmount(component);
    }
  });

  it("turns off with one request and returns to Off", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      runningStatus(10, { setup: onSetup }),
    );
    let finish!: () => void;
    embeddingsService.deleteApiV1EmbeddingsSetup.mockReturnValue(
      new Promise<void>((resolve) => (finish = resolve)),
    );
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      turnOffButton()!.click();
      await settle();
      expect(turnOffButton()!.disabled).toBe(true);
      turnOffButton()!.click();
      expect(embeddingsService.deleteApiV1EmbeddingsSetup).toHaveBeenCalledTimes(1);
      embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
        idle({ enabled: false, action: "turn-on", can_turn_off: false }),
      );
      finish();
      await settle();
      expect(turnOffButton()).toBeUndefined();
      const row = document.body.querySelector(".kit-search-by-meaning")!;
      expect(row.textContent).toContain("Turn on");
      expect(document.body.textContent).not.toContain("test-embed-model");
    } finally {
      unmount(component);
    }
  });

  it.each([
    ["semantic", "fulltext"],
    ["hybrid", "hybrid"],
  ] as const)("leaves %s search on %s after Turn off", async (before, after) => {
    searchStore.setMode(before);
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(idle());
    embeddingsService.deleteApiV1EmbeddingsSetup.mockResolvedValue(undefined);
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      turnOffButton()!.click();
      await settle();
      expect(searchStore.mode).toBe(after);
    } finally {
      searchStore.setMode("fulltext");
      unmount(component);
    }
  });

  it("shows why Turn off failed and stays On", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(idle());
    embeddingsService.deleteApiV1EmbeddingsSetup.mockRejectedValue(
      new ApiError(500, "config file is read-only"),
    );
    const component = mount(EmbeddingsSettings, { target: document.body });
    try {
      await settle();
      turnOffButton()!.click();
      await settle();
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "config file is read-only",
      );
      expect(turnOffButton()!.disabled).toBe(false);
      expect(document.body.querySelector(".kit-search-by-meaning")?.textContent).toMatch(
        /Search by meaning\s+On\s*$/,
      );
    } finally {
      unmount(component);
    }
  });
});
