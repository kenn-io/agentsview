import { commitAuthToken, getAuthToken, resetAuthentication } from "../api/runtime.js";
import { flushDesktopPreferences } from "../api/desktopPreferences.js";
import { m } from "../i18n/index.js";
import { settings } from "./settings.svelte.js";

// A save can outlive its view. Keep the other views locked through the reload
// so an earlier save cannot overwrite a later disconnect.
class RemoteChangeStore {
  pending = $state(false);
  error = $state<string | null>(null);
  token = $derived(settings.needsAuth ? getAuthToken() : "");

  async save(commit: () => Promise<void>): Promise<boolean> {
    if (this.pending) return false;
    this.pending = true;
    this.error = null;
    try {
      await commit();
      await flushDesktopPreferences();
      return true;
    } catch {
      this.error = m.app_auth_save_failed();
      this.pending = false;
      return false;
    }
  }

  authenticate = async () => {
    const token = this.token.trim();
    if (token && (await this.save(() => commitAuthToken(token)))) window.location.reload();
  };

  reset = async () => {
    if (!(await this.save(resetAuthentication))) return;
    this.token = "";
    try {
      await settings.load();
    } finally {
      this.end();
    }
  };

  end(): void {
    this.pending = false;
    this.error = null;
  }
}

export const remoteChange = new RemoteChangeStore();
