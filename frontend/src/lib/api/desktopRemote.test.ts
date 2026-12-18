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

it("migrates a visible legacy choice, then follows the file across ports", async () => {
  const invoke = desktop();
  localStorage.setItem(SERVER_URL_KEY, remote.serverUrl);
  localStorage.setItem(remoteKey, remote.token);
  await restore();
  expect(invoke).toHaveBeenLastCalledWith("persist_remote_selection", { selection: remote });
  expect(localStorage.getItem(remoteKey)).toBeNull();
  localStorage.clear();
  await restore();
  expect(invoke).toHaveBeenCalledTimes(3);
  expect(getServerUrl()).toBe(remote.serverUrl);
  expect(getAuthToken()).toBe(remote.token);
});

it("keeps an explicit disconnect over a stale origin without clearing local authentication", async () => {
  const invoke = desktop(remote);
  await restore();
  await commitRemoteSelection(local);
  expect(invoke).toHaveBeenLastCalledWith("persist_remote_selection", { selection: local });
  localStorage.setItem(SERVER_URL_KEY, remote.serverUrl);
  localStorage.setItem(remoteKey, remote.token);
  localStorage.setItem(localKey, "local");
  await restore();
  expect(getServerUrl()).toBe("");
  expect(getAuthToken(remote.serverUrl)).toBe("");
  expect(getAuthToken()).toBe("local");
  expect(invoke).toHaveBeenCalledTimes(3);
});

it("uses the complete saved pair for API calls when WebView storage is full", async () => {
  desktop();
  const write = vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
    throw new DOMException("full", "QuotaExceededError");
  });
  await commitRemoteSelection(remote);
  expect(getServerUrl()).toBe("");
  await restore();
  expect(getAuthToken()).toBe(remote.token);
  await commitAuthToken("renewed");
  await restore();
  expect(write).not.toHaveBeenCalled();
  const fetch = vi.fn(async (_url: string, _init: RequestInit) => new Response("{}"));
  vi.stubGlobal("fetch", fetch);
  await orvalFetch("/api/v1/version", {});
  const [url, init] = fetch.mock.calls[0]!;
  expect(url).toBe(remote.serverUrl + "/api/v1/version");
  expect(new Headers(init.headers).get("Authorization")).toBe("Bearer renewed");
});

it("restores, switches and disconnects with storage entirely blocked", async () => {
  desktop(remote);
  vi.stubGlobal("localStorage", undefined);
  await restore();
  expect(getAuthToken()).toBe(remote.token);
  await commitRemoteSelection({ serverUrl: "https://new.example.test", token: "" });
  expect(getAuthToken()).toBe(remote.token);
  await restore();
  expect(getAuthToken(remote.serverUrl)).toBe("");
  expect(getAuthToken()).toBe("");
  await commitRemoteSelection(local);
  await restore();
  expect(getServerUrl()).toBe("");
  expect(getAuthToken()).toBe("");
});

it("does not overwrite an unreadable record or forget a failed migration", async () => {
  const invoke = desktop();
  vi.spyOn(console, "warn").mockImplementation(() => {});
  localStorage.setItem(SERVER_URL_KEY, remote.serverUrl);
  localStorage.setItem(remoteKey, remote.token);
  invoke.mockRejectedValueOnce(new Error("invalid JSON"));
  await expect(restore()).rejects.toThrow("invalid JSON");
  expect(invoke).toHaveBeenCalledOnce();
  invoke.mockResolvedValueOnce(null).mockRejectedValueOnce(new Error("disk full"));
  await restore();
  expect(localStorage.getItem(remoteKey)).toBe(remote.token);
  expect(getServerUrl()).toBe(remote.serverUrl);
});

it("keeps the active pair after a real desktop write failure", async () => {
  const invoke = desktop(remote);
  await restore();
  invoke.mockRejectedValueOnce(new Error("disk full"));
  await expect(commitRemoteSelection(local)).rejects.toThrow("disk full");
  expect(getServerUrl()).toBe(remote.serverUrl);
  expect(getAuthToken()).toBe(remote.token);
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

it.each(["browser", "old desktop"])("uses per-origin storage in a %s", async (client) => {
  const invoke = vi.fn();
  if (client === "old desktop") vi.stubGlobal("__TAURI__", { core: { invoke } });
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
