// @vitest-environment jsdom
import { expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { sync } from "../../stores/sync.svelte.js";
import PanelStatus from "./PanelStatus.svelte";

it("shows loading, or the error with Retry that is withheld while a retry runs", async () => {
  for (const [hasData, pending, error, showLoading] of [
    [false, false, null, true],
    [false, true, null, true],
    [true, false, null, false],
    [false, false, "request failed", false],
    [true, false, "request failed", false],
    [true, true, "request failed", false],
  ] as const) {
    const retry = vi.fn();
    const component = mount(PanelStatus, {
      target: document.body,
      props: { hasData, pending, error, onRetry: retry },
    });
    try {
      await tick();
      expect(document.querySelector('[role="status"]') !== null).toBe(showLoading);
      const alert = document.querySelector('[role="alert"]');
      const button = document.querySelector<HTMLButtonElement>("button");
      if (error) {
        expect(alert!.textContent).toContain("request failed");
        if (pending) {
          expect(button).toBeNull();
        } else {
          expect(button!.textContent).toBe("Retry");
          button!.click();
          expect(retry).toHaveBeenCalledOnce();
        }
      } else {
        expect(alert).toBeNull();
        expect(button).toBeNull();
      }
    } finally {
      await unmount(component);
    }
  }
});

it("keeps the loaded content's height while a filter change reloads the panel", async () => {
  let resized = () => {};
  vi.stubGlobal(
    "ResizeObserver",
    class {
      constructor(callback: () => void) {
        resized = callback;
      }
      observe() {}
      disconnect() {}
    },
  );
  const panel = document.createElement("section");
  document.body.append(panel);
  const props = $state({
    hasData: false,
    pending: true,
    error: null,
    onRetry: () => {},
    height: 168,
  });
  const component = mount(PanelStatus, { target: panel, props });
  const skeleton = () => panel.querySelector<HTMLElement>('[role="status"]');
  try {
    await tick();
    expect(skeleton()!.style.height).toBe("168px");

    props.hasData = true;
    await tick();
    expect(skeleton()).toBeNull();
    // A 300px panel whose content starts 40px down.
    Object.defineProperty(panel, "offsetHeight", { value: 300 });
    panel.getBoundingClientRect = () => new DOMRect(0, 0, 500, 300);
    panel.firstElementChild!.getBoundingClientRect = () => new DOMRect(0, 40, 500, 0);
    resized();

    props.hasData = false;
    await tick();
    expect(skeleton()!.style.height).toBe("260px");
  } finally {
    await unmount(component);
    panel.remove();
    vi.unstubAllGlobals();
  }
});

it("counts a slow read up, starts again for a new read, and covers a retry", async () => {
  vi.useFakeTimers({ toFake: ["performance", "setInterval", "clearInterval"] });
  const props = $state({
    hasData: false,
    pending: true,
    error: null as string | null,
    since: performance.now(),
    onRetry: () => {},
  });
  const component = mount(PanelStatus, { target: document.body, props });
  const text = () => document.querySelector(".load-wait")?.textContent?.replace(/\s+/g, " ").trim();
  const wait = async (ms: number) => {
    vi.advanceTimersByTime(ms);
    await tick();
  };
  try {
    await tick();
    await wait(2000);
    expect(text()).toBeUndefined();
    await wait(10_000);
    expect(text()).toBe("Loading · 12 s");
    sync.syncing = true;
    await tick();
    expect(text()).toBe("Loading · 12 s Slower while a sync is running");
    sync.syncing = false;

    // A filter change replaces the read.
    props.since = performance.now();
    await tick();
    expect(text()).toBeUndefined();
    await wait(4000);
    expect(text()).toBe("Loading · 4 s");

    props.pending = false;
    props.error = "stopped";
    await tick();
    expect(text()).toBeUndefined();
    expect(document.querySelector("button")).not.toBeNull();

    props.pending = true;
    props.since = performance.now();
    await tick();
    await wait(5000);
    expect(text()).toBe("Loading · 5 s");
    expect(document.querySelector('[role="alert"]')!.textContent).toContain("stopped");
    expect(document.querySelector("button")).toBeNull();
  } finally {
    sync.syncing = false;
    await unmount(component);
    vi.useRealTimers();
  }
});
