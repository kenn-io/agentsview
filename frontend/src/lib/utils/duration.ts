const DASH = "—";

export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return DASH;
  if (ms < 1_000) return `${Math.trunc(ms)}ms`;
  // Floor to one decimal so values just shy of a minute (e.g. 59_999ms)
  // can't round up to "60.0s" and read like a full minute. toFixed(1)
  // keeps the trailing zero for round seconds (e.g. 4_000 → "4.0s").
  if (ms < 60_000) return `${(Math.floor(ms / 100) / 10).toFixed(1)}s`;
  if (ms < 3_600_000) {
    const m = Math.floor(ms / 60_000);
    const s = Math.floor((ms % 60_000) / 1_000);
    return `${m}m ${s}s`;
  }
  const h = Math.floor(ms / 3_600_000);
  const m = Math.floor((ms % 3_600_000) / 60_000);
  return `${h}h ${m}m`;
}

/** Formats an analytics duration given in seconds. Rounds before splitting
 * into minutes, so 119.6 reads "2m 0s" rather than "1m 60s". */
export function formatSecondsDuration(sec: number): string {
  if (sec <= 0) return "-";
  if (sec < 1) return `${Math.round(sec * 1000)}ms`;
  // From 59.95 up, toFixed(1) would print "60.0s".
  if (sec < 59.95) return `${sec.toFixed(1)}s`;
  const total = Math.round(sec);
  return `${Math.floor(total / 60)}m ${total % 60}s`;
}
