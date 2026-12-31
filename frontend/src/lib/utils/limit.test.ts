import { describe, it, expect, vi } from "vite-plus/test";
import { createLimiter } from "./limit.js";

describe("createLimiter", () => {
  it("keeps the limit when a task arrives just as a place frees", async () => {
    const limiter = createLimiter(3);
    const started: PromiseWithResolvers<void>[] = [];
    const task = () => {
      const running = Promise.withResolvers<void>();
      started.push(running);
      return running.promise;
    };
    const runs = Array.from({ length: 4 }, () => limiter.run(task));
    // Arrives between one task finishing and the queued one waking.
    void started[0]!.promise.then(() => runs.push(limiter.run(task)));
    started[0]!.resolve();
    await vi.waitFor(() => expect(started.length).toBeGreaterThan(3));
    expect(started).toHaveLength(4);

    for (let i = 1; i < 5; i++) {
      await vi.waitFor(() => expect(started.length).toBeGreaterThan(i));
      started[i]!.resolve();
    }
    await Promise.all(runs);
  });
});
