// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { fireEvent, screen } from "@testing-library/svelte";
import ActiveFilters from "./ActiveFilters.svelte";
import SelectionChips from "./SelectionChips.svelte";
import { analytics } from "../../stores/analytics.svelte.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { MetadataService } from "../../api/generated/index.js";

let component: ReturnType<typeof mount> | undefined;
afterEach(() => {
  if (component) unmount(component);
  document.body.innerHTML = "";
  analytics.machine = "";
  analytics.hideUnknownProject = false;
  analytics.project = "";
  sessions.filters.project = "";
  analytics.minUserMessages = 0;
  sessions.filters.hideUnknownProject = false;
  analytics.selectedActivityRange = null;
  analytics.selectedWeekHours = new Set();
  sessions.filters.machine = "";
  vi.restoreAllMocks();
});

it("keeps both endpoints in a single-day activity range chip", async () => {
  analytics.selectedActivityRange = { from: "2026-11-03", to: "2026-11-03" };
  component = mount(SelectionChips, { target: document.body });
  await tick();
  expect(screen.getByRole("button", { name: "Nov 3, 2026 – Nov 3, 2026" })).toBeTruthy();
});

it("keeps an unresolved comma-containing machine as one removable chip", async () => {
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(analytics, "fetchAll").mockResolvedValue();
  analytics.machine = "Work, Linux";
  sessions.filters.machine = "Work, Linux";
  component = mount(ActiveFilters, { target: document.body });
  const chip = screen.getByRole("button", { name: "Work, Linux" });
  await fireEvent.click(chip);
  expect(analytics.machine).toBe("");
  expect(sessions.filters.machine).toBe("");
});

it("keeps separate machine chips and picker choices after removing one of three machines", async () => {
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(analytics, "fetchAll").mockResolvedValue();
  vi.spyOn(MetadataService, "getApiV1Machines").mockResolvedValue({
    machines: ["a", "b", "c"],
    machine_labels: {},
    machine_aliases: {},
    resolved_machines: ["a", "b", "c"],
  });
  analytics.machine = "a,b,c";
  sessions.filters.machine = "a,b,c";
  await sessions.loadMachines();
  component = mount(ActiveFilters, { target: document.body });

  await fireEvent.click(screen.getByRole("button", { name: "c" }));

  expect(analytics.machine).toBe("a,b");
  expect(sessions.filters.machine).toBe("a,b");
  expect(screen.getByRole("button", { name: "a" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "b" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "c" })).toBeNull();
});

it("shows hidden unknown sessions as a chip that Clear all resets", async () => {
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(analytics, "fetchAll").mockResolvedValue();
  analytics.hideUnknownProject = true;
  sessions.filters.hideUnknownProject = true;
  analytics.minUserMessages = 5;
  component = mount(ActiveFilters, { target: document.body });
  expect(screen.getByRole("button", { name: "Unknown hidden" })).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Clear all" }));

  expect(analytics.hideUnknownProject).toBe(false);
  expect(sessions.filters.hideUnknownProject).toBe(false);
  expect(screen.queryByRole("button", { name: "Unknown hidden" })).toBeNull();
});

it("removes the hidden unknown filter from its chip", async () => {
  vi.spyOn(sessions, "load").mockResolvedValue();
  analytics.hideUnknownProject = true;
  sessions.filters.hideUnknownProject = true;
  component = mount(ActiveFilters, { target: document.body });

  await fireEvent.click(screen.getByRole("button", { name: "Unknown hidden" }));

  expect(sessions.filters.hideUnknownProject).toBe(false);
});

it("omits the hidden unknown chip while the unknown project is selected", async () => {
  vi.spyOn(sessions, "load").mockResolvedValue();
  vi.spyOn(analytics, "fetchAll").mockResolvedValue();
  analytics.project = "unknown";
  analytics.hideUnknownProject = true;
  sessions.filters.hideUnknownProject = true;
  component = mount(ActiveFilters, { target: document.body });

  expect(screen.queryByRole("button", { name: "Unknown hidden" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Clear all" })).toBeNull();

  analytics.minUserMessages = 5;
  await tick();
  await fireEvent.click(screen.getByRole("button", { name: "Clear all" }));

  expect(analytics.hideUnknownProject).toBe(false);
  expect(sessions.filters.hideUnknownProject).toBe(false);
});

it("offers Clear all for one filter plus hours, and no bar for hours alone", async () => {
  analytics.selectedWeekHours = new Set([9]);
  component = mount(ActiveFilters, { target: document.body });
  await tick();
  expect(document.body.textContent?.trim()).toBe("");

  analytics.minUserMessages = 5;
  await tick();
  expect(screen.getByRole("button", { name: "Clear all" })).toBeTruthy();
});
