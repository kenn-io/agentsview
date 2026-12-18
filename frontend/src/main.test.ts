// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vite-plus/test";
import { screen } from "@testing-library/svelte";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.doUnmock("./App.svelte");
  vi.resetModules();
  localStorage.clear();
  document.body.replaceChildren();
});

function start(read: () => Promise<unknown>) {
  // App starts its first archive reads at mount.
  const opened = vi.fn();
  vi.doMock("./App.svelte", async () => {
    const { getGeneratedBase, getAuthToken } = await import("./lib/api/runtime.js");
    return {
      default: () => {
        opened(getGeneratedBase(), getAuthToken());
        return {};
      },
    };
  });
  const invoke = vi.fn(async (command: string) => {
    if (command === "read_desktop_preferences") return null;
    if (command === "read_remote_selection") return read();
    throw new Error(command);
  });
  vi.stubGlobal("__TAURI__", { core: { invoke } });
  vi.stubGlobal("__AGENTSVIEW_DESKTOP_SETTINGS__", true);
  const fetch = vi.fn();
  vi.stubGlobal("fetch", fetch);
  document.body.innerHTML = '<div id="app"></div>';
  return { opened, invoke, fetch, ready: import("./main.js") };
}

it("waits through failed and pending reads, then opens only the recovered server", async () => {
  const retry = Promise.withResolvers<{ serverUrl: string; token: string }>();
  const read = vi
    .fn()
    .mockRejectedValueOnce(new Error("invalid JSON"))
    .mockRejectedValueOnce(new Error("unreadable"))
    .mockReturnValueOnce(retry.promise);
  const { opened, fetch, ready } = start(read);
  const retryButton = () => screen.findByRole("button", { name: "Retry" });
  (await retryButton()).click();
  await vi.waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  (await retryButton()).click();
  await screen.findByRole("status");
  expect(screen.queryByRole("button")).toBeNull();
  expect(opened).not.toHaveBeenCalled();
  expect(fetch).not.toHaveBeenCalled();
  retry.resolve({ serverUrl: "https://remote.example.test", token: "restored" });
  await ready;
  expect(opened).toHaveBeenCalledExactlyOnceWith("https://remote.example.test", "restored");
  expect(screen.queryByRole("alert")).toBeNull();
});

it("uses local only after an explicit choice without changing either saved record", async () => {
  const stale = "https://stale.example.test";
  localStorage.setItem("agentsview-server-url", stale);
  localStorage.setItem("agentsview-auth-token", "local");
  const read = vi.fn().mockRejectedValueOnce(new Error("unreadable")).mockResolvedValue({
    serverUrl: "https://saved.example.test",
    token: "saved",
  });
  const { opened, invoke, ready } = start(read);
  const local = await screen.findByRole("button", { name: "Use local archive this time" });
  expect(opened).not.toHaveBeenCalled();
  local.click();
  await ready;
  expect(opened).toHaveBeenCalledExactlyOnceWith("", "local");
  expect(invoke.mock.calls.map(([command]) => command)).not.toContain("persist_remote_selection");
  expect(localStorage.getItem("agentsview-server-url")).toBe(stale);
  const runtime = await import("./lib/api/runtime.js");
  await runtime.restoreDesktopRemoteSelection();
  expect(runtime.getServerUrl()).toBe("https://saved.example.test");
});
