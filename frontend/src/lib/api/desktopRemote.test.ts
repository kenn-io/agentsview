// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vite-plus/test";
import {
  commitAuthToken,
  commitRemoteSelection,
  getAuthToken,
  getServerUrl,
  orvalFetch,
  restoreDesktopRemoteSelection as restore,
  SERVER_URL_KEY,
} from "./runtime.js";

const remote = {
  serverUrl: "https://remote.example.test/archive",
  token: 'tok "quoted" \\ </script>',
};
const local = { serverUrl: "", token: "" };
const remoteKey = "agentsview-auth-token::" + remote.serverUrl;
const localKey = "agentsview-auth-token";

function desktop(record: typeof remote | null = null) {
  const invoke = vi.fn(async (command: string, args?: { selection: typeof remote }) => {
    if (command === "read_remote_selection") return record;
    if (command !== "persist_remote_selection" || !args) throw new Error(command);
    record = { ...args.selection };
  });
  vi.stubGlobal("__AGENTSVIEW_DESKTOP_SETTINGS__", true);
  vi.stubGlobal("__TAURI__", { core: { invoke } });
  return invoke;
}

afterEach(async () => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  localStorage.clear();
  await restore();
});

it("requires a retry if the initial local choice cannot be saved", async () => {
  const invoke = desktop();
  invoke.mockResolvedValueOnce(null).mockRejectedValueOnce(new Error("disk full"));
  await expect(restore()).rejects.toThrow("disk full");
  await restore();
  // A successful retry must pin local even when a later launch reuses an old port.
  localStorage.setItem(SERVER_URL_KEY, remote.serverUrl);
  localStorage.setItem(remoteKey, remote.token);
  await restore();
  expect(getServerUrl()).toBe("");
  expect(getAuthToken()).toBe("");
});

it("keeps the legacy pair until migration succeeds and restores it on a new port", async () => {
  const invoke = desktop();
  vi.spyOn(console, "warn").mockImplementation(() => {});
  localStorage.setItem(SERVER_URL_KEY, remote.serverUrl);
  localStorage.setItem(remoteKey, remote.token);
  invoke.mockResolvedValueOnce(null).mockRejectedValueOnce(new Error("disk full"));
  await restore();
  expect(getServerUrl()).toBe(remote.serverUrl);
  expect(localStorage.getItem(remoteKey)).toBe(remote.token);

  await restore();
  expect(localStorage.getItem(remoteKey)).toBeNull();
  localStorage.clear();
  await restore();
  expect(getServerUrl()).toBe(remote.serverUrl);
  expect(getAuthToken()).toBe(remote.token);
});

it("keeps the current archive until reload, then ignores a stale remote after disconnect", async () => {
  desktop(remote);
  await restore();
  await commitRemoteSelection(local);
  expect(getServerUrl()).toBe(remote.serverUrl);
  expect(getAuthToken()).toBe(remote.token);

  localStorage.setItem(SERVER_URL_KEY, remote.serverUrl);
  localStorage.setItem(remoteKey, remote.token);
  localStorage.setItem(localKey, "local");
  await restore();
  expect(getServerUrl()).toBe("");
  expect(getAuthToken(remote.serverUrl)).toBe("");
  expect(getAuthToken()).toBe("local");
});

it("sends the renewed desktop token to the saved server with WebView storage blocked", async () => {
  desktop();
  vi.stubGlobal("localStorage", undefined);
  await commitRemoteSelection(remote);
  await restore();
  expect(getAuthToken("https://other.example.test")).toBe("");
  await commitAuthToken("renewed");
  expect(getAuthToken()).toBe(remote.token);
  await restore();

  const fetch = vi.fn(async (_url: string, _init: RequestInit) => new Response("{}"));
  vi.stubGlobal("fetch", fetch);
  await orvalFetch("/api/v1/version", {});
  const [url, init] = fetch.mock.calls[0]!;
  expect(url).toBe(remote.serverUrl + "/api/v1/version");
  expect(new Headers(init.headers).get("Authorization")).toBe("Bearer renewed");
});

it("leaves the original choice intact if the browser cannot save the URL", async () => {
  const set = Storage.prototype.setItem;
  vi.spyOn(Storage.prototype, "setItem").mockImplementation(function (this: Storage, key, value) {
    if (key === SERVER_URL_KEY) throw new DOMException("full", "QuotaExceededError");
    set.call(this, key, value);
  });
  await expect(commitRemoteSelection(remote)).rejects.toThrow("full");
  expect(getServerUrl()).toBe("");
  expect(localStorage.getItem(remoteKey)).toBeNull();
});

it("uses per-origin storage even when an older desktop exposes Tauri", async () => {
  const invoke = vi.fn();
  vi.stubGlobal("__TAURI__", { core: { invoke } });
  await restore();
  await commitAuthToken("local");
  await commitRemoteSelection(remote);
  expect(localStorage.getItem(SERVER_URL_KEY)).toBe(remote.serverUrl);
  expect(localStorage.getItem(remoteKey)).toBe(remote.token);
  await commitAuthToken("new");
  expect(localStorage.getItem(remoteKey)).toBe("new");
  await commitRemoteSelection(local);
  expect(localStorage.getItem(remoteKey)).toBeNull();
  expect(getAuthToken()).toBe("local");
  expect(invoke).not.toHaveBeenCalled();
});
