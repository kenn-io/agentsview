// @vitest-environment jsdom
import { expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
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
