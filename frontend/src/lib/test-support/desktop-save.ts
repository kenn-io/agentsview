import { onTestFinished, vi } from "vite-plus/test";

/**
 * Stubs the desktop bridge with a save that stays pending until `finishSave()`,
 * and replaces `window.location` with a `reload` spy. Both are restored when
 * the test finishes.
 */
export function stubPendingDesktopSave() {
  let resolveSave!: () => void;
  const invoke = vi.fn(
    () =>
      new Promise<void>((resolve) => {
        resolveSave = resolve;
      }),
  );
  vi.stubGlobal("__TAURI__", { core: { invoke } });
  const reload = vi.fn();
  const originalLocation = window.location;
  Object.defineProperty(window, "location", { value: { reload }, writable: true });
  onTestFinished(() => {
    Object.defineProperty(window, "location", { value: originalLocation, writable: true });
    vi.unstubAllGlobals();
  });
  return { invoke, reload, finishSave: () => resolveSave() };
}
