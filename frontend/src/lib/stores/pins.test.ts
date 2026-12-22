import { describe, it, expect, beforeEach, vi } from "vite-plus/test";
import { PinsService } from "../api/generated/index";
import { createPinsStore } from "./pins.svelte.js";

vi.mock("../api/runtime.js", () => ({
  isAbortError: vi.fn(() => false),
}));

vi.mock("../api/generated/index", () => ({
  PinsService: {
    getApiV1Pins: vi.fn().mockResolvedValue({ pins: [] }),
    getApiV1SessionsByIdPins: vi.fn().mockResolvedValue({ pins: [] }),
    postApiV1SessionsByIdMessagesByMessageIdPin: vi.fn().mockResolvedValue({ id: 1 }),
    deleteApiV1SessionsByIdMessagesByMessageIdPin: vi.fn().mockResolvedValue(undefined),
    deleteApiV1SessionsByIdPinReferencesByMessageKey: vi.fn().mockResolvedValue(undefined),
  },
}));

const pinsService = PinsService as unknown as {
  getApiV1Pins: ReturnType<typeof vi.fn>;
  getApiV1SessionsByIdPins: ReturnType<typeof vi.fn>;
  postApiV1SessionsByIdMessagesByMessageIdPin: ReturnType<typeof vi.fn>;
  deleteApiV1SessionsByIdMessagesByMessageIdPin: ReturnType<typeof vi.fn>;
  deleteApiV1SessionsByIdPinReferencesByMessageKey: ReturnType<typeof vi.fn>;
};

const PIN_ALPHA = {
  has_context_tokens: false,
  has_output_tokens: false,
  id: 1,
  session_id: "s1",
  message_id: 10,
  ordinal: 1,
  content: "alpha pin",
  role: "user",
  created_at: "",
  session_project: "alpha",
  session_title: "alpha session",
};
const PIN_BETA = {
  has_context_tokens: false,
  has_output_tokens: false,
  id: 2,
  session_id: "s2",
  message_id: 20,
  ordinal: 1,
  content: "beta pin",
  role: "user",
  created_at: "",
  session_project: "beta",
  session_title: "beta session",
};

describe("PinsStore mutations", () => {
  it("keeps a saved pin after a same-session reload when the final refetch fails", async () => {
    const store = createPinsStore();
    await store.loadForSession("s1");
    const write = Promise.withResolvers<{ id: number }>();
    pinsService.postApiV1SessionsByIdMessagesByMessageIdPin.mockReturnValueOnce(write.promise);
    const pending = store.togglePin("s1", 10, 1);
    await store.loadForSession("s1");
    pinsService.getApiV1SessionsByIdPins.mockRejectedValueOnce(new Error("offline"));
    write.resolve({ id: 1 });
    await expect(pending).resolves.toBe(true);
    expect(store.isPinned(10)).toBe(true);
  });

  it.each(["pin", "unpin", "reference"])(
    "propagates %s failure and keeps persisted state",
    async (operation) => {
      const store = createPinsStore();
      const pin =
        operation === "reference"
          ? { ...PIN_ALPHA, message_key: "old-message", unresolved: true }
          : PIN_ALPHA;
      const persisted = operation === "pin" ? [] : [pin];
      pinsService.getApiV1SessionsByIdPins.mockResolvedValue({ pins: persisted });
      pinsService.getApiV1Pins.mockResolvedValue({ pins: persisted });
      await store.loadForSession("s1");
      store.pins = persisted;
      const error = new Error("archive is read-only while it rebuilds");
      const write =
        operation === "reference"
          ? pinsService.deleteApiV1SessionsByIdPinReferencesByMessageKey
          : operation === "unpin"
            ? pinsService.deleteApiV1SessionsByIdMessagesByMessageIdPin
            : pinsService.postApiV1SessionsByIdMessagesByMessageIdPin;
      write.mockRejectedValueOnce(error);
      const mutation =
        operation === "reference" ? store.removeReference(pin) : store.togglePin("s1", 10, 1);
      await expect(mutation).rejects.toBe(error);
      if (operation === "reference")
        expect(write).toHaveBeenLastCalledWith({ id: "s1", messageKey: "old-message" });
      else if (operation === "unpin")
        expect(write).toHaveBeenLastCalledWith({ id: "s1", messageId: 10 });
      else expect(write).toHaveBeenLastCalledWith({ id: "s1", messageId: 10 }, {});
      expect(store.isPinned(10)).toBe(operation === "unpin");
      expect(store.pins).toEqual(persisted);
    },
  );
});

describe("PinsStore.loadAll project filtering", () => {
  let store: ReturnType<typeof createPinsStore>;

  beforeEach(() => {
    store = createPinsStore();

    pinsService.getApiV1Pins.mockResolvedValue({ pins: [] });
  });

  it("aborts an obsolete all-pins read when the project changes", async () => {
    pinsService.getApiV1Pins
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValueOnce({ pins: [PIN_BETA] });

    void store.loadAll("alpha");
    await Promise.resolve();
    await store.loadAll("beta");

    expect(vi.mocked(PinsService.getApiV1Pins).mock.calls[0]?.[1]?.signal?.aborted).toBe(true);
  });

  it("keeps all-pins and session-pins cancellation independent", async () => {
    pinsService.getApiV1Pins.mockImplementationOnce(() => new Promise(() => {}));
    pinsService.getApiV1SessionsByIdPins.mockImplementationOnce(() => new Promise(() => {}));

    void store.loadAll();
    void store.loadForSession("s1");
    await Promise.resolve();
    store.cancelSessionPinsRead();

    expect(vi.mocked(PinsService.getApiV1Pins).mock.lastCall?.[1]?.signal?.aborted).toBe(false);
    expect(
      vi.mocked(PinsService.getApiV1SessionsByIdPins).mock.lastCall?.[1]?.signal?.aborted,
    ).toBe(true);
  });

  it("clears pins immediately when project changes before fetch resolves", async () => {
    // Load project alpha successfully first.
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [PIN_ALPHA] });
    await store.loadAll("alpha");
    expect(store.pins).toEqual([PIN_ALPHA]);

    // Switch to project beta — the fetch hangs; capture the in-flight call.
    let resolveBeta!: (v: { pins: (typeof PIN_BETA)[] }) => void;
    pinsService.getApiV1Pins.mockReturnValue(
      new Promise((r) => {
        resolveBeta = r;
      }),
    );
    const betaLoad = store.loadAll("beta");

    // Before beta resolves, pins must already be empty.
    expect(store.pins).toHaveLength(0);

    // Resolve the beta fetch normally.
    resolveBeta({ pins: [PIN_BETA] });
    await betaLoad;
    expect(store.pins).toEqual([PIN_BETA]);
  });

  it("keeps pins empty after a failed load when project changes (regression)", async () => {
    // Load project alpha successfully.
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [PIN_ALPHA] });
    await store.loadAll("alpha");
    expect(store.pins).toEqual([PIN_ALPHA]);

    // Switch to beta — the fetch fails.
    pinsService.getApiV1Pins.mockRejectedValue(new Error("network error"));
    await store.loadAll("beta");

    // Must not fall back to alpha's pins.
    expect(store.pins).toHaveLength(0);
    expect(store.loading).toBe(false);
  });

  it("preserves stale pins during re-fetch for the same project", async () => {
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [PIN_ALPHA] });
    await store.loadAll("alpha");

    // Re-fetch the same project — fetch hangs.
    let resolve!: (v: { pins: (typeof PIN_ALPHA)[] }) => void;
    pinsService.getApiV1Pins.mockReturnValue(
      new Promise((r) => {
        resolve = r;
      }),
    );
    const refetch = store.loadAll("alpha");

    // Pins must still be visible while the same-project refresh is in-flight.
    expect(store.pins).toEqual([PIN_ALPHA]);

    resolve({ pins: [PIN_ALPHA] });
    await refetch;
  });

  it("shows correct project pins after failed then successful project switch", async () => {
    // Load alpha.
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [PIN_ALPHA] });
    await store.loadAll("alpha");

    // Switch to beta — fails.
    pinsService.getApiV1Pins.mockRejectedValue(new Error("network error"));
    await store.loadAll("beta");
    expect(store.pins).toHaveLength(0);

    // Switch back to alpha — succeeds.
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [PIN_ALPHA] });
    await store.loadAll("alpha");
    expect(store.pins).toEqual([PIN_ALPHA]);
  });

  it("does not apply a superseded load response after project changes", async () => {
    // Start a slow alpha load.
    let resolveAlpha!: (v: { pins: (typeof PIN_ALPHA)[] }) => void;
    pinsService.getApiV1Pins.mockReturnValueOnce(
      new Promise((r) => {
        resolveAlpha = r;
      }),
    );
    const alphaLoad = store.loadAll("alpha");

    // Before alpha resolves, switch to beta (fast, succeeds).
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [PIN_BETA] });
    await store.loadAll("beta");
    expect(store.pins).toEqual([PIN_BETA]);

    // Now the stale alpha response arrives — must be discarded.
    resolveAlpha({ pins: [PIN_ALPHA] });
    await alphaLoad;
    expect(store.pins).toEqual([PIN_BETA]);
  });
});

describe("retained pin references", () => {
  it("does not mark a reused ordinal pinned and removes the retained message key", async () => {
    const store = createPinsStore();
    const oldPin = {
      ...PIN_ALPHA,
      message_id: 1,
      ordinal: 1,
      message_key: "old-message",
      unresolved: true,
    };
    const currentPin = {
      ...PIN_ALPHA,
      id: 2,
      message_id: 2,
      ordinal: 2,
      message_key: "current-message",
    };
    pinsService.getApiV1SessionsByIdPins.mockResolvedValue({ pins: [oldPin, currentPin] });
    await store.loadForSession("s1");
    expect(store.isPinned(1)).toBe(false);
    expect(store.isPinned(2)).toBe(true);
    store.pins = [oldPin, currentPin];
    pinsService.getApiV1Pins.mockResolvedValue({ pins: [currentPin] });
    await store.removeReference(oldPin);
    expect(PinsService.deleteApiV1SessionsByIdPinReferencesByMessageKey).toHaveBeenLastCalledWith({
      id: "s1",
      messageKey: "old-message",
    });
    expect(store.pins.map((p) => p.message_key)).toEqual(["current-message"]);
  });
});
