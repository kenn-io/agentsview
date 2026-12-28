import type { LiveSource } from "../api/client.js";
import { watchEvents, type DataChangedEvent } from "../api/client.js";

type Listener = (e: DataChangedEvent) => void;

// How often the store checks whether a closed EventSource can be
// rebuilt. Long-lived subscribers (e.g. the sessions store) never
// resubscribe, so without this self-heal a circuit-breaker close
// would leave them permanently detached from live events.
export const EVENTS_STORE_HEAL_INTERVAL_MS = 60_000;

class EventsStore {
  private es: LiveSource | null = null;
  // Use a Map keyed by a unique per-call token so two subscribes
  // of the same function reference are tracked independently and
  // each unsubscribe only removes its own entry.
  private listeners = new Map<symbol, Listener>();
  private healTimer: ReturnType<typeof setInterval> | null = null;
  private available = false;
  private visibilityHandlerInstalled = false;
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
    if (!available) {
      this.close();
    } else if (this.listeners.size > 0) {
      this.ensureOpen();
      this.ensureHealTimer();
    }
    if (this.es === null) this.settleStartup();
  }

  /** Subscribe to every event. Returns unsubscribe. */
  subscribe(fn: Listener): () => void {
    const key = Symbol();
    this.listeners.set(key, fn);
    this.installVisibilityHandler();
    this.ensureOpen();
    this.ensureHealTimer();
    return () => {
      this.listeners.delete(key);
      if (this.listeners.size === 0) {
        this.close();
      }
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

  private ensureOpen() {
    if (!this.available) return;
    // Hidden streams consume HTTP/1.1 connections that API reads need.
    if (typeof document !== "undefined" && document.hidden) {
      return;
    }
    // The hub closes the stream after five errors. Rebuild it on the next retry.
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

  private close() {
    this.es?.close();
    this.es = null;
    if (this.healTimer !== null) {
      clearInterval(this.healTimer);
      this.healTimer = null;
    }
  }

  private ensureHealTimer() {
    if (!this.available) return;
    if (this.healTimer !== null) return;
    this.healTimer = setInterval(() => this.ensureOpen(), EVENTS_STORE_HEAL_INTERVAL_MS);
  }

  private installVisibilityHandler() {
    if (this.visibilityHandlerInstalled) return;
    if (typeof document === "undefined" || typeof document.addEventListener !== "function") {
      return;
    }
    this.visibilityHandlerInstalled = true;
    document.addEventListener("visibilitychange", () => {
      if (this.listeners.size === 0 || !this.available) return;
      if (document.hidden) {
        this.close();
        return;
      }
      this.ensureOpen();
      this.ensureHealTimer();
    });
  }
}

export const events = new EventsStore();
