export interface BrowserHost {
  connect(): Promise<void>;
  fetch(
    path: string,
  ): Promise<{ status: number; body: string; retryAfter?: string; error?: string }>;
  close(): Promise<void>;
}

type DesktopWindow = Window & {
  __TAURI__?: {
    core: { invoke<T>(command: string, args?: Record<string, unknown>): Promise<T> };
  };
  __AGENTSVIEW_DESKTOP_SETTINGS__?: boolean;
};

// Older desktop shells also expose Tauri but lack the settings commands.
export function desktopSettings() {
  const host = window as DesktopWindow;
  return host.__AGENTSVIEW_DESKTOP_SETTINGS__ === true ? host.__TAURI__?.core : undefined;
}

export function getBrowserHost(): BrowserHost | undefined {
  const tauri = (window as DesktopWindow).__TAURI__;
  if (!tauri) return;
  return {
    connect: () => tauri.core.invoke("claude_auth_connect"),
    fetch: (path) => tauri.core.invoke("claude_auth_fetch", { path }),
    close: () => tauri.core.invoke("claude_auth_close"),
  };
}
