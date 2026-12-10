import { m } from "../i18n/index.js";

/**
 * Runs one change to the remote-server choice at a time across the page.
 *
 * Authenticating, connecting, and disconnecting each save the choice and then
 * reload the page or the settings. A handler keeps running after its view
 * closes, so without one shared lock a change started from another view could
 * finish first and then be overwritten by the slower one. Views disable these
 * actions while the lock is held.
 */
class RemoteChangeStore {
  pending = $state(false);
  /** Why the last save failed, shown by whichever view is open. */
  error: string | null = $state(null);

  /**
   * Saves a change under the lock. Returns false when another change holds the
   * lock or the save fails. On success the caller keeps the lock, and releases
   * it with `end()` unless the page reloads.
   */
  async save(commit: () => Promise<void>): Promise<boolean> {
    if (this.pending) return false;
    this.pending = true;
    this.error = null;
    try {
      await commit();
      return true;
    } catch {
      this.error = m.app_auth_save_failed();
      this.pending = false;
      return false;
    }
  }

  end(): void {
    this.pending = false;
    this.error = null;
  }
}

export const remoteChange = new RemoteChangeStore();
