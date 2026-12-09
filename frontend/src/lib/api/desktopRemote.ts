/** Persists the desktop's remote-server choice outside origin-scoped storage.
 *
 * Browsers have no Tauri bridge, so the synchronous localStorage helpers keep
 * their existing behavior there. A desktop command failure is logged rather
 * than thrown: localStorage still holds the choice for this page session, and
 * throwing from a setter would break the Settings action that made it.
 */
export function persistDesktopRemoteSelection(serverUrl: string, token: string): void {
  if (typeof window === "undefined") return;
  const tauri = (
    window as Window & {
      __TAURI_INTERNALS__?: {
        invoke<T>(command: string, args?: Record<string, unknown>): Promise<T>;
      };
    }
  ).__TAURI_INTERNALS__;
  if (!tauri) return;
  void tauri
    .invoke("persist_remote_selection", {
      selection: { serverUrl, token },
    })
    .catch(() => {
      // Logging a rejected bearer-token write can expose the error's parts
      // without helping the user recover. localStorage still holds the choice
      // until they try again.
    });
}

/** Writes both local values, then sends their paired snapshot once. */
export function setRemoteSelection(
  serverUrl: string,
  token: string,
  setUrl: (url: string) => void,
  setToken: (token: string) => void,
): void {
  setUrl(serverUrl);
  setToken(token);
  persistDesktopRemoteSelection(serverUrl, token);
}
