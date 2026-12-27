// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { flushSync, mount, unmount } from "svelte";
import { fireEvent, screen } from "@testing-library/svelte";
import { EmbeddingsService } from "../../api/generated/index.js";
import type { VectorBuildStatus } from "../../api/generated/index.js";
import { ApiError } from "../../api/runtime.js";

vi.mock("../../api/runtime.js", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...orig,
  };
});

vi.mock("../../api/generated/index.js", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index.js")>();
  return {
    ...orig,
    EmbeddingsService: {
      getApiV1EmbeddingsStatus: vi.fn(),
      postApiV1EmbeddingsBuild: vi.fn(),
      postApiV1EmbeddingsSetup: vi.fn(),
    },
  };
});

// @ts-ignore
import SemanticSetupHelp from "./SemanticSetupHelp.svelte";
import { __resetResolvedBuildIds } from "./semanticSetupRetries.js";

const embeddingsService = EmbeddingsService as unknown as {
  getApiV1EmbeddingsStatus: ReturnType<typeof vi.fn>;
  postApiV1EmbeddingsBuild: ReturnType<typeof vi.fn>;
  postApiV1EmbeddingsSetup: ReturnType<typeof vi.fn>;
};

function idleStatus(overrides: Partial<VectorBuildStatus> = {}): VectorBuildStatus {
  return {
    running: false,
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
    done: 0,
    total: 0,
    eta_milliseconds: 0,
    ...overrides,
  };
}

function runningStatus(
  done: number,
  total: number,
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
    phase: "embedding",
    done,
    total,
    eta_milliseconds: 0,
    ...overrides,
  };
}

function completedResult(): VectorBuildStatus["last_result"] {
  return {
    Fingerprint: "fp-1",
    Activated: true,
    Refresh: { Upserted: 1, Deleted: 0, Unchanged: 0 },
    Repair: {
      scanned: false,
      scan_complete: false,
      documents: 0,
      chunks: 0,
      failed: 0,
      remaining: 0,
      remaining_known: false,
    },
    Fill: { Documents: 1, Chunks: 2, Skipped: 0, Stale: 0 },
  };
}

describe("SemanticSetupHelp", () => {
  const writeText = vi.fn();
  let clipboardDescriptor: PropertyDescriptor | undefined;

  beforeEach(() => {
    clipboardDescriptor = Object.getOwnPropertyDescriptor(navigator, "clipboard");
    vi.useFakeTimers();
    // The one-auto-retry-per-build ledger is module-level, so isolate it.
    __resetResolvedBuildIds();
    embeddingsService.getApiV1EmbeddingsStatus.mockReset();
    embeddingsService.postApiV1EmbeddingsBuild.mockReset();
    embeddingsService.postApiV1EmbeddingsSetup.mockReset();
    writeText.mockReset();
    writeText.mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: { writeText },
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    if (clipboardDescriptor) Object.defineProperty(navigator, "clipboard", clipboardDescriptor);
    else Reflect.deleteProperty(navigator, "clipboard");
    vi.restoreAllMocks();
    document.body.innerHTML = "";
  });

  async function settle(ms = 0): Promise<void> {
    await vi.advanceTimersByTimeAsync(ms);
    flushSync();
  }

  function text(): string {
    return document.body.textContent ?? "";
  }

  function mountHelp(onResolved = vi.fn(), searchDetail: string | null = null) {
    const component = mount(SemanticSetupHelp, {
      target: document.body,
      props: { onResolved, searchDetail },
    });
    return { component, onResolved };
  }

  it("keeps build polling quiet while hidden and resumes when visible", async () => {
    const visibility = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(1, 10));
    const { component } = mountHelp();
    try {
      await settle();
      expect(embeddingsService.getApiV1EmbeddingsStatus).toHaveBeenCalledOnce();
      visibility.mockReturnValue(true);
      await settle(15 * 60_000);
      expect(embeddingsService.getApiV1EmbeddingsStatus).toHaveBeenCalledOnce();
      visibility.mockReturnValue(false);
      await settle(2000);
      expect(embeddingsService.getApiV1EmbeddingsStatus).toHaveBeenCalledTimes(2);
    } finally {
      unmount(component);
      visibility.mockRestore();
    }
    await settle(4000);
    expect(embeddingsService.getApiV1EmbeddingsStatus).toHaveBeenCalledTimes(2);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("shows the config walkthrough when the daemon has no embeddings manager", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValue(
      new ApiError(501, "embeddings manager not available"),
    );

    const { component } = mountHelp();
    await settle();

    expect(text()).toContain("Semantic search isn't set up");
    expect(text()).toContain("[vector]");
    expect(text()).toContain("enabled = true");
    expect(text()).toContain("agentsview index embeddings build");
    expect(text()).toContain(
      "Already using Nomic with Ollama? Follow the full recipe to keep your index when switching to the shared local server.",
    );
    const guide = document.body.querySelector<HTMLAnchorElement>("a");
    expect(guide?.getAttribute("href")).toBe(
      "https://agentsview.io/docs/semantic-search/#named-embeddings-servers",
    );

    const configCopy = screen.getByRole("button", { name: "Copy config snippet" });
    configCopy.click();
    await settle();
    expect(writeText).toHaveBeenCalledWith("[vector]\nenabled = true");
    const commandCopy = screen.getByRole("button", {
      name: "Copy command: agentsview index embeddings build",
    });
    await fireEvent.keyDown(commandCopy, { key: "Enter" });
    await settle();
    expect(writeText).toHaveBeenCalledWith("agentsview index embeddings build");
    expect(text()).toContain("Copied!");

    unmount(component);
  });

  it("reports a failed command copy without claiming success", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValue(
      new ApiError(501, "embeddings manager not available"),
    );
    writeText.mockRejectedValue(new Error("Clipboard unavailable"));
    const originalExecCommand = Object.getOwnPropertyDescriptor(document, "execCommand");
    Object.defineProperty(document, "execCommand", {
      configurable: true,
      value: vi.fn(() => false),
    });
    const { component } = mountHelp();
    try {
      await settle();
      screen
        .getByRole("button", { name: "Copy command: agentsview index embeddings build" })
        .click();
      await settle();
      expect(writeText).toHaveBeenCalledWith("agentsview index embeddings build");
      expect(screen.getByRole("status").textContent).toBe("Couldn't copy");
      expect(text()).not.toContain("Copied!");
    } finally {
      unmount(component);
      if (originalExecCommand) Object.defineProperty(document, "execCommand", originalExecCommand);
      else Reflect.deleteProperty(document, "execCommand");
    }
  });

  it("refreshes setup after turning on the built-in server", async () => {
    const setup = {
      enabled: false,
      action: "turn-on",
      provider: "built-in",
      missing_bytes: 295000000,
      recall_auto_enabled: false,
      busy: false,
      installing: false,
      downloaded_bytes: 0,
      total_bytes: 0,
    };
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(idleStatus({ setup }));
    embeddingsService.postApiV1EmbeddingsSetup.mockResolvedValue({ started: true });
    const { component } = mountHelp();
    await settle();
    expect(text()).toContain("Downloads 295 MB");
    [...document.body.querySelectorAll("button")]
      .find((b) => b.textContent?.trim() === "Turn on")!
      .click();
    await settle();
    expect(embeddingsService.postApiV1EmbeddingsSetup).toHaveBeenCalledTimes(1);
    expect(embeddingsService.getApiV1EmbeddingsStatus).toHaveBeenCalledTimes(2);
    unmount(component);
  });

  it("reruns the search when the download it was watching finishes", async () => {
    const downloading = idleStatus();
    downloading.setup!.installing = true;
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(downloading);
    const { component, onResolved } = mountHelp();
    await settle();
    expect(onResolved).not.toHaveBeenCalled();

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(idleStatus());
    await settle(2000);
    expect(onResolved).toHaveBeenCalledOnce();
    expect(text()).not.toContain("Build embeddings");

    unmount(component);
  });

  it("reruns the search after the rebuild that follows a model repair", async () => {
    const downloading = idleStatus({ last_error: "the local model is missing" });
    downloading.setup!.installing = true;
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(downloading);
    // The download is done, but the daemon has not started its rebuild yet.
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      idleStatus({ last_error: "the local model is missing" }),
    );
    const first = mountHelp();
    await settle();
    await settle(2000);
    expect(first.onResolved).toHaveBeenCalledOnce();
    unmount(first.component);
    document.body.innerHTML = "";

    // The rerun search still has no index, so the palette mounts a new panel.
    const { component, onResolved } = mountHelp();
    await settle();

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(5, 10));
    await settle(2000);
    expect(text()).not.toContain("Embeddings build failed");
    expect(document.body.querySelector('[role="progressbar"]')).not.toBeNull();

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(idleStatus({ build_id: 2 }));
    await settle(2000);
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(component);
  });

  it("says the search is unavailable while the model download is failing", async () => {
    const reason =
      "semantic search not available: the local model is missing; the AgentsView daemon downloads it";
    const failing = idleStatus();
    failing.setup!.error = "download failed";
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(failing);

    const { component } = mountHelp(vi.fn(), reason);
    await settle();

    expect(text()).toContain("Search unavailable");
    expect(text()).toContain(reason);
    expect(text()).toContain("download failed");

    unmount(component);
  });

  it("keeps rechecking a failed download and reruns the search once it clears", async () => {
    const failing = idleStatus();
    failing.setup!.error = "download failed";
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(failing);
    const { component, onResolved } = mountHelp();
    await settle();
    await settle(4000);
    expect(embeddingsService.getApiV1EmbeddingsStatus.mock.calls.length).toBeGreaterThan(1);
    expect(onResolved).not.toHaveBeenCalled();

    // A build that failed for want of the model leaves its error behind.
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      idleStatus({ last_error: "the local model is missing" }),
    );
    await settle(2000);
    expect(onResolved).toHaveBeenCalledOnce();
    expect(text()).not.toContain("Embeddings build failed");

    unmount(component);
  });

  it("shows a specific unavailable reason verbatim instead of the walkthrough", async () => {
    const reason =
      "vector serving is disabled for this daemon run: another process held " +
      "vectors.write.lock at startup; wait for it to finish, then restart the daemon";
    embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValue(new ApiError(501, reason));

    const { component } = mountHelp();
    await settle();

    expect(text()).toContain("Semantic search is disabled");
    expect(text()).toContain(reason);
    expect(text()).not.toContain("enabled = true");

    unmount(component);
  });

  it.each([
    [
      "no matching generation",
      "semantic search not available: semantic search: PG has no embedding " +
        "generation matching fingerprint abc123 (present: def456); run " +
        "'agentsview replica pg push' from a machine with a matching " +
        "[vector.embeddings] config",
    ],
    [
      "missing generation chunk table",
      "semantic search not available: semantic search: PG generation 7 " +
        "matches fingerprint abc123 but its chunk table is missing " +
        "(interrupted push?); re-run 'agentsview replica pg push' from a machine " +
        "with a matching [vector.embeddings] config",
    ],
  ])(
    "shows the PostgreSQL %s reason when the status probe is generically unavailable",
    async (_name, reason) => {
      embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValue(
        new ApiError(501, "embeddings manager not available"),
      );

      const { component } = mountHelp(vi.fn(), reason);
      await settle();

      expect(text()).toContain("Semantic search is disabled");
      expect(text()).toContain(reason);
      expect(text()).not.toContain("enabled = true");
      expect(text()).not.toContain("agentsview index embeddings build");

      unmount(component);
    },
  );

  it("offers a build button when configured but not built, and resolves after the build", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus());

    const { component, onResolved } = mountHelp();
    await settle();

    expect(text()).toContain("Semantic index not built yet");
    const build = [...document.body.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Build embeddings"),
    );
    expect(build).toBeDefined();

    embeddingsService.postApiV1EmbeddingsBuild.mockResolvedValueOnce({
      started: true,
    });
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(runningStatus(500, 1000));
    build!.click();
    await settle();
    expect(embeddingsService.postApiV1EmbeddingsBuild).toHaveBeenCalledWith({});

    await settle(2000);

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({ last_result: undefined }),
    );
    await settle(2000);
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(component);
  });

  it("shows a specific search 501 reason verbatim in the ready state", async () => {
    const stale =
      "semantic search not available: index is stale (embedding config " +
      "changed): if it isn't rebuilding automatically, run " +
      "'agentsview index embeddings build'";
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus());

    const { component } = mountHelp(vi.fn(), stale);
    await settle();

    expect(text()).toContain("Semantic index not built yet");
    expect(text()).toContain(stale);
    expect(text()).not.toContain(
      "Semantic search is configured, but the embeddings index hasn't been built",
    );

    unmount(component);
  });

  it("replaces the generic search 501 message with localized ready copy", async () => {
    const generic =
      "semantic search not available: run 'agentsview index embeddings build' or turn it on in Settings → Embeddings → Turn on";
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus());

    const { component } = mountHelp(vi.fn(), generic);
    await settle();

    expect(text()).toContain(
      "Semantic search is configured, but the embeddings index hasn't been built",
    );
    expect(text()).not.toContain(generic);

    unmount(component);
  });

  it("surfaces a build failure returned by the initial status probe", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({ last_error: "background build failed" }),
    );

    const { component, onResolved } = mountHelp();
    await settle();

    expect(text()).toContain("Embeddings build failed");
    expect(text()).toContain("background build failed");
    expect(text()).not.toContain("Build embeddings");
    expect(onResolved).not.toHaveBeenCalled();

    unmount(component);
  });

  it("retries the search when the initial status probe sees a completed build", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({
        last_result: {
          Fingerprint: "fp-1",
          Activated: true,
          Refresh: { Upserted: 1, Deleted: 0, Unchanged: 0 },
          Repair: {
            scanned: false,
            scan_complete: false,
            documents: 0,
            chunks: 0,
            failed: 0,
            remaining: 0,
            remaining_known: false,
          },
          Fill: { Documents: 1, Chunks: 2, Skipped: 0, Stale: 0 },
        },
      }),
    );

    const { component, onResolved } = mountHelp();
    await settle();

    expect(onResolved).toHaveBeenCalledOnce();
    expect(text()).not.toContain("Build embeddings");

    unmount(component);
  });

  it("watches an already-running build instead of failing on 409", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus());

    const { component, onResolved } = mountHelp();
    await settle();

    embeddingsService.postApiV1EmbeddingsBuild.mockRejectedValueOnce(
      new ApiError(409, "an embeddings build is already running"),
    );
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus());
    const build = [...document.body.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Build embeddings"),
    );
    build!.click();
    await settle();

    await settle(2000);
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(component);
  });

  it("jumps straight to progress when a build is already running at mount", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(runningStatus(250, 1000));

    const { component } = mountHelp();
    await settle();

    expect(document.body.querySelector('[role="progressbar"]')?.getAttribute("aria-valuenow")).toBe(
      "250",
    );

    unmount(component);
  });

  it("surfaces the build's failure message when the build ends in error", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      runningStatus(0, 0, { phase: "scanning" }),
    );

    const { component, onResolved } = mountHelp();
    await settle();

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({ last_error: "embeddings endpoint refused the connection" }),
    );
    await settle(2000);

    expect(text()).toContain("Embeddings build failed");
    expect(text()).toContain("embeddings endpoint refused the connection");
    expect(onResolved).not.toHaveBeenCalled();

    unmount(component);
  });

  it("auto-resolves a historical build only once across remounts of the same build", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValue(
      idleStatus({ build_id: 1, last_result: completedResult() }),
    );

    const onResolved = vi.fn();
    const first = mountHelp(onResolved);
    await settle();
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(first.component);
    document.body.innerHTML = "";

    // The command palette remounts a fresh component when the retried search
    // 501s again. The same build_id must not trigger another auto-resolve;
    // the panel shows setup controls instead of looping.
    const second = mountHelp(onResolved);
    await settle();
    expect(onResolved).toHaveBeenCalledOnce();
    expect(text()).toContain("Semantic index not built yet");
    const build = [...document.body.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Build embeddings"),
    );
    expect(build).toBeDefined();

    unmount(second.component);
  });

  it("auto-resolves again when the same build_id comes from a restarted daemon", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({
        build_id: 1,
        started_at: "2026-07-19T10:00:00Z",
        last_result: completedResult(),
      }),
    );

    const onResolved = vi.fn();
    const first = mountHelp(onResolved);
    await settle();
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(first.component);
    document.body.innerHTML = "";

    // build_id is daemon-process-local: after a daemon restart its first
    // build is build_id 1 again, distinguished only by started_at. That
    // fresh build must still get its automatic retry.
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({
        build_id: 1,
        started_at: "2026-07-19T11:30:00Z",
        last_result: completedResult(),
      }),
    );
    const second = mountHelp(onResolved);
    await settle();
    expect(onResolved).toHaveBeenCalledTimes(2);

    unmount(second.component);
  });

  it("auto-resolves again when a later build_id appears after remount", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({ build_id: 1, last_result: completedResult() }),
    );

    const onResolved = vi.fn();
    const first = mountHelp(onResolved);
    await settle();
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(first.component);
    document.body.innerHTML = "";

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({ build_id: 2, last_result: completedResult() }),
    );
    const second = mountHelp(onResolved);
    await settle();
    expect(onResolved).toHaveBeenCalledTimes(2);

    unmount(second.component);
  });

  it("recovers from a persisted build error by starting a new build on retry", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(
      idleStatus({ last_error: "background build failed" }),
    );

    const { component, onResolved } = mountHelp();
    await settle();
    expect(text()).toContain("Embeddings build failed");

    const retry = [...document.body.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Retry"),
    );
    expect(retry).toBeDefined();

    embeddingsService.postApiV1EmbeddingsBuild.mockResolvedValueOnce({
      started: true,
    });
    retry!.click();
    await settle();
    // Retry starts a build even though the daemon still reports the old
    // last_error; re-probing alone could never clear it.
    expect(embeddingsService.postApiV1EmbeddingsBuild).toHaveBeenCalledWith({});

    // The new build finishes cleanly (a later build_id, no last_error), which
    // resolves despite the stale last_error that first put us in "failed".
    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus({ build_id: 5 }));
    await settle(2000);
    expect(onResolved).toHaveBeenCalledOnce();

    unmount(component);
  });

  it("re-probes rather than building when the failure came from the status call", async () => {
    embeddingsService.getApiV1EmbeddingsStatus.mockRejectedValueOnce(new Error("network down"));

    const { component } = mountHelp();
    await settle();
    expect(text()).toContain("Embeddings build failed");

    const retry = [...document.body.querySelectorAll("button")].find((b) =>
      b.textContent?.includes("Retry"),
    );
    expect(retry).toBeDefined();

    embeddingsService.getApiV1EmbeddingsStatus.mockResolvedValueOnce(idleStatus());
    retry!.click();
    await settle();
    expect(embeddingsService.getApiV1EmbeddingsStatus).toHaveBeenCalledTimes(2);
    expect(embeddingsService.postApiV1EmbeddingsBuild).not.toHaveBeenCalled();
    expect(text()).toContain("Semantic index not built yet");

    unmount(component);
  });
});
