/**
 * Keeps the desktop app's remote-server choice in a file the desktop owns.
 *
 * The web app stores the selected server and its token in localStorage, which
 * the WebView scopes to the page origin, http://127.0.0.1:<port>. The desktop's
 * backend can come back on a different port, and that origin starts with empty
 * storage. The desktop file survives the change: every page load copies it into
 * localStorage before the app reads it, and every connect or disconnect writes
 * it before the page reloads. Browsers have no desktop bridge and keep their
 * existing localStorage behavior.
 */
import { getAuthToken, getServerUrl, setAuthToken, setServerUrl } from "./runtime.js";

/** A recorded choice. An empty `serverUrl` means the local backend. */
export interface RemoteSelection {
  serverUrl: string;
  token: string;
}

type DesktopInvoke = <T>(command: string, args?: Record<string, unknown>) => Promise<T>;

function desktopInvoke(): DesktopInvoke | undefined {
  if (typeof window === "undefined") return;
  const tauri = (window as Window & { __TAURI__?: { core?: { invoke?: DesktopInvoke } } })
    .__TAURI__;
  return tauri?.core?.invoke;
}

/** Applies a choice to this origin's storage, clearing the token before the URL. */
function applyLocally(selection: RemoteSelection): void {
  if (selection.serverUrl) {
    setServerUrl(selection.serverUrl);
    setAuthToken(selection.token);
    return;
  }
  // The token key depends on the current URL. Clear the remote server's token
  // while that URL is still selected, so the local backend's token survives.
  if (getServerUrl()) setAuthToken("");
  setServerUrl("");
}

/**
 * Brings this origin in line with the desktop file before the app starts. A
 * recorded choice wins, including an explicit choice of the local backend. With
 * nothing recorded yet, the origin's existing remote choice, saved by an
 * earlier version, becomes the recorded one. A read failure keeps the origin's
 * storage unchanged.
 */
export async function restoreDesktopRemoteSelection(): Promise<void> {
  const invoke = desktopInvoke();
  if (!invoke) return;
  let recorded: RemoteSelection | null;
  try {
    recorded = await invoke<RemoteSelection | null>("read_remote_selection");
  } catch (error) {
    console.warn("Could not read the desktop remote-server setting:", error);
    return;
  }
  if (recorded) {
    applyLocally(recorded);
    return;
  }
  const serverUrl = getServerUrl();
  if (!serverUrl) return;
  try {
    await invoke("persist_remote_selection", {
      selection: { serverUrl, token: getAuthToken(serverUrl) },
    });
  } catch (error) {
    console.warn("Could not save the desktop remote-server setting:", error);
  }
}

/**
 * Records a choice and then applies it to this origin. The desktop write
 * finishes first, so a reload that follows cannot restore the previous choice.
 * When that write fails, this rejects and leaves the origin's storage as it was.
 */
export async function commitRemoteSelection(selection: RemoteSelection): Promise<void> {
  const invoke = desktopInvoke();
  if (invoke) await invoke("persist_remote_selection", { selection });
  applyLocally(selection);
}

/** Records a new token for the currently selected server. */
export function commitAuthToken(token: string): Promise<void> {
  const serverUrl = getServerUrl();
  // The local backend's token is not part of the remote choice, so only this
  // origin stores it.
  if (!serverUrl) {
    setAuthToken(token);
    return Promise.resolve();
  }
  return commitRemoteSelection({ serverUrl, token });
}
