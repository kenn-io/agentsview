/** Runs at most `max` tasks at once; the rest wait their turn, first come first served. */
export function createLimiter(max: number) {
  const queue: Array<() => void> = [];
  let active = 0;

  return {
    async run<T>(task: () => Promise<T>): Promise<T> {
      if (active >= max) {
        // The task that wakes us hands over its place, so the count stays put.
        await new Promise<void>((resolve) => queue.push(resolve));
      } else {
        active++;
      }
      try {
        return await task();
      } finally {
        // Above `max` (after releaseAll), give the place up instead of passing it on.
        if (active <= max && queue.length > 0) queue.shift()!();
        else active--;
      }
    },

    /** Starts every waiting task now, for callers whose tasks then return at once. */
    releaseAll(): void {
      const waiting = queue.splice(0);
      active += waiting.length;
      for (const resume of waiting) resume();
    },
  };
}

/**
 * The dashboard's slow reads. A browser opens six connections to one server, so
 * unlimited panel reads hold them all and a search waits behind them. Three
 * matches `bulkReadSlots` in internal/db/db.go: a fourth would only hold a
 * connection while the server makes it wait.
 */
export const panelReads = createLimiter(3);
