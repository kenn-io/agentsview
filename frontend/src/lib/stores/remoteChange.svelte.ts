/**
 * Lets one change to the remote-server choice run at a time across the page.
 *
 * Authenticating, connecting, and disconnecting each save the choice and then
 * reload the page or the settings. A handler keeps running after its view
 * closes, so a change started from another view could finish first and then be
 * overwritten by the slower one. Every handler claims this lock first, and the
 * views disable their actions while it is held.
 */
class RemoteChangeStore {
  /** True from the start of a change until its handler releases it. */
  pending = $state(false);

  /** Claims the lock; false when another change holds it. */
  begin(): boolean {
    if (this.pending) return false;
    this.pending = true;
    return true;
  }

  /** Releases the lock. A change that ends in a page reload keeps it. */
  end(): void {
    this.pending = false;
  }
}

export const remoteChange = new RemoteChangeStore();
