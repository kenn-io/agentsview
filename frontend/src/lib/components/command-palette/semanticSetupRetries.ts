// Builds whose completed last_result has already driven one automatic
// search retry. Module-level so it survives the remounts the command palette
// performs each time the underlying search 501s again: a retired generation
// whose daemon still reports the old last_result would otherwise loop
// search + status forever. One auto-retry per observed build, then the panel
// shows setup controls instead. Keyed on build_id plus started_at because
// build_id is daemon-process-local and restarts from 1 after a daemon
// restart.
export const resolvedBuildIds = new Set<string>();

export function resolvedBuildKey(status: { build_id?: number; started_at?: string }): string {
  return `${status.build_id ?? 0}:${status.started_at ?? ""}`;
}

// Testing-only: clear the module-level retry ledger between cases so remount
// behavior can be exercised in isolation.
export function __resetResolvedBuildIds(): void {
  resolvedBuildIds.clear();
}
