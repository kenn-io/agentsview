import { whileVisible } from "@kenn-io/kit-ui";
import type { LiveSource } from "../api/client.js";
import { watchEvents, type DataChangedEvent } from "../api/client.js";

type Listener = (e: DataChangedEvent) => void;

// Long-lived subscribers need a new stream if EventSource stops reconnecting.
export const EVENTS_STORE_HEAL_INTERVAL_MS = 60_000;

class EventsStore {
  private es: LiveSource | null = null;
  // Use a Map keyed by a unique per-call token so two subscribes
  // of the same function reference are tracked independently and
  // each unsubscribe only removes its own entry.
  private listeners = new Map<symbol, Listener>();
  private available = false;
  private stopWatching?: () => void;
  private resolveStartup!: () => void;
  private startup = new Promise<void>((resolve) => {
    this.resolveStartup = resolve;
  });
  private startupTimer: ReturnType<typeof setTimeout> | undefined;

  whenReady(timeoutMs: number): Promise<void> {
    this.startupTimer ??= setTimeout(() => this.settleStartup(), timeoutMs);
    return this.startup;
  }

  settleStartup() {
    this.resolveStartup();
  }

  /** Enable or disable the live event stream for the current backend mode. */
  setAvailable(available: boolean) {
    this.available = available;
    this.updateWatch();
    if (this.es === null) this.settleStartup();
  }

  /** Subscribe to every event. Returns unsubscribe. */
  subscribe(fn: Listener): () => void {
    const key = Symbol();
    this.listeners.set(key, fn);
    this.updateWatch();
    return () => {
      this.listeners.delete(key);
      if (this.listeners.size === 0) this.updateWatch();
    };
  }

  /** Subscribe with a trailing-edge debounce. The callback fires
   * once, `delayMs` after the last event in a burst, with the
   * most recent event's payload. Returns unsubscribe. */
  subscribeDebounced(fn: Listener, delayMs = 300): () => void {
    let timer: ReturnType<typeof setTimeout> | null = null;
    let latest: DataChangedEvent | null = null;

    const wrapped: Listener = (e) => {
      latest = e;
      if (timer !== null) clearTimeout(timer);
      timer = setTimeout(() => {
        timer = null;
        if (latest) fn(latest);
        latest = null;
      }, delayMs);
    };

    const unsub = this.subscribe(wrapped);
    return () => {
      unsub();
      if (timer !== null) {
        clearTimeout(timer);
        timer = null;
      }
    };
  }

  private updateWatch() {
    if (!this.available || !this.listeners.size) {
      this.stopWatching?.();
      this.stopWatching = undefined;
      return;
    }
    if (this.stopWatching) {
      if (this.es) this.ensureOpen();
      return;
    }
    const start = () => {
      this.ensureOpen();
      const timer = setInterval(() => this.ensureOpen(), EVENTS_STORE_HEAL_INTERVAL_MS);
      return () => {
        clearInterval(timer);
        this.es?.close();
        this.es = null;
      };
    };
    this.stopWatching = typeof document === "undefined" ? start() : whileVisible(start);
  }

  private ensureOpen() {
    const CLOSED = 2;
    if (this.es !== null && this.es.readyState !== CLOSED) {
      return;
    }
    this.es?.close();
    this.es = watchEvents((e) => {
      for (const fn of this.listeners.values()) fn(e);
    });
    const es = this.es;
    es.addEventListener("events_ready", () => {
      if (this.es !== es) return;
      for (const fn of this.listeners.values()) fn({ scope: "sync" });
      this.settleStartup();
    });
    es.addEventListener("error", () => this.settleStartup());
  }
}

export const events = new EventsStore();
