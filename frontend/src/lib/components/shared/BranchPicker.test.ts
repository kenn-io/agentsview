// @vitest-environment jsdom
import { composingKeydowns } from "../../test/ime.js";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { render } from "@testing-library/svelte";
import { NO_BRANCH_FILTER_TOKEN } from "../../branchFilters.js";
import BranchPicker from "./BranchPicker.svelte";

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
};

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

async function flush() {
  await tick();
  await Promise.resolve();
  await tick();
}

function rowNames(): string[] {
  return Array.from(document.querySelectorAll<HTMLButtonElement>("[role=option]:not(.all)")).map(
    (row) => row.textContent?.trim() ?? "",
  );
}

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) {
    unmount(component);
    component = undefined;
  }
  vi.useRealTimers();
  document.body.innerHTML = "";
});

describe("BranchPicker", () => {
  it("forwards project scope and shows the refine message when more exist", async () => {
    const search = vi.fn().mockResolvedValue({
      branches: Array.from({ length: 3 }, (_, i) => ({ branch: `branch-${i}` })),
      has_more: true,
    });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "multi",
        selected: [],
        projects: ["project-a"],
        search,
        resultLimit: 3,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });

    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    expect(search).toHaveBeenCalledWith({
      projects: ["project-a"],
      search: "",
      limit: 3,
    });
    expect(document.body.textContent).toContain("More branches exist. Refine your search.");
  });

  it("reports a failed search with Retry and keeps the selection listed", async () => {
    const search = vi
      .fn()
      .mockRejectedValueOnce(new Error("server unreachable"))
      .mockResolvedValueOnce({ branches: [{ branch: "dev" }], has_more: false });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "multi",
        selected: ["main"],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });

    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    expect(document.body.textContent).toContain("server unreachable");
    expect(document.body.textContent).not.toContain("No matching branches");
    expect(rowNames()).toEqual(["main"]);

    const retry = Array.from(document.querySelectorAll("button")).find(
      (button) => button.textContent?.trim() === "Retry",
    );
    expect(retry).toBeDefined();
    retry!.click();
    await flush();

    expect(search).toHaveBeenCalledTimes(2);
    expect(document.body.textContent).not.toContain("server unreachable");
    expect(rowNames()).toEqual(["main", "dev"]);
  });

  it("pins the no-branch option outside bounded results", async () => {
    const search = vi.fn().mockResolvedValue({
      branches: Array.from({ length: 3 }, (_, i) => ({ branch: `branch-${i}` })),
      has_more: true,
    });
    const onChange = vi.fn();
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "multi",
        selected: [],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        noBranchLabel: "(no branch)",
        resultLimit: 3,
        onChange,
      },
    });

    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    // The pinned row is extra: a full page of three still lists all three.
    expect(rowNames()).toEqual(["(no branch)", "branch-0", "branch-1", "branch-2"]);

    const noBranchOption = Array.from(
      document.querySelectorAll<HTMLButtonElement>("[role=option]:not(.all)"),
    ).find((row) => row.textContent?.includes("(no branch)"));
    noBranchOption!.click();

    expect(onChange).toHaveBeenCalledWith([NO_BRANCH_FILTER_TOKEN]);
  });

  it("pins selected branches above search results without duplicating them", async () => {
    const search = vi.fn().mockResolvedValue({
      branches: [{ branch: "feature" }, { branch: "main" }],
      has_more: false,
    });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "multi",
        selected: ["main", "selected-only"],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });

    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    expect(search).toHaveBeenCalledWith({ search: "", limit: 100 });
    expect(rowNames()).toEqual(["main", "selected-only", "feature"]);
  });

  it("keeps keyboard focus on a chosen branch when its row moves", async () => {
    const search = vi.fn().mockResolvedValue({
      branches: [{ branch: "alpha" }, { branch: "beta" }, { branch: "gamma" }],
      has_more: false,
    });
    const view = render(BranchPicker, {
      mode: "multi",
      selected: [] as string[],
      projects: [],
      search,
      label: "Branch",
      allLabel: "All branches",
      placeholder: "Search branches",
      clearSearchLabel: "Clear branch search",
      loadingLabel: "Loading branches…",
      emptyLabel: "No matching branches",
      refineLabel: "More branches exist. Refine your search.",
      onChange: (values: string[]) => {
        void view.rerender({ selected: values });
      },
    });
    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    const gamma = Array.from(document.querySelectorAll<HTMLButtonElement>("[role=option]")).find(
      (row) => row.textContent?.trim() === "gamma",
    )!;
    gamma.focus();
    gamma.click();
    await flush();

    expect(rowNames()).toEqual(["gamma", "alpha", "beta"]);
    expect(document.activeElement?.textContent?.trim()).toBe("gamma");

    for (const event of composingKeydowns("Escape")) document.activeElement!.dispatchEvent(event);
    await flush();
    expect(document.querySelector("[role=listbox]")).not.toBeNull();

    document.activeElement!.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true }),
    );
    await flush();

    expect(document.querySelector("[role=listbox]")).toBeNull();
    view.unmount();
  });

  describe("dismissal", () => {
    async function openPicker() {
      const search = vi.fn().mockResolvedValue({
        branches: [{ branch: "alpha" }],
        has_more: false,
      });
      const view = render(BranchPicker, {
        mode: "multi",
        selected: [],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      });
      const trigger = document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!;
      trigger.click();
      await flush();
      return { view, trigger };
    }

    async function pressEscape(init: KeyboardEventInit = {}) {
      const event = new KeyboardEvent("keydown", {
        key: "Escape",
        bubbles: true,
        cancelable: true,
        ...init,
      });
      document.activeElement!.dispatchEvent(event);
      await flush();
      return event;
    }

    const list = () => document.querySelector("[role=listbox]");

    it("clears the search text first, then closes and returns focus", async () => {
      const { view, trigger } = await openPicker();
      const input = document.querySelector<HTMLInputElement>("input")!;
      input.value = "alp";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      await flush();

      expect((await pressEscape()).defaultPrevented).toBe(true);
      expect(input.value).toBe("");
      expect(list()).not.toBeNull();

      expect((await pressEscape()).defaultPrevented).toBe(true);
      expect(list()).toBeNull();
      expect(document.activeElement).toBe(trigger);
      view.unmount();
    });

    it("claims Escape while focus is on the trigger or nowhere", async () => {
      const { view, trigger } = await openPicker();
      trigger.focus();
      expect((await pressEscape()).defaultPrevented).toBe(true);
      expect(list()).toBeNull();
      // A held key repeats. Its repeats must not reach the page behind.
      expect((await pressEscape({ repeat: true })).defaultPrevented).toBe(true);

      trigger.click();
      await flush();
      (document.activeElement as HTMLElement).blur();
      expect(document.activeElement).toBe(document.body);
      expect((await pressEscape()).defaultPrevented).toBe(true);
      expect(list()).toBeNull();

      expect((await pressEscape()).defaultPrevented).toBe(false);
      view.unmount();
    });

    it("closes on a press outside or when focus moves outside, not inside", async () => {
      const outside = document.createElement("button");
      document.body.append(outside);
      const { view, trigger } = await openPicker();

      const row = document.querySelector<HTMLElement>("[data-branch=alpha]")!;
      row.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
      row.focus();
      await flush();
      expect(list()).not.toBeNull();

      outside.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
      await flush();
      expect(list()).toBeNull();

      trigger.click();
      await flush();
      expect(list()).not.toBeNull();
      outside.focus();
      await flush();
      expect(list()).toBeNull();
      expect(document.activeElement).toBe(outside);
      view.unmount();
    });
  });

  it("gives the full name of a branch too long for its row or the trigger", async () => {
    const long = "feat/usage-attribution-panel-treemap-fold-small-branches";
    const sibling = "feat/usage-attribution-panel-treemap-fold-small-projects";
    const search = vi.fn().mockResolvedValue({
      branches: [{ branch: long }, { branch: sibling }],
      has_more: false,
    });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "multi",
        selected: [long],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });
    const trigger = document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!;
    expect(trigger.title).toBe(`Branch: ${long}`);

    trigger.click();
    await flush();

    const titles = Array.from(
      document.querySelectorAll<HTMLButtonElement>("[role=option]:not(.all)"),
    ).map((row) => row.title);
    expect(titles).toEqual([long, sibling]);
  });

  it("reloads with a changed project scope while open", async () => {
    const search = vi.fn().mockResolvedValue({ branches: [], has_more: false });
    const view = render(BranchPicker, {
      mode: "single",
      selected: [],
      projects: ["project-a"],
      search,
      label: "Branch",
      allLabel: "All branches",
      placeholder: "Search branches",
      clearSearchLabel: "Clear branch search",
      loadingLabel: "Loading branches…",
      emptyLabel: "No matching branches",
      refineLabel: "More branches exist. Refine your search.",
      onChange: () => {},
    });
    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    await view.rerender({ projects: ["project-b"] });
    await flush();

    expect(search).toHaveBeenLastCalledWith({
      projects: ["project-b"],
      search: "",
      limit: 100,
    });
    view.unmount();
  });

  it("places the panel below the trigger in viewport coordinates", async () => {
    const search = vi.fn().mockResolvedValue({ branches: [], has_more: false });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "single",
        selected: [],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });
    const trigger = document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!;
    vi.spyOn(trigger, "getBoundingClientRect").mockReturnValue({
      x: 20,
      y: 30,
      top: 30,
      right: 152,
      bottom: 58,
      left: 20,
      width: 132,
      height: 28,
      toJSON: () => ({}),
    });

    trigger.click();
    await flush();

    const panel = document.querySelector<HTMLElement>(".branch-picker-panel")!;
    expect(panel.style.left).toBe("20px");
    expect(panel.style.top).toBe("62px");
  });

  it("waits for the debounce before searching typed text", async () => {
    vi.useFakeTimers();
    const search = vi.fn().mockResolvedValue({ branches: [], has_more: false });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "single",
        selected: [],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });
    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    const input = document.querySelector<HTMLInputElement>("input")!;
    input.value = "queued";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await flush();

    expect(search).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(249);
    expect(search).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(search).toHaveBeenLastCalledWith({ search: "queued", limit: 100 });
  });

  it("cancels a queued search when the picker closes", async () => {
    vi.useFakeTimers();
    const search = vi.fn().mockResolvedValue({ branches: [], has_more: false });
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "single",
        selected: [],
        projects: [],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });
    const trigger = document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!;
    trigger.click();
    await flush();
    const input = document.querySelector<HTMLInputElement>("input")!;
    input.value = "queued";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    trigger.click();
    await vi.advanceTimersByTimeAsync(250);

    expect(search).toHaveBeenCalledTimes(1);
  });

  it("debounces search and suppresses stale responses", async () => {
    vi.useFakeTimers();
    const first = deferred<{ branches: { branch: string }[]; has_more: boolean }>();
    const second = deferred<{ branches: { branch: string }[]; has_more: boolean }>();
    const search = vi
      .fn()
      .mockResolvedValueOnce({ branches: [], has_more: false })
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise);
    component = mount(BranchPicker, {
      target: document.body,
      props: {
        mode: "single",
        selected: [],
        projects: ["project-a"],
        search,
        label: "Branch",
        allLabel: "All branches",
        placeholder: "Search branches",
        clearSearchLabel: "Clear branch search",
        loadingLabel: "Loading branches…",
        emptyLabel: "No matching branches",
        refineLabel: "More branches exist. Refine your search.",
        onChange: () => {},
      },
    });
    document.querySelector<HTMLButtonElement>(".branch-picker-trigger")!.click();
    await flush();

    const input = document.querySelector<HTMLInputElement>("input")!;
    input.value = "old";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await vi.advanceTimersByTimeAsync(250);
    input.value = "new";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await vi.advanceTimersByTimeAsync(250);

    second.resolve({ branches: [{ branch: "new-result" }], has_more: false });
    await flush();
    first.resolve({ branches: [{ branch: "old-result" }], has_more: false });
    await flush();

    expect(search).toHaveBeenLastCalledWith({
      projects: ["project-a"],
      search: "new",
      limit: 100,
    });
    expect(rowNames()).toEqual(["new-result"]);
  });
});
