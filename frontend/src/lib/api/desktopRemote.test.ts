// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import {
  commitAuthToken,
  commitRemoteSelection,
  restoreDesktopRemoteSelection,
  type RemoteSelection,
} from "./desktopRemote.js";
import { getAuthToken, getServerUrl } from "./runtime.js";

const URL_KEY = "agentsview-server-url";
const LOCAL_TOKEN_KEY = "agentsview-auth-token";
const tokenKey = (url: string) => `agentsview-auth-token::${url}`;

/**
 * A stand-in for the desktop's two commands, backed by one in-memory record.
 * `undefined` is the missing file; an empty serverUrl is an explicit local choice.
 */
function desktopBridge(initial: RemoteSelection | undefined) {
  const state = { record: initial, writes: [] as RemoteSelection[] };
  const invoke = vi.fn(async (command: string, args?: Record<string, unknown>) => {
    if (command === "read_remote_selection") return state.record ?? null;
    if (command === "persist_remote_selection") {
      const selection = args!.selection as RemoteSelection;
      state.writes.push({ ...selection });
      state.record = { ...selection };
      return undefined;
    }
    throw new Error(`unexpected command ${command}`);
  });
  vi.stubGlobal("__TAURI__", { core: { invoke } });
  return { state, invoke };
}

afterEach(() => {
  localStorage.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("restoreDesktopRemoteSelection", () => {
  it("restores the recorded server and exact token into a fresh origin", async () => {
    const token = 'tok "quoted" \\ </script>';
    desktopBridge({ serverUrl: "https://remote.example.test/archive", token });

    await restoreDesktopRemoteSelection();

    expect(localStorage.getItem(URL_KEY)).toBe("https://remote.example.test/archive");
    expect(localStorage.getItem(tokenKey("https://remote.example.test/archive"))).toBe(token);
  });

  it("migrates a choice saved by an earlier version exactly once", async () => {
    localStorage.setItem(URL_KEY, "https://legacy.example.test");
    localStorage.setItem(tokenKey("https://legacy.example.test"), "legacy-token");
    const { state, invoke } = desktopBridge(undefined);

    await restoreDesktopRemoteSelection();
    await restoreDesktopRemoteSelection();

    expect(state.writes).toEqual([
      { serverUrl: "https://legacy.example.test", token: "legacy-token" },
    ]);
    expect(invoke).toHaveBeenCalledTimes(3);
    expect(localStorage.getItem(URL_KEY)).toBe("https://legacy.example.test");
    expect(localStorage.getItem(tokenKey("https://legacy.example.test"))).toBe("legacy-token");
  });

  it("leaves a local-only origin unrecorded when there is nothing to migrate", async () => {
    localStorage.setItem(LOCAL_TOKEN_KEY, "local-token");
    const { state } = desktopBridge(undefined);

    await restoreDesktopRemoteSelection();

    expect(state.writes).toEqual([]);
    expect(state.record).toBeUndefined();
    expect(localStorage.getItem(LOCAL_TOKEN_KEY)).toBe("local-token");
  });

  it("keeps an explicit disconnect over a stale remote server on another origin", async () => {
    // This origin still remembers a remote server from before the user
    // disconnected on a different backend port.
    localStorage.setItem(URL_KEY, "https://stale.example.test");
    localStorage.setItem(tokenKey("https://stale.example.test"), "stale-token");
    localStorage.setItem(LOCAL_TOKEN_KEY, "local-token");
    const { state } = desktopBridge({ serverUrl: "", token: "" });

    await restoreDesktopRemoteSelection();

    expect(localStorage.getItem(URL_KEY)).toBeNull();
    expect(localStorage.getItem(tokenKey("https://stale.example.test"))).toBeNull();
    expect(localStorage.getItem(LOCAL_TOKEN_KEY)).toBe("local-token");
    expect(state.writes).toEqual([]);
  });

  it("replaces a different server already stored for this origin", async () => {
    localStorage.setItem(URL_KEY, "https://old.example.test");
    localStorage.setItem(tokenKey("https://old.example.test"), "old-token");
    desktopBridge({ serverUrl: "https://new.example.test", token: "" });

    await restoreDesktopRemoteSelection();

    expect(getServerUrl()).toBe("https://new.example.test");
    expect(localStorage.getItem(tokenKey("https://new.example.test"))).toBeNull();
    expect(getAuthToken()).toBe("");
  });

  it("keeps the origin unchanged when the desktop record cannot be read", async () => {
    localStorage.setItem(URL_KEY, "https://current.example.test");
    const invoke = vi.fn().mockRejectedValue(new Error("invalid settings file"));
    vi.stubGlobal("__TAURI__", { core: { invoke } });
    vi.spyOn(console, "warn").mockImplementation(() => {});

    await restoreDesktopRemoteSelection();

    expect(invoke).toHaveBeenCalledOnce();
    expect(localStorage.getItem(URL_KEY)).toBe("https://current.example.test");
  });

  it("does nothing in a browser without the desktop bridge", async () => {
    localStorage.setItem(URL_KEY, "https://browser.example.test");

    await restoreDesktopRemoteSelection();

    expect(localStorage.getItem(URL_KEY)).toBe("https://browser.example.test");
  });
});

describe("commitRemoteSelection", () => {
  it("records the choice before it changes this origin", async () => {
    let storedWhenRecorded: string | null = "unset";
    const invoke = vi.fn(async () => {
      storedWhenRecorded = localStorage.getItem(URL_KEY);
    });
    vi.stubGlobal("__TAURI__", { core: { invoke } });

    await commitRemoteSelection({ serverUrl: "https://remote.example.test", token: "t" });

    expect(storedWhenRecorded).toBeNull();
    expect(invoke).toHaveBeenCalledWith("persist_remote_selection", {
      selection: { serverUrl: "https://remote.example.test", token: "t" },
    });
    expect(localStorage.getItem(URL_KEY)).toBe("https://remote.example.test");
    expect(localStorage.getItem(tokenKey("https://remote.example.test"))).toBe("t");
  });

  it("disconnecting clears the remote token and keeps the local token", async () => {
    localStorage.setItem(URL_KEY, "https://remote.example.test");
    localStorage.setItem(tokenKey("https://remote.example.test"), "remote-token");
    localStorage.setItem(LOCAL_TOKEN_KEY, "local-token");
    const { state } = desktopBridge({
      serverUrl: "https://remote.example.test",
      token: "remote-token",
    });

    await commitRemoteSelection({ serverUrl: "", token: "" });

    expect(state.record).toEqual({ serverUrl: "", token: "" });
    expect(localStorage.getItem(URL_KEY)).toBeNull();
    expect(localStorage.getItem(tokenKey("https://remote.example.test"))).toBeNull();
    expect(localStorage.getItem(LOCAL_TOKEN_KEY)).toBe("local-token");
  });

  it("leaves this origin unchanged and rejects when the desktop write fails", async () => {
    localStorage.setItem(URL_KEY, "https://remote.example.test");
    localStorage.setItem(tokenKey("https://remote.example.test"), "remote-token");
    const invoke = vi.fn().mockRejectedValue(new Error("disk full"));
    vi.stubGlobal("__TAURI__", { core: { invoke } });

    await expect(commitRemoteSelection({ serverUrl: "", token: "" })).rejects.toThrow("disk full");

    expect(localStorage.getItem(URL_KEY)).toBe("https://remote.example.test");
    expect(localStorage.getItem(tokenKey("https://remote.example.test"))).toBe("remote-token");
  });

  it("stores the choice in browser storage when there is no desktop bridge", async () => {
    localStorage.setItem(LOCAL_TOKEN_KEY, "local-token");

    await commitRemoteSelection({
      serverUrl: "https://remote.example.test",
      token: "browser-token",
    });

    expect(localStorage.getItem(URL_KEY)).toBe("https://remote.example.test");
    expect(localStorage.getItem(tokenKey("https://remote.example.test"))).toBe("browser-token");
    expect(localStorage.getItem(LOCAL_TOKEN_KEY)).toBe("local-token");

    await commitRemoteSelection({ serverUrl: "", token: "" });

    expect(localStorage.getItem(URL_KEY)).toBeNull();
    expect(localStorage.getItem(tokenKey("https://remote.example.test"))).toBeNull();
    expect(localStorage.getItem(LOCAL_TOKEN_KEY)).toBe("local-token");
  });
});

describe("commitAuthToken", () => {
  it("records the new token together with the selected server", async () => {
    localStorage.setItem(URL_KEY, "https://remote.example.test");
    const { state } = desktopBridge({ serverUrl: "https://remote.example.test", token: "old" });

    await commitAuthToken("new-token");

    expect(state.writes).toEqual([
      { serverUrl: "https://remote.example.test", token: "new-token" },
    ]);
    expect(localStorage.getItem(tokenKey("https://remote.example.test"))).toBe("new-token");
  });

  it("stores a local backend token only in this origin", async () => {
    const { state } = desktopBridge({ serverUrl: "", token: "" });

    await commitAuthToken("local-token");

    expect(state.writes).toEqual([]);
    expect(localStorage.getItem(LOCAL_TOKEN_KEY)).toBe("local-token");
  });
});
