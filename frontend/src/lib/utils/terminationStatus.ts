import { m } from "../i18n/index.js";

/** Splits the comma-separated termination filter into distinct statuses. */
export function parseTerminationStatuses(termination: string): string[] {
  return [...new Set(termination.split(",").filter((s) => s.length > 0))];
}

export function terminationStatusLabel(status: string): string {
  switch (status) {
    case "active":
      return m.sidebar_active();
    case "stale":
      return m.sidebar_stale();
    case "unclean":
      return m.sidebar_unclean();
    default:
      return status;
  }
}
