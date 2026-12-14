/**
 * Runs at most `max` tasks at once; the rest wait their turn, first come first served.
 * `front` tasks go ahead of the others, in order among themselves.
 * Aborting `signal` drops a task that is still waiting.
 */
export function createLimiter(max: number) {
  const queue: Array<() => void> = [];
  const frontQueue: Array<() => void> = [];
  let active = 0;
  const abortReason = (signal: AbortSignal): unknown =>
    signal.reason ?? new DOMException("The operation was aborted.", "AbortError");

  return {
    async run<T>(task: () => Promise<T>, signal?: AbortSignal, { front = false } = {}): Promise<T> {
      if (signal?.aborted) throw abortReason(signal);
      if (active >= max) {
        // The task that wakes us hands over its place, so the count stays put.
        await new Promise<void>((resolve, reject) => {
          const waiting = front ? frontQueue : queue;
          const wake = () => {
            signal?.removeEventListener("abort", abort);
            resolve();
          };
          const abort = () => {
            waiting.splice(waiting.indexOf(wake), 1);
            reject(abortReason(signal!));
          };
          waiting.push(wake);
          signal?.addEventListener("abort", abort, { once: true });
        });
      } else {
        active++;
      }
      try {
        return await task();
      } finally {
        const next = frontQueue.shift() ?? queue.shift();
        if (next) next();
        else active--;
      }
    },
  };
}

/**
 * The background reads of the dashboard and the sidebar's visible rows. A browser
 * opens six connections to one server, so unlimited reads hold them all and a
 * search waits behind them. Three matches `bulkReadSlots` in internal/db/db.go:
 * a fourth would only hold a connection while the server makes it wait.
 */
export const panelReads = createLimiter(3);
