import { onTestFinished, vi } from "vite-plus/test";
import { restoreDesktopRemoteSelection } from "../api/runtime.js";

/** Pause the desktop write so tests can observe the UI before it completes. */
export function stubPendingDesktopSave() {
  const { promise, resolve: finishSave } = Promise.withResolvers<void>();
  const invoke = vi.fn(() => promise);
  vi.stubGlobal("__AGENTSVIEW_DESKTOP_SETTINGS__", true);
  vi.stubGlobal("__TAURI__", { core: { invoke } });
  const reload = vi.fn();
  const originalLocation = window.location;
  Object.defineProperty(window, "location", { value: { reload }, writable: true });
  onTestFinished(async () => {
    Object.defineProperty(window, "location", { value: originalLocation, writable: true });
    vi.unstubAllGlobals();
    await restoreDesktopRemoteSelection();
  });
  return { invoke, reload, finishSave };
}
