import { afterEach, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { router } from "../../stores/router.svelte.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { usage } from "../../stores/usage.svelte.js";
import UsagePage from "./UsagePage.svelte";

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  vi.restoreAllMocks();
  sessions.filters.project = "";
  usage.excludedProjects = "";
  usage.excludedProjectKeys = "";
  router.params = {};
});

it("keeps saved project exclusions on first entry with a saved header project", async () => {
  vi.spyOn(usage, "fetchAll").mockResolvedValue();
  vi.spyOn(sessions, "loadAgents").mockResolvedValue();
  sessions.filters.project = "alpha";
  usage.excludedProjects = "beta";
  router.route = "usage";
  router.params = {};

  component = mount(UsagePage, { target: document.body });
  await tick();
  await tick();

  expect(usage.excludedProjects).toBe("beta");
});

it("drops excluded project keys when history restores a different project", async () => {
  const requestedKeys: string[] = [];
  vi.spyOn(usage, "fetchAll").mockImplementation(async () => {
    requestedKeys.push(usage.excludedProjectKeys);
  });
  vi.spyOn(sessions, "loadAgents").mockResolvedValue();
  sessions.filters.project = "";
  router.route = "usage";
  router.params = {};
  component = mount(UsagePage, { target: document.body });
  await tick();
  await tick();

  usage.excludedProjectKeys = "project-key-beta";
  await tick();
  router.params = { project: "beta", exclude_project: "gamma" };
  await vi.waitFor(() => expect(sessions.filters.project).toBe("beta"));
  await tick();

  expect(requestedKeys.at(-1)).toBe("");
  expect(usage.excludedProjectKeys).toBe("");
  expect(usage.excludedProjects).toBe("gamma");
});
