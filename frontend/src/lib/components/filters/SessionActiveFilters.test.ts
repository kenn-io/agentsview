import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { flushSync, mount, unmount } from "svelte";
import SessionActiveFilters from "./SessionActiveFilters.svelte";
import { sessions } from "../../stores/sessions.svelte.js";
import { routeParamsFromSearch } from "../../stores/sessionRouteParams.js";

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  document.body.innerHTML = "";
  sessions.filters.project = "";
  sessions.filters.labels = [];
  sessions.filters.pr = "";
  sessions.filters.termination = "";
  vi.restoreAllMocks();
});

describe("SessionActiveFilters clear all", () => {
  it("clears usage filters while preserving hidden session filters", () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    sessions.filters.project = "alpha";
    sessions.filters.labels = ["ticket=example"];
    sessions.filters.pr = "acme/widgets#42";
    const onClearProjects = vi.fn();

    component = mount(SessionActiveFilters, {
      target: document.body,
      props: { onClearProjects },
    });
    flushSync();

    const clearAll = document.querySelector<HTMLButtonElement>(".clear-all");
    expect(clearAll).not.toBeNull();
    clearAll?.click();
    flushSync();

    expect(onClearProjects).toHaveBeenCalledOnce();
    expect(sessions.filters.project).toBe("");
    expect(sessions.filters.labels).toEqual(["ticket=example"]);
    expect(sessions.filters.pr).toBe("acme/widgets#42");
  });
});

describe("SessionActiveFilters status chips", () => {
  it("shows a chip per selected status and removes only the clicked one", () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    sessions.filters.termination = "stale,unclean";

    component = mount(SessionActiveFilters, { target: document.body });
    flushSync();

    const chip = (label: string) =>
      [...document.querySelectorAll<HTMLButtonElement>(".active-filters button")].find(
        (button) => button.textContent?.trim() === label,
      );
    expect(chip("Status: Stale")).toBeDefined();
    chip("Status: Unclean")?.click();
    flushSync();

    expect(sessions.filters.termination).toBe("stale");
    expect(chip("Status: Unclean")).toBeUndefined();
    expect(chip("Status: Stale")).toBeDefined();
  });

  it("leaves no status filter after removing the chip for a link with spaces", () => {
    vi.spyOn(sessions, "load").mockResolvedValue();
    vi.spyOn(sessions, "loadMachines").mockResolvedValue();
    const search = new URLSearchParams("?termination=unclean,%20unclean");
    sessions.initFromParams(routeParamsFromSearch(search));

    component = mount(SessionActiveFilters, { target: document.body });
    flushSync();

    const remove = [...document.querySelectorAll<HTMLButtonElement>(".active-filters button")].find(
      (button) => button.textContent?.trim() === "Status: Unclean",
    );
    remove?.click();
    flushSync();

    expect(sessions.filters.termination).toBe("");
  });

  it("shows one chip for a status repeated in the link", () => {
    sessions.filters.termination = "unclean,unclean,stale";

    component = mount(SessionActiveFilters, { target: document.body });
    flushSync();

    const labels = [...document.querySelectorAll(".active-filters button")].map((button) =>
      button.textContent?.trim(),
    );
    expect(labels.filter((label) => label?.startsWith("Status:"))).toEqual([
      "Status: Unclean",
      "Status: Stale",
    ]);
  });
});
