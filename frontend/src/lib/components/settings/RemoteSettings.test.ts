// @vitest-environment jsdom
import { cleanup, fireEvent, render, waitFor } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { tick } from "svelte";

import { initI18n } from "../../i18n/index.js";
import { settings } from "../../stores/settings.svelte.js";
import { remoteChange } from "../../stores/remoteChange.svelte.js";
import RemoteSettings from "./RemoteSettings.svelte";

beforeEach(() => {
  localStorage.clear();
  remoteChange.end();
  initI18n();
  settings.requireAuth = false;
  settings.authToken = "";
  settings.saveError = null;
  settings.host = "127.0.0.1";
  settings.port = 8080;
  settings.restartSupported = true;
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  localStorage.clear();
  settings.requireAuth = false;
  settings.authToken = "";
  settings.saveError = null;
});

describe("RemoteSettings", () => {
  it.each([
    { apiVersion: 27, warningExpected: true },
    { apiVersion: 28, warningExpected: null },
  ])(
    "reports API $apiVersion when testing the connection",
    async ({ apiVersion, warningExpected }) => {
      const fetch = vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ api_version: apiVersion, version: "test" }), {
          headers: { "Content-Type": "application/json" },
        }),
      );
      vi.stubGlobal("fetch", fetch);
      const { getByRole, getByLabelText, findByText, queryByText } = render(RemoteSettings);
      await fireEvent.input(getByLabelText("Server URL"), {
        target: { value: "https://remote.example.test" },
      });
      await fireEvent.click(getByRole("button", { name: "Test connection" }));
      const connected = await findByText("Connected (vtest)");
      expect(connected.classList.contains("success")).toBe(true);
      const warning = queryByText(
        "Sessions won't update live: this server runs API 27. Upgrade it to API 28, or reload to see new messages.",
      );
      expect(warning?.classList.contains("warning") ?? null).toBe(warningExpected);
    },
  );

  it("copies the auth token", async () => {
    settings.requireAuth = true;
    settings.authToken = "example-token";
    const writeText = vi.fn().mockResolvedValue(undefined);
    const clipboardDescriptor = Object.getOwnPropertyDescriptor(navigator, "clipboard");
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
    try {
      const { getByRole } = render(RemoteSettings);
      const button = getByRole("button", { name: "Copy auth token: example-token" });
      await fireEvent.click(button);
      expect(writeText).toHaveBeenCalledWith("example-token");
    } finally {
      if (clipboardDescriptor) Object.defineProperty(navigator, "clipboard", clipboardDescriptor);
      else Reflect.deleteProperty(navigator, "clipboard");
    }
  });

  it("shows the auth notice without a restart button", () => {
    const { getByText, queryByRole } = render(RemoteSettings);

    expect(getByText("Auth changes take effect immediately.")).toBeTruthy();
    expect(queryByRole("button", { name: /Restart/ })).toBeNull();
    expect(queryByRole("status")).toBeNull();
  });

  it("reloads only after the desktop has recorded the new server", async () => {
    const originalLocation = window.location;
    const reload = vi.fn();
    let finishWrite!: () => void;
    const invoke = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finishWrite = resolve;
        }),
    );
    vi.stubGlobal("__TAURI__", { core: { invoke } });
    vi.useFakeTimers();
    try {
      Object.defineProperty(window, "location", { value: { reload }, writable: true });
      const view = render(RemoteSettings);
      await fireEvent.input(view.getByLabelText("Server URL"), {
        target: { value: "https://remote.example.test/" },
      });
      await fireEvent.input(view.getByLabelText("Auth token"), {
        target: { value: "remote-token" },
      });
      await fireEvent.click(view.getByRole("button", { name: "Connect" }));
      await vi.advanceTimersByTimeAsync(2_000);

      expect(invoke).toHaveBeenCalledWith("persist_remote_selection", {
        selection: { serverUrl: "https://remote.example.test", token: "remote-token" },
      });
      expect(reload).not.toHaveBeenCalled();
      expect(localStorage.getItem("agentsview-server-url")).toBeNull();

      finishWrite();
      await vi.advanceTimersByTimeAsync(0);
      expect((view.getByRole("button", { name: "Connect" }) as HTMLButtonElement).disabled).toBe(
        true,
      );
      await vi.advanceTimersByTimeAsync(500);

      expect(localStorage.getItem("agentsview-server-url")).toBe("https://remote.example.test");
      expect(reload).toHaveBeenCalledOnce();
    } finally {
      vi.useRealTimers();
      Object.defineProperty(window, "location", { value: originalLocation, writable: true });
    }
  });

  it("stays on the remote server and reports the failure when disconnecting cannot be saved", async () => {
    const originalLocation = window.location;
    const reload = vi.fn();
    localStorage.setItem("agentsview-server-url", "https://remote.example.test");
    const invoke = vi.fn().mockRejectedValue(new Error("disk full"));
    vi.stubGlobal("__TAURI__", { core: { invoke } });
    vi.useFakeTimers();
    try {
      Object.defineProperty(window, "location", { value: { reload }, writable: true });
      const view = render(RemoteSettings);
      await fireEvent.click(view.getByRole("button", { name: "Disconnect" }));
      await vi.advanceTimersByTimeAsync(1_000);

      expect(view.getByRole("alert").textContent).toBe(
        "Couldn't save the server choice, so nothing changed. Try again.",
      );
      expect(localStorage.getItem("agentsview-server-url")).toBe("https://remote.example.test");
      expect(reload).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
      Object.defineProperty(window, "location", { value: originalLocation, writable: true });
    }
  });

  it("shows the requested authentication state while saving", async () => {
    let releaseSave!: () => void;
    const saveSpy = vi.spyOn(settings, "save").mockImplementation(async (patch) => {
      expect(patch).toEqual({ require_auth: true });
      await new Promise<void>((resolve) => {
        releaseSave = resolve;
      });
      settings.requireAuth = true;
      return true;
    });
    const { getByRole } = render(RemoteSettings);
    const requireAuth = getByRole("switch", {
      name: "Require auth token",
    }) as HTMLInputElement;

    await fireEvent.click(requireAuth);
    await tick();

    try {
      expect(saveSpy).toHaveBeenCalledOnce();
      expect(requireAuth.checked).toBe(true);
      expect(requireAuth.disabled).toBe(true);
      expect(requireAuth.closest("label")?.textContent).toContain("Enabled");
    } finally {
      releaseSave();
      await saveSpy.mock.results[0]!.value;
      await tick();
    }
  });

  it("rolls back and announces the error when saving leaves authentication unchanged", async () => {
    settings.requireAuth = true;
    const reason =
      "Disable accept_session_push in operator configuration and restart the daemon before disabling authentication.";
    const saveSpy = vi.spyOn(settings, "save").mockImplementationOnce(async (patch) => {
      expect(patch).toEqual({ require_auth: false });
      settings.saveError = reason;
      return false;
    });
    const { getByRole, queryByRole } = render(RemoteSettings);
    const requireAuth = getByRole("switch", {
      name: "Require auth token",
    }) as HTMLInputElement;

    await fireEvent.click(requireAuth);
    await waitFor(() => expect(requireAuth.disabled).toBe(false));

    expect(saveSpy).toHaveBeenCalledOnce();
    expect(settings.requireAuth).toBe(true);
    expect(requireAuth.checked).toBe(true);
    expect(requireAuth.closest("label")?.textContent).toContain("Enabled");
    expect(getByRole("alert").textContent).toBe(reason);

    saveSpy.mockImplementationOnce(async (patch) => {
      expect(patch).toEqual({ require_auth: false });
      settings.saveError = null;
      settings.requireAuth = false;
      return true;
    });
    await fireEvent.click(requireAuth);
    await waitFor(() => expect(requireAuth.disabled).toBe(false));
    expect(queryByRole("alert")).toBeNull();
  });
});
