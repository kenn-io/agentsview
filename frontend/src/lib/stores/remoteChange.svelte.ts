import { showFlash } from "@kenn-io/kit-ui";
import {
  commitAuthToken,
  commitRemoteSelection,
  getAuthToken,
  isRemoteConnection,
  setAuthToken,
} from "../api/runtime.js";
import { m } from "../i18n/index.js";
import { settings } from "./settings.svelte.js";

// The prompt can move between Settings and the main view during a save.
// Hold one lock through reload so no second action can undo the first.
class RemoteChangeStore {
  pending = $state(false);
  token = $derived(settings.needsAuth ? getAuthToken() : "");

  private async saveAndReload(save: () => Promise<void>) {
    if (this.pending) return;
    this.pending = true;
    try {
      await save();
    } catch {
      this.pending = false;
      showFlash(m.app_auth_save_failed(), { tone: "danger" });
      return;
    }
    window.location.reload();
  }

  connect(serverUrl: string, token: string) {
    return this.saveAndReload(() => commitRemoteSelection({ serverUrl, token }));
  }

  authenticate = () => {
    const token = this.token.trim();
    if (token) return this.saveAndReload(() => commitAuthToken(token));
  };

  reset = async () => {
    if (this.pending) return;
    if (isRemoteConnection()) return this.connect("", "");
    // Clearing a local token leaves the archive (including a one-time local
    // choice) alone. Retry settings without reopening the saved remote.
    setAuthToken("");
    this.token = "";
    await settings.load();
  };
}

export const remoteChange = new RemoteChangeStore();
