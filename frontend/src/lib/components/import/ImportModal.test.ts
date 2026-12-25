import { reportSyncFailed } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({
  reportSyncFailed: vi.fn(),
}));
// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import { tick } from "svelte";
import ImportModal from "./ImportModal.svelte";
import { m } from "../../i18n/index.js";
import { setLocale } from "../../paraglide/runtime.js";
import { ApiError } from "../../api/runtime.js";
import { importChatGPT, importClaudeAI } from "../../api/client.js";
import { sync as syncState } from "../../stores/sync.svelte.js";
import { browserSync } from "../../stores/browserSync.svelte.js";

const host = vi.hoisted(() => ({ connect: vi.fn(), close: vi.fn(), fetch: vi.fn() }));
const getBrowserHost = vi.hoisted(() => vi.fn());
const isRemoteConnection = vi.hoisted(() => vi.fn());
const chromeStatus = vi.hoisted(() => vi.fn());
const chromeSetup = vi.hoisted(() => vi.fn());
const listChatGPTProjects = vi.hoisted(() => vi.fn());
const saveChatGPTProject = vi.hoisted(() => vi.fn());
const saveChatGPTProjectSelection = vi.hoisted(() => vi.fn());
const removeChatGPTProject = vi.hoisted(() => vi.fn());
const syncBrowser = vi.hoisted(() => vi.fn());
vi.mock("../../api/browserHost.js", async (original) => ({
  ...(await original<typeof import("../../api/browserHost.js")>()),
  getBrowserHost,
}));
vi.mock("../../api/runtime.js", async (original) => ({
  ...(await original<typeof import("../../api/runtime.js")>()),
  isRemoteConnection,
}));
vi.mock("../../api/generated/index.js", async (original) => ({
  ...(await original<typeof import("../../api/generated/index.js")>()),
  ImportService: {
    getApiV1ImportClaudeAiChrome: chromeStatus,
    postApiV1ImportClaudeAiChrome: chromeSetup,
    getApiV1ImportChatgptProjects: listChatGPTProjects,
    postApiV1ImportChatgptProjects: saveChatGPTProject,
    putApiV1ImportChatgptProjectsSelection: saveChatGPTProjectSelection,
    deleteApiV1ImportChatgptProjectsById: removeChatGPTProject,
  },
}));
vi.mock("../../api/client.js", async (original) => ({
  relayHost: (await original<typeof import("../../api/client.js")>()).relayHost,
  connectClaudeAI: (browser: typeof host) => browser.connect(),
  syncBrowser,
  importClaudeAI: vi.fn(),
  importChatGPT: vi.fn(),
}));
const ready = { connected: true };
const stats = { imported: 12, updated: 3, skipped: 297, errors: 0 };
const props = () => ({ open: true, onclose: vi.fn(), onimported: vi.fn() });
const syncButton = () => screen.getByRole("button", { name: m.import_sync() }) as HTMLButtonElement;
const setupButton = () =>
  screen.getByRole("button", { name: m.import_sync_setup() }) as HTMLButtonElement;
const folder = "/home/me/.agentsview/chrome/extension";
async function clickSync() {
  await waitFor(() => expect(syncButton().disabled).toBe(false));
  await fireEvent.click(syncButton());
}
async function expectMissingLauncher() {
  await waitFor(() => expect(screen.getByText(m.import_sync_launcher_missing())).toBeTruthy());
}
beforeEach(() => {
  vi.spyOn(syncState, "readOnly", "get").mockReturnValue(false);
  isRemoteConnection.mockReturnValue(false);
  getBrowserHost.mockReturnValue(undefined);
  chromeStatus.mockResolvedValue(ready);
  listChatGPTProjects.mockResolvedValue({
    projects: [],
    selected_project_ids: [],
    include_regular: true,
  });
  saveChatGPTProjectSelection.mockResolvedValue(undefined);
  syncBrowser.mockResolvedValue(stats);
  void setLocale("en", { reload: false });
});
afterEach(() => {
  browserSync.stop();
  browserSync.dismiss();
  vi.useRealTimers();
  vi.resetAllMocks();
  vi.restoreAllMocks();
  void setLocale("en", { reload: false });
});

it("disables Sync while checking, then shows the live connection", async () => {
  let resolve!: (status: typeof ready) => void;
  chromeStatus.mockReturnValue(
    new Promise((r) => {
      resolve = r;
    }),
  );
  render(ImportModal, props());
  expect(syncButton().disabled).toBe(true);
  expect(screen.queryByText("Connected")).toBeNull();
  resolve(ready);
  await waitFor(() => expect(syncButton().disabled).toBe(false));
  expect(screen.getByText("Connected")).toBeTruthy();
  expect(
    screen.getByText(
      "Sync opens a background claude.ai tab if none is open. The tab stays open after Sync.",
    ),
  ).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Sign in" })).toBeNull();
});

it("shows recovery for a missing launcher after an extension update", async () => {
  syncBrowser.mockRejectedValueOnce(
    new ApiError(0, "Server error text", "chrome_host_update_required"),
  );
  render(ImportModal, props());
  await clickSync();
  chromeStatus.mockResolvedValue({ connected: false, launcher_program_missing: true });
  await fireEvent.focus(window);
  await expectMissingLauncher();
  expect(screen.queryByText(m.import_sync_update_app())).toBeNull();
  expect(screen.getByText("Update needed")).toBeTruthy();
});

it.each([
  {
    state: "disconnected",
    disconnected: true,
  },
  {
    state: "extension-update",
    disconnected: false,
  },
])("sets up Chrome from the card when $state", async ({ disconnected }) => {
  let resolve!: (out: { folder: string }) => void;
  chromeSetup.mockReturnValue(
    new Promise((r) => {
      resolve = r;
    }),
  );
  const clipboardDescriptor = Object.getOwnPropertyDescriptor(navigator, "clipboard");
  const writeText = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  try {
    if (disconnected) {
      chromeStatus.mockResolvedValue({ connected: false });
      render(ImportModal, props());
    } else {
      syncBrowser.mockRejectedValueOnce(
        new ApiError(0, "Server error text", "chrome_host_update_required"),
      );
      render(ImportModal, props());
      await clickSync();
    }
    await waitFor(() => expect(setupButton()).toBeTruthy());
    expect(syncButton().disabled).toBe(disconnected);
    expect(screen.queryByText(m.import_sync_extension_folder())).toBeNull();
    await fireEvent.click(setupButton());
    expect(setupButton().getAttribute("aria-busy")).toBe("true");
    resolve({ folder });
    await waitFor(() => expect(screen.getByText(m.import_sync_extension_folder())).toBeTruthy());
    expect(setupButton().getAttribute("aria-busy")).toBeNull();
    expect(screen.getByText(m.import_sync_setup_load({ url: "chrome://extensions" }))).toBeTruthy();
    if (!disconnected) {
      expect(screen.queryByText(/Set up Chrome to update it/)).toBeNull();
    }
    await fireEvent.click(screen.getByRole("button", { name: m.import_sync_copy_folder() }));
    expect(writeText).toHaveBeenCalledWith(folder);
    if (disconnected) {
      chromeStatus.mockResolvedValue(ready);
      await fireEvent.focus(window);
      await waitFor(() =>
        expect(screen.queryByRole("button", { name: m.import_sync_setup() })).toBeNull(),
      );
      expect(screen.queryByText(m.import_sync_extension_folder())).toBeNull();
      expect(screen.queryByText(/Load unpacked/)).toBeNull();
    }
  } finally {
    if (clipboardDescriptor) Object.defineProperty(navigator, "clipboard", clipboardDescriptor);
    else Reflect.deleteProperty(navigator, "clipboard");
  }
});

it("follows live status for the missing launcher after setup", async () => {
  chromeStatus.mockResolvedValue({ connected: false, launcher_program_missing: true });
  chromeSetup.mockImplementation(async () => {
    chromeStatus.mockResolvedValue({ connected: false });
    return { folder };
  });
  render(ImportModal, props());
  await expectMissingLauncher();
  expect(screen.queryByText(m.import_sync_open_chrome())).toBeNull();
  await fireEvent.click(setupButton());
  await waitFor(() =>
    expect(screen.getByText(m.import_sync_setup_load({ url: "chrome://extensions" }))).toBeTruthy(),
  );
  await waitFor(() => expect(screen.queryByText(m.import_sync_launcher_missing())).toBeNull());
});

it("shows the server's error when Chrome setup fails until Chrome connects", async () => {
  chromeStatus.mockResolvedValue({ connected: false });
  chromeSetup.mockRejectedValue(new ApiError(500, "extension assets missing"));
  render(ImportModal, props());
  await waitFor(() => expect(screen.getByText("Not connected")).toBeTruthy());
  await fireEvent.click(setupButton());
  await waitFor(() =>
    expect(screen.getByRole("alert").textContent).toContain("extension assets missing"),
  );
  expect(screen.getByText(m.import_sync_setup_failed())).toBeTruthy();
  expect(setupButton().getAttribute("aria-busy")).toBeNull();
  expect(screen.queryByText(m.import_sync_extension_folder())).toBeNull();
  chromeStatus.mockResolvedValue(ready);
  await fireEvent.focus(window);
  await waitFor(() => expect(screen.getByText("Connected")).toBeTruthy());
  expect(screen.queryByRole("alert")).toBeNull();
});

it("syncs ChatGPT through Chrome above the ZIP upload and opens ChatGPT sign-in after auth failure", async () => {
  syncBrowser.mockRejectedValueOnce(
    new ApiError(0, "Server auth text", "browser_sync_auth_required"),
  );
  const open = vi.spyOn(window, "open").mockReturnValue(null);
  render(ImportModal, props());
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  await waitFor(() => expect(screen.getByText("Connected")).toBeTruthy());
  const tabNote = screen.getByText(
    "Sync opens a background chatgpt.com tab if none is open. The tab stays open after Sync.",
  );
  const upload = screen.getByText(m.import_drop_here());
  expect(tabNote.compareDocumentPosition(upload) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  await clickSync();
  expect(syncBrowser).toHaveBeenCalledExactlyOnceWith(
    "chatgpt",
    undefined,
    expect.objectContaining({ onProgress: expect.any(Function) }),
    expect.any(AbortSignal),
  );
  await waitFor(() => expect(screen.getByText("Signed out")).toBeTruthy());
  const signedOut =
    "Sign in to chatgpt.com in the Chrome profile with the AgentsView extension. Enable the extension in only one Chrome profile. Sync uses the first profile that connects.";
  expect(screen.getByText(signedOut)).toBeTruthy();
  expect(screen.queryByText("Server auth text")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: signedOut }));
  expect(open).toHaveBeenCalledExactlyOnceWith(
    "https://chatgpt.com/",
    "_blank",
    "noopener,noreferrer",
  );
});

it("uses Chrome for ChatGPT in the desktop app and polls its status", async () => {
  getBrowserHost.mockReturnValue(host);
  chromeStatus.mockResolvedValue({ connected: false });
  render(ImportModal, props());
  expect(screen.getByText("Account")).toBeTruthy();
  expect(chromeStatus).not.toHaveBeenCalled();
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  await waitFor(() => expect(screen.getByText("Not connected")).toBeTruthy());
  expect(screen.getByText("Chrome")).toBeTruthy();
  expect(screen.queryByText("Account")).toBeNull();
  expect(screen.queryByText(m.import_claude_desktop_note())).toBeNull();
  expect(syncButton().disabled).toBe(true);
  chromeStatus.mockResolvedValue(ready);
  await fireEvent.focus(window);
  await clickSync();
  expect(syncBrowser).toHaveBeenCalledExactlyOnceWith(
    "chatgpt",
    undefined,
    expect.objectContaining({ onProgress: expect.any(Function) }),
    expect.any(AbortSignal),
  );
  expect(host.connect).not.toHaveBeenCalled();
});

it("clears a failed Sync when switching providers so Retry cannot cross providers", async () => {
  syncBrowser.mockRejectedValueOnce(new Error("Claude.ai failed"));
  render(ImportModal, props());
  await clickSync();
  await waitFor(() => expect(screen.getByText("Claude.ai failed")).toBeTruthy());
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  expect(screen.queryByText("Claude.ai failed")).toBeNull();
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  await clickSync();
  expect(syncBrowser.mock.calls.map((call) => call[0])).toEqual(["claude-ai", "chatgpt"]);
});

function pendingSync() {
  const run = {} as {
    signal: AbortSignal;
    progress: (value: typeof stats) => void;
    resolve: (value: typeof stats) => void;
    reject: (error: Error) => void;
  };
  syncBrowser.mockImplementation((_platform, _host, callbacks, signal) => {
    run.signal = signal;
    run.progress = callbacks.onProgress;
    return new Promise((resolve, reject) => {
      run.resolve = resolve;
      run.reject = reject;
    });
  });
  return run;
}

it("cancels Sync with Stop and refreshes completed chats", async () => {
  const run = pendingSync();
  const p = props();
  render(ImportModal, p);
  await clickSync();
  expect(screen.getByText("Syncing...")).toBeTruthy();
  expect(screen.getByText(m.import_sync_background())).toBeTruthy();
  expect(screen.queryByText(m.import_drop_here())).toBeNull();
  run.progress({ imported: 128, updated: 0, skipped: 0, errors: 0 });
  await tick();
  expect(screen.getByText("128 conversations processed...")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Stop" }));
  expect(run.signal.aborted).toBe(true);
  expect(screen.queryByRole("button", { name: "Stop" })).toBeNull();
  expect(screen.queryByText("128 conversations processed...")).toBeNull();
  expect(syncButton().disabled).toBe(false);
  run.reject(new Error("Stopped"));
  await waitFor(() => expect(p.onimported).toHaveBeenCalledOnce());
  expect(p.onclose).not.toHaveBeenCalled();
  expect(screen.queryByText("Stopped")).toBeNull();
});

it.each(["close button", "dialog X", "overlay", "escape"])(
  "keeps Sync running after closing with %s and shows its progress on reopen",
  async (exit) => {
    const run = pendingSync();
    const p = props();
    const view = render(ImportModal, p);
    await clickSync();
    run.progress({ imported: 128, updated: 0, skipped: 0, errors: 0 });
    await tick();
    if (exit === "overlay") {
      const overlay = screen.getByRole("dialog").parentElement!;
      await fireEvent.pointerDown(overlay);
      await fireEvent.pointerUp(overlay);
      await fireEvent.click(overlay);
    } else if (exit === "escape") {
      await fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    } else {
      const name = exit === "close button" ? "Close" : m.import_close();
      await fireEvent.click(screen.getByRole("button", { name }));
    }
    expect(p.onclose).toHaveBeenCalledOnce();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(run.signal.aborted).toBe(false);
    run.progress({ imported: 200, updated: 0, skipped: 0, errors: 0 });
    await view.rerender({ ...p, open: true });
    expect(screen.getByText("200 conversations processed...")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Stop" })).toBeTruthy();
    run.resolve(stats);
    await waitFor(() => expect(screen.getByText("312 conversations processed")).toBeTruthy());
    expect(p.onimported).toHaveBeenCalledOnce();
  },
);

it("shows a result or failure that arrived while the dialog was closed, until the next close", async () => {
  const run = pendingSync();
  const p = props();
  const view = render(ImportModal, p);
  await clickSync();
  await view.rerender({ ...p, open: false });
  run.reject(new Error("Network interrupted"));
  await waitFor(() => expect(p.onimported).toHaveBeenCalledOnce());
  await view.rerender({ ...p, open: true });
  expect(screen.getByRole("alert").textContent).toContain("Network interrupted");
  await view.rerender({ ...p, open: false });
  await view.rerender({ ...p, open: true });
  expect(screen.queryByRole("alert")).toBeNull();
});

it.each([
  { name: "shows successful conversations", result: stats, total: 312, counts: ["12", "3", "297"] },
  {
    name: "excludes errors from the result total",
    result: { imported: 0, updated: 40, skipped: 0, errors: 2 },
    total: 40,
    counts: ["40", "2"],
  },
])("$name and returns to Ready with Import more", async ({ result, total, counts }) => {
  syncBrowser.mockResolvedValueOnce(result);
  const p = props();
  render(ImportModal, p);
  await clickSync();
  await waitFor(() => expect(screen.getByText(`${total} conversations processed`)).toBeTruthy());
  for (const count of counts) expect(screen.getByText(count)).toBeTruthy();
  expect(p.onimported).toHaveBeenCalledOnce();
  await fireEvent.click(screen.getByRole("button", { name: "Import more" }));
  expect(screen.getByText("Connected")).toBeTruthy();
  expect(syncButton().disabled).toBe(false);
});

it("queues a new Sync behind a stopped run and ignores the old run's progress and cleanup", async () => {
  let rejectOld!: (error: Error) => void;
  let rejectQueued!: (error: Error) => void;
  let resolveRetry!: (result: typeof stats) => void;
  let queuedSignal!: AbortSignal;
  const progress: ((value: typeof stats) => void)[] = [];
  // The client starts a new run only after the stopped run settles, so the
  // queued call stays pending while the old run finishes.
  syncBrowser
    .mockImplementationOnce((_platform, _host, callbacks) => {
      progress.push(callbacks.onProgress);
      return new Promise((_, reject) => {
        rejectOld = reject;
      });
    })
    .mockImplementationOnce((_platform, _host, _callbacks, signal) => {
      queuedSignal = signal;
      return new Promise((_, reject) => {
        rejectQueued = reject;
      });
    })
    .mockImplementationOnce((_platform, _host, callbacks) => {
      progress.push(callbacks.onProgress);
      return new Promise<typeof stats>((resolve) => {
        resolveRetry = resolve;
      });
    });
  const p = props();
  render(ImportModal, p);
  await clickSync();
  await fireEvent.click(screen.getByRole("button", { name: "Stop" }));
  await clickSync();
  expect(syncBrowser).toHaveBeenCalledTimes(2);
  progress[0]!({ imported: 128, updated: 0, skipped: 0, errors: 0 });
  rejectOld(new Error("Stopped old run"));
  await waitFor(() => expect(p.onimported).toHaveBeenCalledOnce());
  expect(screen.queryByText("128 conversations processed...")).toBeNull();
  expect(screen.getByText("Syncing...")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Stop" })).toBeTruthy();
  expect(queuedSignal.aborted).toBe(false);
  rejectQueued(new ApiError(409, "Server conflict text", "chrome_sync_running"));
  await waitFor(() =>
    expect(screen.getByRole("alert").textContent).toContain("Chrome Sync is already running."),
  );
  expect(p.onimported).toHaveBeenCalledOnce();
  expect(screen.queryByText("Server conflict text")).toBeNull();
  expect(reportSyncFailed).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ code: "chrome_sync_running" }),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(syncBrowser).toHaveBeenCalledTimes(3);
  progress[1]!({ imported: 7, updated: 0, skipped: 0, errors: 0 });
  await tick();
  expect(screen.getByText("7 conversations processed...")).toBeTruthy();
  resolveRetry(stats);
  await waitFor(() => expect(screen.getByText("312 conversations processed")).toBeTruthy());
  expect(p.onimported).toHaveBeenCalledTimes(2);
});

it("offers browser sign-in after auth failure", async () => {
  syncBrowser.mockRejectedValueOnce(
    new ApiError(0, "Server auth text", "browser_sync_auth_required"),
  );
  const open = vi.spyOn(window, "open").mockReturnValue(null);
  render(ImportModal, props());
  await clickSync();
  await waitFor(() => expect(screen.getByText("Signed out")).toBeTruthy());
  expect(
    screen.getByText(
      "Sign in to claude.ai in the Chrome profile with the AgentsView extension. Enable the extension in only one Chrome profile. Sync uses the first profile that connects.",
    ),
  ).toBeTruthy();
  expect(screen.queryByText("Server auth text")).toBeNull();
  await fireEvent.click(
    screen.getByRole("button", {
      name: "Sign in to claude.ai in the Chrome profile with the AgentsView extension. Enable the extension in only one Chrome profile. Sync uses the first profile that connects.",
    }),
  );
  expect(open).toHaveBeenCalledExactlyOnceWith(
    "https://claude.ai/login?return_url=%2Fnew",
    "_blank",
    "noopener,noreferrer",
  );
});

it.each(["browser_sync_auth_required", "chrome_host_update_required"])(
  "recovers from %s without a reload",
  async (code) => {
    syncBrowser.mockRejectedValueOnce(new ApiError(0, "Server error text", code));
    render(ImportModal, props());
    await clickSync();
    await waitFor(() =>
      expect(
        screen.getByText(code === "browser_sync_auth_required" ? "Signed out" : "Update needed"),
      ).toBeTruthy(),
    );
    if (code === "chrome_host_update_required") {
      chromeStatus.mockResolvedValue({ connected: false });
      await fireEvent.focus(window);
      await waitFor(() => expect(syncButton().disabled).toBe(true));
      expect(screen.getByText("Update needed")).toBeTruthy();
      chromeStatus.mockResolvedValue(ready);
      await fireEvent.focus(window);
      await waitFor(() => expect(syncButton().disabled).toBe(false));
    }
    await clickSync();
    await waitFor(() => expect(screen.getByText("312 conversations processed")).toBeTruthy());
    expect(screen.queryByText("Signed out")).toBeNull();
    expect(screen.queryByText("Update needed")).toBeNull();
  },
);

async function failsWithUpdate(start: "Claude.ai" | "ChatGPT") {
  syncBrowser.mockRejectedValueOnce(
    new ApiError(0, "Server error text", "chrome_host_update_required"),
  );
  const p = props();
  const view = render(ImportModal, p);
  await fireEvent.click(screen.getByRole("button", { name: start }));
  await clickSync();
  await waitFor(() => expect(screen.getByText("Update needed")).toBeTruthy());
  return { p, view };
}

it("keeps the extension update step after closing and reopening on another provider", async () => {
  const { p, view } = await failsWithUpdate("Claude.ai");
  await view.rerender({ ...p, open: false });
  await view.rerender({ ...p, open: true, initialProvider: "chatgpt" });
  await tick();
  expect(screen.getByText("Update needed")).toBeTruthy();
  expect(screen.getByText(m.import_sync_update_app())).toBeTruthy();
  expect(screen.queryByText(m.import_sync_signed_out({ site: "chatgpt.com" }))).toBeNull();
});

it("hides the extension update step for the desktop account", async () => {
  getBrowserHost.mockReturnValue(host);
  await failsWithUpdate("ChatGPT");
  await fireEvent.click(screen.getByRole("button", { name: "Claude.ai" }));
  await tick();
  expect(screen.getByText("Account")).toBeTruthy();
  expect(screen.queryByText("Update needed")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  await tick();
  expect(screen.getByText("Update needed")).toBeTruthy();
});

it("clears a Sync conflict after closing while status hangs", async () => {
  syncBrowser.mockRejectedValueOnce(
    new ApiError(409, "Server conflict text", "chrome_sync_running"),
  );
  const p = props();
  const view = render(ImportModal, p);
  await waitFor(() => expect(syncButton().disabled).toBe(false));
  let resolve!: (status: typeof ready) => void;
  chromeStatus.mockReturnValue(
    new Promise((r) => {
      resolve = r;
    }),
  );
  await fireEvent.click(syncButton());
  await waitFor(() =>
    expect(screen.getByRole("alert").textContent).toContain("Chrome Sync is already running."),
  );
  await waitFor(() => expect(chromeStatus).toHaveBeenCalledTimes(2));
  await view.rerender({ ...p, open: false });
  await view.rerender({ ...p, open: true });
  resolve({ connected: false });
  await waitFor(() => expect(screen.getByText("Not connected")).toBeTruthy());
  expect(screen.queryByText("Chrome Sync is already running.")).toBeNull();
});

it.each([
  new Error("Network interrupted"),
  new ApiError(0, "Auth required", "browser_sync_auth_required"),
])("keeps processed counts after a partial Sync fails with %s", async (error) => {
  syncBrowser.mockImplementationOnce(async (_platform, _host, callbacks) => {
    callbacks.onProgress({ imported: 128, updated: 3, skipped: 7, errors: 1 });
    throw error;
  });
  const p = props();
  render(ImportModal, p);
  await clickSync();
  await waitFor(() => expect(screen.getByText("138 conversations processed")).toBeTruthy());
  for (const value of ["128", "3", "7", "1"]) expect(screen.getByText(value)).toBeTruthy();
  if (error instanceof ApiError) expect(screen.getByText("Signed out")).toBeTruthy();
  else {
    expect(screen.getByRole("alert").textContent).toContain("Sync failed");
    expect(screen.getByRole("alert").textContent).toContain("Network interrupted");
    expect(screen.getByText("Connected")).toBeTruthy();
  }
  expect(p.onimported).toHaveBeenCalledOnce();
  if (!(error instanceof ApiError)) {
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.getByText("312 conversations processed")).toBeTruthy());
    expect(screen.queryByText("138 conversations processed")).toBeNull();
  }
});

it("uses the desktop account and email-code sign-in without polling Chrome", async () => {
  getBrowserHost.mockReturnValue(host);
  host.connect.mockResolvedValue(undefined);
  render(ImportModal, props());
  expect(screen.getByText("Account")).toBeTruthy();
  expect(
    screen.getByText(
      "Sign in takes an email code. For Google accounts, Sync from the web UI in Chrome.",
    ),
  ).toBeTruthy();
  expect(screen.queryByText("Connected")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  expect(host.connect).toHaveBeenCalledOnce();
  await clickSync();
  expect(syncBrowser).toHaveBeenCalledWith(
    "claude-ai",
    host,
    expect.objectContaining({ onProgress: expect.any(Function) }),
    expect.any(AbortSignal),
  );
  expect(chromeStatus).not.toHaveBeenCalled();
});

it("shows desktop signed-out state", async () => {
  getBrowserHost.mockReturnValue(host);
  syncBrowser.mockRejectedValueOnce(new ApiError(0, "Auth required", "browser_sync_auth_required"));
  render(ImportModal, props());
  await clickSync();
  await waitFor(() => expect(screen.getByText("Signed out")).toBeTruthy());
  expect(screen.getByText(m.import_claude_desktop_note())).toBeTruthy();
  expect(chromeStatus).not.toHaveBeenCalled();
});

it.each([new Error("Could not open sign-in"), "Could not open sign-in"])(
  "shows desktop sign-in failure for %s",
  async (error) => {
    getBrowserHost.mockReturnValue(host);
    host.connect.mockRejectedValue(error);
    render(ImportModal, props());
    await fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("Sign-in failed"));
    expect(screen.getByRole("alert").textContent).toContain("Could not open sign-in");
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  },
);

it.each(["read-only", "remote"])("keeps zip import alone for %s", (mode) => {
  if (mode === "read-only") vi.spyOn(syncState, "readOnly", "get").mockReturnValue(true);
  else isRemoteConnection.mockReturnValue(true);
  render(ImportModal, props());
  expect(screen.queryByRole("button", { name: "Sync" })).toBeNull();
  expect(Boolean(screen.queryByText(m.import_sync_remote_unavailable()))).toBe(mode === "remote");
  expect(screen.getByText(m.import_drop_here())).toBeTruthy();
  expect(chromeStatus).not.toHaveBeenCalled();
});

it.each([403, 501])(
  "keeps upload alone and stops polling after status refusal %s",
  async (status) => {
    vi.useFakeTimers();
    chromeStatus.mockRejectedValueOnce(new ApiError(status, "Chrome Sync unavailable"));
    const p = props();
    const { rerender } = render(ImportModal, p);
    await tick();
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByText("Chrome")).toBeNull();
    expect(screen.queryByRole("button", { name: "Sync" })).toBeNull();
    expect(screen.getByText(m.import_sync_server_unavailable())).toBeTruthy();
    expect(screen.getByText(m.import_drop_here())).toBeTruthy();
    await vi.advanceTimersByTimeAsync(6000);
    await fireEvent.focus(window);
    expect(chromeStatus).toHaveBeenCalledOnce();
    await rerender({ ...p, open: false });
    await rerender(p);
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByText("Connected")).toBeTruthy();
    expect(chromeStatus).toHaveBeenCalledTimes(2);
  },
);

it("retries transient status failures", async () => {
  vi.useFakeTimers();
  chromeStatus.mockRejectedValueOnce(new ApiError(503, "Temporarily unavailable"));
  render(ImportModal, props());
  await tick();
  await vi.advanceTimersByTimeAsync(0);
  expect(syncButton().disabled).toBe(true);
  await vi.advanceTimersByTimeAsync(2000);
  expect(screen.getByText("Connected")).toBeTruthy();
  expect(syncButton().disabled).toBe(false);
  expect(chromeStatus).toHaveBeenCalledTimes(2);
});

it.each([new ApiError(503, "Temporarily unavailable"), new Error("Network interrupted")])(
  "keeps the last connection state through failed status polls and recovers for %s",
  async (error) => {
    vi.useFakeTimers();
    render(ImportModal, props());
    await tick();
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByText("Connected")).toBeTruthy();
    chromeStatus.mockRejectedValue(error);
    await vi.advanceTimersByTimeAsync(6000);
    expect(chromeStatus).toHaveBeenCalledTimes(4);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByText("Connected")).toBeTruthy();
    expect(syncButton().disabled).toBe(false);
    chromeStatus.mockResolvedValue({ connected: false });
    await vi.advanceTimersByTimeAsync(2000);
    expect(chromeStatus).toHaveBeenCalledTimes(5);
    expect(screen.getByText("Not connected")).toBeTruthy();
    expect(syncButton().disabled).toBe(true);
    expect(screen.queryByRole("alert")).toBeNull();
  },
);

it("localizes auth state from its code", async () => {
  void setLocale("fr", { reload: false });
  syncBrowser.mockRejectedValueOnce(
    new ApiError(0, "English auth message", "browser_sync_auth_required"),
  );
  render(ImportModal, props());
  await clickSync();
  await waitFor(() => expect(screen.getByText("Déconnecté")).toBeTruthy());
  expect(
    screen.getByText(
      "Connectez-vous à claude.ai dans le profil Chrome avec l'extension AgentsView. Activez l'extension dans un seul profil Chrome. La synchronisation utilise le premier profil qui se connecte.",
    ),
  ).toBeTruthy();
  expect(screen.queryByText("English auth message")).toBeNull();
});

it("polls every two seconds across provider tabs and pauses while hidden, syncing, or closed", async () => {
  vi.useFakeTimers();
  const p = props();
  const { rerender } = render(ImportModal, p);
  await tick();
  await vi.advanceTimersByTimeAsync(0);
  expect(chromeStatus).toHaveBeenCalledTimes(1);
  await vi.advanceTimersByTimeAsync(2000);
  expect(chromeStatus).toHaveBeenCalledTimes(2);
  const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
  await fireEvent(document, new Event("visibilitychange"));
  await vi.advanceTimersByTimeAsync(6000);
  expect(chromeStatus).toHaveBeenCalledTimes(2);
  hidden.mockReturnValue(false);
  await fireEvent(document, new Event("visibilitychange"));
  expect(chromeStatus).toHaveBeenCalledTimes(3);
  await fireEvent.focus(window);
  expect(chromeStatus).toHaveBeenCalledTimes(4);
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  await vi.advanceTimersByTimeAsync(4000);
  expect(chromeStatus).toHaveBeenCalledTimes(6);
  await fireEvent.click(screen.getByRole("button", { name: "Claude.ai" }));
  await vi.advanceTimersByTimeAsync(0);
  expect(chromeStatus).toHaveBeenCalledTimes(6);
  let reject!: (error: Error) => void;
  syncBrowser.mockImplementation(
    () =>
      new Promise((_, r) => {
        reject = r;
      }),
  );
  await fireEvent.click(syncButton());
  await vi.advanceTimersByTimeAsync(4000);
  expect(chromeStatus).toHaveBeenCalledTimes(6);
  await fireEvent.click(screen.getByRole("button", { name: "Stop" }));
  reject(new Error("Stopped"));
  await tick();
  await vi.advanceTimersByTimeAsync(0);
  expect(chromeStatus).toHaveBeenCalledTimes(7);
  await rerender({ ...p, open: false });
  await vi.advanceTimersByTimeAsync(4000);
  expect(chromeStatus).toHaveBeenCalledTimes(7);
});

it("cancels stale reads and clears auth on close and reopen", async () => {
  const p = props();
  const { rerender } = render(ImportModal, p);
  syncBrowser.mockRejectedValueOnce(new ApiError(0, "Auth", "browser_sync_auth_required"));
  await clickSync();
  await waitFor(() => expect(screen.getByText("Signed out")).toBeTruthy());
  let resolve!: (status: typeof ready) => void;
  chromeStatus.mockImplementationOnce(
    () =>
      new Promise((r) => {
        resolve = r;
      }),
  );
  await fireEvent.focus(window);
  const signal = chromeStatus.mock.calls.at(-1)![0].signal;
  await rerender({ ...p, open: false });
  expect(signal.aborted).toBe(true);
  resolve({ ...ready, connected: false });
  await tick();
  await rerender(p);
  await waitFor(() => expect(screen.getByText("Connected")).toBeTruthy());
  expect(screen.queryByText("Signed out")).toBeNull();
});

it("keeps the result of a sync started after an export choice", async () => {
  render(ImportModal, { ...props(), initialProvider: "chatgpt" });
  await clickSync();
  await waitFor(() => expect(browserSync.result).toEqual(stats));
  expect(screen.getByRole("button", { name: m.import_import_more() })).toBeTruthy();
});

const crossProviderSyncs = [
  { running: "Claude.ai", shortcut: "chatgpt", site: "claude.ai", platform: "claude-ai" },
  { running: "ChatGPT", shortcut: "claude-ai", site: "chatgpt.com", platform: "chatgpt" },
] as const;
it.each(crossProviderSyncs)("keeps $running sync controls on reopen", async (scenario) => {
  const pending = Promise.withResolvers<typeof stats>();
  syncBrowser.mockReturnValueOnce(pending.promise);
  const p = props();
  const { rerender } = render(ImportModal, p);
  await fireEvent.click(screen.getByRole("button", { name: scenario.running }));
  await clickSync();
  await rerender({ ...p, open: false });
  await rerender({ ...p, initialProvider: scenario.shortcut });
  const selected = screen.getByRole("button", {
    name: scenario.shortcut === "chatgpt" ? "ChatGPT" : "Claude.ai",
  });
  expect(selected.classList.contains("selected")).toBe(true);
  expect(screen.getByText(m.import_sync_tab_note({ site: scenario.site }))).toBeTruthy();
  pending.reject(new ApiError(0, "Auth required", "browser_sync_auth_required"));
  await waitFor(() => expect(screen.getByText("Signed out")).toBeTruthy());
  const signedOut = m.import_sync_signed_out({ site: scenario.site });
  expect(screen.getByText(signedOut)).toBeTruthy();
  await clickSync();
  const platforms = syncBrowser.mock.calls.map((call) => call[0]);
  expect(platforms).toEqual([scenario.platform, scenario.platform]);
});

it("keeps the failure and partial counts when a requested export follows a running sync", async () => {
  const pending = Promise.withResolvers<typeof stats>();
  syncBrowser.mockImplementationOnce((_platform, _host, callbacks) => {
    callbacks.onProgress(stats);
    return pending.promise;
  });
  void browserSync.start("claude-ai", undefined, vi.fn());
  render(ImportModal, { ...props(), initialProvider: "chatgpt" });
  pending.reject(new Error("Connection interrupted"));
  await waitFor(() => expect(screen.getByText("Connection interrupted")).toBeTruthy());
  expect(screen.getByText(String(stats.imported))).toBeTruthy();
  const chatgpt = screen.getByRole("button", { name: "ChatGPT" });
  expect(chatgpt.classList.contains("selected")).toBe(true);
  expect(screen.getByText(m.import_sync_tab_note({ site: "claude.ai" }))).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(syncBrowser.mock.calls.map((call) => call[0])).toEqual(["claude-ai", "claude-ai"]);
});

async function choosesExportAfterSync(outcome: "result" | "error" | "flag" | "none") {
  const p = props();
  const { rerender } = render(ImportModal, { ...p, open: false });
  if (outcome === "result") browserSync.result = stats;
  if (outcome === "error") browserSync.error = "Connection interrupted";
  if (outcome === "flag") browserSync.flag = "browser_sync_auth_required";
  await rerender({ ...p, open: true, initialProvider: "chatgpt" });
  const hint = m.import_hint_chatgpt({ zip: ".zip" });
  await waitFor(() => expect(screen.getByText(hint)).toBeTruthy());
  if (outcome !== "none") expect(browserSync[outcome]).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Claude.ai" }));
  const claudeHint = m.import_hint_claude({ json: "conversations.json", zip: ".zip" });
  expect(screen.getByText(claudeHint)).toBeTruthy();
}

const syncOutcomes = ["result", "error", "flag", "none"] as const;
it.each(syncOutcomes)("opens export after sync %s", choosesExportAfterSync);

it("saves a ChatGPT Project link and shows the saved Projects the server returns", async () => {
  const projectID = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
  const project = {
    id: projectID,
    name: "Research",
    url: `https://chatgpt.com/g/${projectID}/project`,
  };
  saveChatGPTProject.mockResolvedValueOnce(project);
  render(ImportModal, { ...props(), initialProvider: "chatgpt" });
  await waitFor(() => expect(syncButton().disabled).toBe(false));
  listChatGPTProjects.mockResolvedValueOnce({
    projects: [project],
    selected_project_ids: [projectID],
    include_regular: true,
  });
  const urlInput = screen.getByLabelText(m.import_chatgpt_project_url());
  const nameInput = screen.getByLabelText(m.import_chatgpt_project_name());
  await fireEvent.input(urlInput, { target: { value: project.url } });
  await fireEvent.input(nameInput, { target: { value: "Research" } });
  await fireEvent.click(screen.getByRole("button", { name: m.import_chatgpt_save_project() }));
  await waitFor(() =>
    expect(saveChatGPTProject).toHaveBeenCalledExactlyOnceWith({
      url: project.url,
      name: "Research",
    }),
  );
  await waitFor(() =>
    expect(
      screen.getByRole("button", { name: m.import_chatgpt_remove_project({ name: "Research" }) }),
    ).toBeTruthy(),
  );
  // The server selects a newly saved Project, so the modal writes no selection.
  expect(saveChatGPTProjectSelection).not.toHaveBeenCalled();
  expect((urlInput as HTMLInputElement).value).toBe("");
});

it("removes a saved ChatGPT Project", async () => {
  const keep = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
  const drop = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
  const saved = (id: string, name: string) => ({
    id,
    name,
    url: `https://chatgpt.com/g/${id}/project`,
  });
  listChatGPTProjects.mockResolvedValueOnce({
    projects: [saved(keep, "Roadmap"), saved(drop, "Old launch")],
    selected_project_ids: [keep, drop],
    include_regular: true,
  });
  listChatGPTProjects.mockResolvedValueOnce({
    projects: [saved(keep, "Roadmap")],
    selected_project_ids: [keep],
    include_regular: true,
  });
  removeChatGPTProject.mockResolvedValueOnce(undefined);
  render(ImportModal, { ...props(), initialProvider: "chatgpt" });
  const removeLabel = m.import_chatgpt_remove_project({ name: "Old launch" });
  await waitFor(() => expect(screen.getByRole("button", { name: removeLabel })).toBeTruthy());
  await waitFor(() =>
    expect((screen.getByRole("button", { name: removeLabel }) as HTMLButtonElement).disabled).toBe(
      false,
    ),
  );
  await fireEvent.click(screen.getByRole("button", { name: removeLabel }));
  await waitFor(() => expect(removeChatGPTProject).toHaveBeenCalledExactlyOnceWith({ id: drop }));
  await waitFor(() => expect(screen.queryByRole("button", { name: removeLabel })).toBeNull());
  expect(
    screen.getByRole("button", { name: m.import_chatgpt_remove_project({ name: "Roadmap" }) }),
  ).toBeTruthy();
});

it("disables Sync when no ChatGPT scopes are selected", async () => {
  listChatGPTProjects.mockResolvedValueOnce({
    projects: [],
    selected_project_ids: [],
    include_regular: false,
  });
  render(ImportModal, { ...props(), initialProvider: "chatgpt" });
  await waitFor(() => expect(listChatGPTProjects).toHaveBeenCalledOnce());
  await waitFor(() => expect(screen.getByText("Connected")).toBeTruthy());
  expect(syncButton().disabled).toBe(true);
});

it("rolls back selection and shows an error when saving ChatGPT scopes fails", async () => {
  const projectID = "g-p-cccccccccccccccccccccccccccccccc";
  listChatGPTProjects.mockResolvedValueOnce({
    projects: [{ id: projectID, name: "Docs", url: `https://chatgpt.com/g/${projectID}/project` }],
    selected_project_ids: [],
    include_regular: true,
  });
  saveChatGPTProjectSelection.mockRejectedValueOnce(new Error("Could not save selection"));
  render(ImportModal, { ...props(), initialProvider: "chatgpt" });
  await waitFor(() => expect(syncButton().disabled).toBe(false));
  const scopeTrigger = screen.getByRole("button", {
    name: new RegExp(m.import_chatgpt_sync_scope()),
  });
  await fireEvent.click(scopeTrigger);
  await fireEvent.mouseDown(screen.getByRole("option", { name: "Docs" }));
  await waitFor(() =>
    expect(screen.getByRole("alert").textContent).toContain("Could not save selection"),
  );
  expect(saveChatGPTProjectSelection).toHaveBeenCalledExactlyOnceWith(
    { project_ids: [projectID], include_regular: true },
    { keepalive: true },
  );
  await waitFor(() =>
    expect(screen.getByRole("option", { name: "Docs" }).getAttribute("aria-selected")).toBe(
      "false",
    ),
  );
  expect(
    screen
      .getByRole("option", { name: m.import_chatgpt_sync_regular() })
      .getAttribute("aria-selected"),
  ).toBe("true");
  expect(syncButton().disabled).toBe(false);
});

it("lists refused chats by title and replaces one by sending the file again", async () => {
  vi.mocked(importChatGPT)
    .mockResolvedValueOnce({
      imported: 0,
      updated: 0,
      skipped: 0,
      errors: 2,
      refusals: [
        { session_id: "chatgpt:a", title: "Trip plan", reason: "diverged" },
        { session_id: "chatgpt:b", reason: "trashed" },
      ],
    })
    .mockResolvedValueOnce({ imported: 0, updated: 1, skipped: 0, errors: 0 });
  const p = props();
  render(ImportModal, p);
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  const file = new File(["zip"], "export.zip");
  await fireEvent.change(document.querySelector('input[type="file"]')!, {
    target: { files: [file] },
  });
  await fireEvent.click(screen.getByRole("button", { name: m.import_import() }));
  await waitFor(() => expect(screen.getByText("Trip plan")).toBeTruthy());
  expect(screen.getByText("chatgpt:a")).toBeTruthy();
  expect(screen.getByText(m.import_refusal_diverged())).toBeTruthy();
  // A chat without a title is listed by its ID; a trashed one can't be replaced.
  expect(screen.getByText("chatgpt:b")).toBeTruthy();
  expect(screen.getByText(m.import_refusal_trashed())).toBeTruthy();
  expect(screen.getAllByRole("button", { name: /^Replace/ })).toHaveLength(1);
  await fireEvent.click(
    screen.getByRole("button", {
      name: m.import_replace_aria({ title: "Trip plan (chatgpt:a)" }),
    }),
  );
  await waitFor(() => expect(screen.getByText("1 conversations processed")).toBeTruthy());
  expect(importChatGPT).toHaveBeenLastCalledWith(file, expect.anything(), ["chatgpt:a"]);
  expect(screen.queryByText("Trip plan")).toBeNull();
  expect(p.onimported).toHaveBeenCalledTimes(2);
});

it("lists an unreadable chat without offering Replace", async () => {
  vi.mocked(importClaudeAI).mockResolvedValueOnce({
    ...stats,
    errors: 1,
    refusals: [{ session_id: "claude-ai:a", title: "Trip plan", reason: "unreadable" }],
  });
  render(ImportModal, props());
  await fireEvent.change(document.querySelector('input[type="file"]')!, {
    target: { files: [new File(["[]"], "conversations.json")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: m.import_import() }));
  await waitFor(() => expect(screen.getByText("Trip plan")).toBeTruthy());
  expect(screen.getByText(m.import_refusal_unreadable())).toBeTruthy();
  expect(screen.queryByRole("button", { name: /^Replace/ })).toBeNull();
});

it("lists chats a Sync refused without offering Replace", async () => {
  syncBrowser.mockResolvedValueOnce({
    ...stats,
    errors: 1,
    refusals: [{ session_id: "claude-ai:a", title: "Trip plan", reason: "diverged" }],
  });
  render(ImportModal, props());
  await clickSync();
  await waitFor(() => expect(screen.getByText("Trip plan")).toBeTruthy());
  expect(screen.queryByRole("button", { name: /^Replace/ })).toBeNull();
});

it("keeps the refused list and shows the error when a Replace fails", async () => {
  vi.mocked(importChatGPT)
    .mockResolvedValueOnce({
      ...stats,
      errors: 2,
      refusals: ["chatgpt:a", "chatgpt:b"].map((session_id) => ({
        session_id,
        title: "Trip plan",
        reason: "diverged" as const,
      })),
    })
    .mockRejectedValueOnce(new Error("upload failed"));
  render(ImportModal, props());
  await fireEvent.click(screen.getByRole("button", { name: "ChatGPT" }));
  await fireEvent.change(document.querySelector('input[type="file"]')!, {
    target: { files: [new File(["zip"], "export.zip")] },
  });
  await fireEvent.click(screen.getByRole("button", { name: m.import_import() }));
  // Two chats with one title still get buttons a screen reader can tell apart.
  const replace = () =>
    screen.getByRole("button", {
      name: m.import_replace_aria({ title: "Trip plan (chatgpt:b)" }),
    });
  await waitFor(() => expect(replace()).toBeTruthy());
  await fireEvent.click(replace());
  await waitFor(() => expect(screen.getByText("upload failed")).toBeTruthy());
  expect(screen.getAllByText("Trip plan")).toHaveLength(2);
  expect(replace()).toBeTruthy();
});

it("names an untitled refused chat by its first message without the image markup", async () => {
  // An untitled chat arrives named by its stored first message.
  const image = `![image](asset://${"a".repeat(64)}.png)`;
  syncBrowser.mockResolvedValueOnce({
    ...stats,
    errors: 2,
    refusals: [
      { session_id: "chatgpt:a", title: `${image}\nWhat is this plant?`, reason: "diverged" },
      { session_id: "chatgpt:b", title: image, reason: "diverged" },
    ],
  });
  render(ImportModal, props());
  await clickSync();
  await waitFor(() => expect(screen.getByText("chatgpt:b")).toBeTruthy());
  expect(screen.getByText("What is this plant?").title).toBe("What is this plant?");
  // A chat with only an image has no preview, so it is listed once, by its ID.
  expect(screen.getAllByText("chatgpt:b")).toHaveLength(1);
  expect(screen.queryByText(/asset:/)).toBeNull();
});
