// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { mount, tick, unmount } from "svelte";
// @ts-ignore
import WorktreeMappingRules from "./WorktreeMappingRules.svelte";
import { DataService, SettingsService } from "../../api/generated/index";

vi.mock("../../api/runtime.js", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/runtime.js")>();
  return {
    ...orig,
  };
});

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...orig,
    DataService: {
      getApiV1DataProjectRules: vi.fn(),
    },
    SettingsService: {
      postApiV1SettingsWorktreeMappings: vi.fn(),
      putApiV1SettingsWorktreeMappingsById: vi.fn(),
      deleteApiV1SettingsWorktreeMappingsById: vi.fn(),
      postApiV1SettingsWorktreeMappingsApply: vi.fn(),
    },
  };
});

const dataService = DataService as unknown as {
  getApiV1DataProjectRules: ReturnType<typeof vi.fn>;
};

const settingsService = SettingsService as unknown as {
  postApiV1SettingsWorktreeMappings: ReturnType<typeof vi.fn>;
  putApiV1SettingsWorktreeMappingsById: ReturnType<typeof vi.fn>;
  deleteApiV1SettingsWorktreeMappingsById: ReturnType<typeof vi.fn>;
  postApiV1SettingsWorktreeMappingsApply: ReturnType<typeof vi.fn>;
};

function response(machine: string, rules: unknown[] = []) {
  return {
    local_machine: "local-host",
    machine,
    machines: ["local-host", "remote-host"],
    rules,
  };
}

function rule(overrides: Record<string, unknown> = {}) {
  return {
    id: 1,
    machine: "remote-host",
    path_prefix: "/srv/worktrees/example",
    layout: "explicit",
    project: "canonical-project",
    original_project: "branch-label",
    enabled: true,
    created_at: "2026-07-04T00:00:00.000Z",
    updated_at: "2026-07-04T00:00:00.000Z",
    source_archive_id: "",
    governed_sessions: 5,
    ...overrides,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((resolvePromise, rejectPromise) => {
    resolve = resolvePromise;
    reject = rejectPromise;
  });
  return { promise, resolve, reject };
}

async function flush() {
  await tick();
  await new Promise((resolve) => setTimeout(resolve, 0));
  await tick();
}

describe("WorktreeMappingRules", () => {
  let component: Record<string, unknown> | null = null;
  let onMachineChange: ReturnType<typeof vi.fn<(machine: string) => void>>;
  let onSelectProject: ReturnType<typeof vi.fn<(label: string) => void>>;

  function mountRules(props: Record<string, unknown> = {}) {
    return mount(WorktreeMappingRules, {
      target: document.body,
      props: {
        onMachineChange,
        onSelectProject,
        ...props,
      },
    });
  }

  beforeEach(() => {
    vi.clearAllMocks();
    dataService.getApiV1DataProjectRules.mockReset();
    settingsService.postApiV1SettingsWorktreeMappings.mockReset();
    settingsService.putApiV1SettingsWorktreeMappingsById.mockReset();
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockReset();
    settingsService.postApiV1SettingsWorktreeMappingsApply.mockReset();
    onMachineChange = vi.fn<(machine: string) => void>();
    onSelectProject = vi.fn<(label: string) => void>();
  });

  afterEach(() => {
    if (component) unmount(component);
    component = null;
    document.body.innerHTML = "";
  });

  it("renders the rules as a table with the seven columns", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));

    component = mountRules();
    await flush();

    expect(document.querySelector("table")).not.toBeNull();
    const headers = screen.getAllByRole("columnheader").map((th) => th.textContent?.trim());
    expect(headers).toEqual([
      "Path prefix",
      "Target project",
      "Original label",
      "Enabled",
      "Updated",
      "Governed sessions",
      "Actions",
    ]);

    const row = document.querySelector("tbody tr");
    expect(row).not.toBeNull();
    expect(row?.textContent).toContain("/srv/worktrees/example");
    expect(row?.textContent).toContain("canonical-project");
    expect(row?.textContent).toContain("branch-label");
    expect(row?.textContent).toContain("On");
    const expectedDate = new Intl.DateTimeFormat("en", { dateStyle: "medium" }).format(
      new Date("2026-07-04T00:00:00.000Z"),
    );
    expect(row?.textContent).toContain(expectedDate);
    const governedCell = row?.querySelector("td:nth-child(6)");
    expect(governedCell?.textContent?.trim()).toBe("5");
  });

  it("still loads and renders the table read-only with mutations unavailable", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));

    component = mountRules({ readOnly: true });
    await flush();

    expect(dataService.getApiV1DataProjectRules.mock.lastCall?.[0]).toEqual({
      machine: undefined,
    });
    expect(document.querySelector("table")).not.toBeNull();
    expect(document.body.textContent).toContain("canonical-project");
    expect(document.body.textContent).toContain(
      "This store is read-only. Manage rules from the writable archive that ingests this machine's sessions.",
    );
    expect(screen.queryByRole("button", { name: "Edit" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add mapping" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Apply mappings" })).toBeNull();
    expect(settingsService.postApiV1SettingsWorktreeMappings).not.toHaveBeenCalled();
    expect(settingsService.putApiV1SettingsWorktreeMappingsById).not.toHaveBeenCalled();
    expect(settingsService.deleteApiV1SettingsWorktreeMappingsById).not.toHaveBeenCalled();
    expect(settingsService.postApiV1SettingsWorktreeMappingsApply).not.toHaveBeenCalled();
  });

  it("renders rows for two mirror rules sharing id 0, machine, and path_prefix but distinct source archives", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(
      response("remote-host", [
        rule({
          id: 0,
          source_archive_id: "archive-a",
          project: "project-from-a",
        }),
        rule({
          id: 0,
          source_archive_id: "archive-b",
          project: "project-from-b",
        }),
      ]),
    );

    component = mountRules({ readOnly: true });
    await flush();

    const rows = document.querySelectorAll("tbody tr");
    expect(rows.length).toBe(2);
    expect(document.body.textContent).toContain("project-from-a");
    expect(document.body.textContent).toContain("project-from-b");
  });

  it("delegates machine selection to onMachineChange without a local reload", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValueOnce(
      response("local-host", [rule({ machine: "local-host" })]),
    );

    component = mountRules();
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    expect(onMachineChange).toHaveBeenCalledWith("remote-host");
    // The host remounts the component keyed on the machine; a local fetch
    // here would duplicate the remount's load.
    expect(dataService.getApiV1DataProjectRules).toHaveBeenCalledTimes(1);
  });

  it("reloads rules locally for the selected machine when standalone", async () => {
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host", [rule({ machine: "local-host" })]))
      .mockResolvedValueOnce(response("remote-host", [rule({ project: "remote-project" })]));

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    expect(dataService.getApiV1DataProjectRules.mock.calls[1]?.[0]).toEqual({
      machine: "remote-host",
    });
    expect(document.body.textContent).toContain("remote-project");
  });

  it("cross-links target projects and shows the derived label for empty projects", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(
      response("remote-host", [
        rule({ project: "zeta-project", governed_sessions: 10 }),
        rule({
          id: 2,
          path_prefix: "/srv/parent",
          layout: "repo_dot_worktrees",
          project: "",
          original_project: "",
          governed_sessions: 2,
          updated_at: "2026-07-05T00:00:00Z",
        }),
      ]),
    );

    component = mountRules();
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "zeta-project" }));
    expect(onSelectProject).toHaveBeenCalledWith("zeta-project");

    await fireEvent.click(screen.getByRole("button", { name: "Target project" }));
    const rows = document.querySelectorAll("tbody tr");
    expect(rows.length).toBe(2);
    const derivedCell = rows[0]?.querySelector("td:nth-child(2)");
    expect(derivedCell?.textContent).toContain("repo.worktrees/branch");
    expect(derivedCell?.querySelector("button")).toBeNull();
    expect(rows[1]?.querySelector("td:nth-child(2)")?.textContent).toBe("zeta-project");
    const order = () =>
      Array.from(document.querySelectorAll("tbody td:first-child"), (cell) => cell.textContent);
    await fireEvent.click(screen.getByRole("button", { name: "Governed sessions" }));
    expect(order()).toEqual(["/srv/worktrees/example", "/srv/parent"]);
    await fireEvent.click(screen.getByRole("button", { name: "Updated" }));
    expect(order()).toEqual(["/srv/parent", "/srv/worktrees/example"]);
  });

  it("requests the server default machine and falls back to local_machine", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("", []));

    component = mountRules();
    await flush();

    expect(dataService.getApiV1DataProjectRules.mock.lastCall?.[0]).toEqual({
      machine: undefined,
    });
    const typeahead = screen.getByRole("button", { name: /^Select machine:/ });
    expect(typeahead.textContent).toContain("local-host");
    expect(screen.getByRole<HTMLButtonElement>("button", { name: "Apply mappings" }).disabled).toBe(
      true,
    );
  });

  it("preselects the machine named by the machine prop", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));

    component = mountRules({ machine: "remote-host" });
    await flush();

    expect(dataService.getApiV1DataProjectRules.mock.lastCall?.[0]).toEqual({
      machine: "remote-host",
    });
    expect(document.body.textContent).toContain("canonical-project");
  });

  it("ignores a stale machine response after the selection changes", async () => {
    let resolveRemote!: (value: unknown) => void;
    let resolveLocal!: (value: unknown) => void;
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(
        response("local-host", [rule({ machine: "local-host", project: "local-project" })]),
      )
      .mockReturnValueOnce(new Promise((resolve) => (resolveRemote = resolve)))
      .mockReturnValueOnce(new Promise((resolve) => (resolveLocal = resolve)));

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "Edit" }));
    expect(screen.getByRole("button", { name: "Save mapping" })).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    expect(screen.getByRole("button", { name: "Add mapping" })).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "local-host" }));

    expect(dataService.getApiV1DataProjectRules.mock.calls[1]?.[0]).toEqual({
      machine: "remote-host",
    });
    expect(dataService.getApiV1DataProjectRules.mock.calls[2]?.[0]).toEqual({
      machine: "local-host",
    });

    resolveLocal(response("local-host", [rule({ machine: "local-host", project: "new-local" })]));
    await flush();
    resolveRemote(response("remote-host", [rule({ project: "stale-remote" })]));
    await flush();

    expect(document.body.textContent).toContain("new-local");
    expect(document.body.textContent).not.toContain("stale-remote");
  });

  it("creates and applies mappings for the selected machine", async () => {
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("remote-host"))
      .mockResolvedValue(response("remote-host", [rule()]));
    settingsService.postApiV1SettingsWorktreeMappings.mockResolvedValue({
      id: 1,
      machine: "remote-host",
      path_prefix: "/tmp/service",
      layout: "repo_dot_worktrees",
      project: "",
      enabled: true,
      created_at: "2026-07-04T00:00:00.000Z",
      updated_at: "2026-07-04T00:00:00.000Z",
    });
    settingsService.putApiV1SettingsWorktreeMappingsById.mockResolvedValue({
      id: 1,
      machine: "test",
      path_prefix: "/tmp/service",
      layout: "explicit",
      project: "service",
      enabled: true,
      created_at: "2026-07-04T00:00:00.000Z",
      updated_at: "2026-07-04T00:00:00.000Z",
    });

    settingsService.postApiV1SettingsWorktreeMappingsApply.mockResolvedValue({
      machine: "remote-host",
      updated_sessions: 2,
      matched_sessions: 3,
    });

    component = mountRules({ readOnly: false });

    await flush();

    const layoutRadio = screen.getByRole("radio", { name: /repo\.worktrees/ });
    expect(layoutRadio.getAttribute("aria-checked")).toBe("false");
    layoutRadio.click();
    await new Promise((resolve) => setTimeout(resolve, 0));

    const pathPrefixInput = screen.getByRole("textbox", { name: "Parent directory" });
    const projectInput = screen.getByRole("textbox", { name: "Project" }) as HTMLInputElement;
    expect(projectInput.disabled).toBe(true);
    await fireEvent.input(pathPrefixInput, { target: { value: "/tmp/service" } });

    await fireEvent.click(screen.getByRole("button", { name: "Add mapping" }));
    await flush();

    expect(settingsService.postApiV1SettingsWorktreeMappings).toHaveBeenCalledWith({
      path_prefix: "/tmp/service",
      layout: "repo_dot_worktrees",
      project: "",
      pattern: "",
      enabled: true,
      machine: "remote-host",
    });

    await fireEvent.click(screen.getByRole("button", { name: "Apply mappings" }));
    expect(settingsService.postApiV1SettingsWorktreeMappingsApply).toHaveBeenCalledWith({
      machine: "remote-host",
    });
  });

  it("applies config.toml rules for a machine without stored rules", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(
      response("local-host", [
        rule({
          id: 0,
          machine: "local-host",
          path_prefix: "/code",
          layout: "pattern",
          project: "",
          pattern: "{repo}.*",
          original_project: "",
          from_config: true,
        }),
      ]),
    );
    settingsService.postApiV1SettingsWorktreeMappingsApply.mockResolvedValue({
      machine: "local-host",
      updated_sessions: 1,
      matched_sessions: 1,
    });

    component = mountRules({ machine: "local-host" });
    await flush();

    const apply = screen.getByRole<HTMLButtonElement>("button", { name: "Apply mappings" });
    expect(apply.disabled).toBe(false);
    await fireEvent.click(apply);

    expect(settingsService.postApiV1SettingsWorktreeMappingsApply).toHaveBeenCalledWith({
      machine: "local-host",
    });
  });

  it("keeps Apply disabled when no enabled rule is listed", async () => {
    for (const rules of [[], [rule({ enabled: false })]]) {
      dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", rules));
      component = mountRules();
      await flush();

      expect(
        screen.getByRole<HTMLButtonElement>("button", { name: "Apply mappings" }).disabled,
      ).toBe(true);
      unmount(component);
      component = null;
    }
  });

  it("does not offer Apply on a read-only store with no stored mappings", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host"));

    component = mountRules({ readOnly: true });
    await flush();

    expect(screen.queryByRole("button", { name: "Apply mappings" })).toBeNull();
  });

  it("keeps Apply disabled when rules fail to load for the selected machine", async () => {
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host", [rule({ machine: "local-host" })]))
      .mockRejectedValueOnce(new Error("rules load failed"));

    component = mountRules({ onMachineChange: undefined });
    await flush();
    expect(screen.getByRole<HTMLButtonElement>("button", { name: "Apply mappings" }).disabled).toBe(
      false,
    );

    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    expect(screen.getByText("rules load failed")).toBeTruthy();
    expect(screen.getByRole<HTMLButtonElement>("button", { name: "Apply mappings" }).disabled).toBe(
      true,
    );
    expect(settingsService.postApiV1SettingsWorktreeMappingsApply).not.toHaveBeenCalled();
  });

  it("saves a pattern rule without the previous explicit project", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host"));
    settingsService.postApiV1SettingsWorktreeMappings.mockResolvedValue({});
    component = mountRules();
    await flush();

    await fireEvent.input(screen.getByRole("textbox", { name: "Project" }), {
      target: { value: "unused-project" },
    });
    await fireEvent.click(screen.getByRole("radio", { name: "Pattern" }));
    await fireEvent.input(screen.getByRole("textbox", { name: "Parent directory" }), {
      target: { value: "/code" },
    });
    const add = screen.getByRole<HTMLButtonElement>("button", { name: "Add mapping" });
    expect(add.disabled).toBe(true);
    await fireEvent.input(screen.getByRole("textbox", { name: "Pattern" }), {
      target: { value: "{repo}.*" },
    });
    await fireEvent.click(add);

    expect(settingsService.postApiV1SettingsWorktreeMappings).toHaveBeenCalledWith({
      machine: "remote-host",
      path_prefix: "/code",
      layout: "pattern",
      project: "",
      pattern: "{repo}.*",
      enabled: true,
    });
  });

  it("lists config.toml rules beside stored rules without edit or delete actions", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(
      response("remote-host", [
        rule({ id: 7, path_prefix: "/code", project: "stored-project" }),
        rule({
          id: 0,
          path_prefix: "/code",
          layout: "pattern",
          project: "",
          pattern: "{repo}.*",
          original_project: "",
          from_config: true,
          governed_sessions: 0,
        }),
      ]),
    );

    component = mountRules();
    await flush();

    const rows = Array.from(document.querySelectorAll("tbody tr"));
    expect(rows).toHaveLength(2);
    const configRow = rows.find((row) => row.textContent?.includes("config.toml"));
    expect(configRow?.textContent).toContain("{repo}.*");
    expect(configRow?.querySelector("button")).toBeNull();
    expect(screen.getAllByRole("button", { name: "Edit" })).toHaveLength(1);
    expect(screen.getAllByRole("button", { name: "Delete" })).toHaveLength(1);
  });

  it("does not let a completed save overwrite the newly selected machine", async () => {
    const save = deferred<unknown>();
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host"))
      .mockResolvedValueOnce(response("remote-host", [rule({ project: "remote-project" })]));
    settingsService.postApiV1SettingsWorktreeMappings.mockReturnValue(save.promise);

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.input(screen.getByRole("textbox", { name: "Path prefix" }), {
      target: { value: "/worktrees/local" },
    });
    await fireEvent.input(screen.getByRole("textbox", { name: "Project" }), {
      target: { value: "local-project" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Add mapping" }));

    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();
    await fireEvent.input(screen.getByRole("textbox", { name: "Path prefix" }), {
      target: { value: "/worktrees/remote" },
    });
    await fireEvent.input(screen.getByRole("textbox", { name: "Project" }), {
      target: { value: "remote-draft" },
    });

    save.resolve(rule({ machine: "local-host", project: "local-project" }));
    await flush();

    expect(dataService.getApiV1DataProjectRules).toHaveBeenCalledTimes(2);
    expect(document.body.textContent).toContain("remote-project");
    expect((screen.getByRole("textbox", { name: "Path prefix" }) as HTMLInputElement).value).toBe(
      "/worktrees/remote",
    );
    expect((screen.getByRole("textbox", { name: "Project" }) as HTMLInputElement).value).toBe(
      "remote-draft",
    );
    expect(document.body.textContent).not.toContain("local-project");
  });

  it("shows an apply failure beside Apply, above the list and the form", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    settingsService.postApiV1SettingsWorktreeMappingsApply.mockRejectedValue(
      new Error("apply failed"),
    );
    component = mountRules();
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "Apply mappings" }));
    await flush();

    const message = screen.getByText("apply failed");
    const table = document.querySelector("table")!;
    const form = screen.getByRole("region", { name: "New mapping" });
    expect(message.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(message.compareDocumentPosition(form) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getAllByText("apply failed")).toHaveLength(1);
  });

  it("does not show a stale apply error after the selected machine changes", async () => {
    const apply = deferred<unknown>();
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host", [rule({ machine: "local-host" })]))
      .mockResolvedValueOnce(response("remote-host", [rule({ project: "remote-project" })]));
    settingsService.postApiV1SettingsWorktreeMappingsApply.mockReturnValue(apply.promise);

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "Apply mappings" }));
    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    apply.reject(new Error("local apply failed"));
    await flush();

    expect(document.body.textContent).toContain("remote-project");
    expect(document.body.textContent).not.toContain("local apply failed");
    expect(
      (screen.getByRole("button", { name: "Apply mappings" }) as HTMLButtonElement).disabled,
    ).toBe(false);
  });

  it("does not show a stale apply result after the selected machine changes", async () => {
    const apply = deferred<unknown>();
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host", [rule({ machine: "local-host" })]))
      .mockResolvedValueOnce(response("remote-host", [rule({ project: "remote-project" })]));
    settingsService.postApiV1SettingsWorktreeMappingsApply.mockReturnValue(apply.promise);

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "Apply mappings" }));
    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    apply.resolve({ machine: "local-host", updated_sessions: 91, matched_sessions: 92 });
    await flush();

    expect(document.body.textContent).toContain("remote-project");
    expect(document.body.textContent).not.toContain("91 updated, 92 matched");
  });

  it("does not show a stale save error after the selected machine changes", async () => {
    const save = deferred<unknown>();
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host"))
      .mockResolvedValueOnce(response("remote-host", [rule({ project: "remote-project" })]));
    settingsService.postApiV1SettingsWorktreeMappings.mockReturnValue(save.promise);

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.input(screen.getByRole("textbox", { name: "Path prefix" }), {
      target: { value: "/worktrees/local" },
    });
    await fireEvent.input(screen.getByRole("textbox", { name: "Project" }), {
      target: { value: "local-project" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Add mapping" }));
    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    save.reject(new Error("local save failed"));
    await flush();

    expect(document.body.textContent).toContain("remote-project");
    expect(document.body.textContent).not.toContain("local save failed");
  });

  it("does not let a completed delete refresh the newly selected machine", async () => {
    const deletion = deferred<unknown>();
    dataService.getApiV1DataProjectRules
      .mockResolvedValueOnce(response("local-host", [rule({ machine: "local-host" })]))
      .mockResolvedValueOnce(response("remote-host", [rule({ project: "remote-project" })]));
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockReturnValue(deletion.promise);

    component = mountRules({ onMachineChange: undefined });
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await fireEvent.click(screen.getByRole("button", { name: "Delete mapping" }));
    await fireEvent.click(screen.getByRole("button", { name: /^Select machine:/ }));
    await fireEvent.mouseDown(screen.getByRole("option", { name: "remote-host" }));
    await flush();

    deletion.resolve(undefined);
    await flush();

    expect(dataService.getApiV1DataProjectRules).toHaveBeenCalledTimes(2);
    expect(document.body.textContent).toContain("remote-project");
  });

  it("notifies onMutated after a successful save and apply, but not on a failed save", async () => {
    const onMutated = vi.fn();
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    settingsService.postApiV1SettingsWorktreeMappings
      .mockRejectedValueOnce(new Error("save failed"))
      .mockResolvedValueOnce(rule({ id: 2, path_prefix: "/srv/new" }));
    settingsService.postApiV1SettingsWorktreeMappingsApply.mockResolvedValue({
      machine: "remote-host",
      updated_sessions: 2,
      matched_sessions: 3,
    });

    component = mountRules({ onMutated });
    await flush();

    await fireEvent.input(screen.getByRole("textbox", { name: "Path prefix" }), {
      target: { value: "/srv/new" },
    });
    await fireEvent.input(screen.getByRole("textbox", { name: "Project" }), {
      target: { value: "new-project" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Add mapping" }));
    await flush();

    expect(document.body.textContent).toContain("save failed");
    expect(onMutated).not.toHaveBeenCalled();

    await fireEvent.click(screen.getByRole("button", { name: "Add mapping" }));
    await flush();

    expect(onMutated).toHaveBeenCalledTimes(1);

    await fireEvent.click(screen.getByRole("button", { name: "Apply mappings" }));
    await flush();

    expect(onMutated).toHaveBeenCalledTimes(2);
  });

  it("shows remembered original labels and confirms delete", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockResolvedValue(undefined);
    component = mountRules();
    await flush();

    expect(document.body.textContent).toContain("branch-label");
    await fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    expect(settingsService.deleteApiV1SettingsWorktreeMappingsById).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog").textContent).toContain("saved project identity");
    expect(screen.getByRole("dialog").textContent).toContain("With no recovery evidence");

    await fireEvent.click(screen.getByRole("button", { name: "Delete mapping" }));
    expect(settingsService.deleteApiV1SettingsWorktreeMappingsById).toHaveBeenCalledWith({
      id: "1",
    });
  });

  it("confirms an enabled-to-disabled save before updating", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    settingsService.putApiV1SettingsWorktreeMappingsById.mockResolvedValue(
      rule({ enabled: false }),
    );
    component = mountRules();
    await flush();

    await fireEvent.click(screen.getByRole("button", { name: "Edit" }));
    await fireEvent.click(screen.getByRole("switch", { name: "Enabled" }));
    await fireEvent.click(screen.getByRole("button", { name: "Save mapping" }));

    expect(settingsService.putApiV1SettingsWorktreeMappingsById).not.toHaveBeenCalled();
    expect(screen.getByRole("dialog", { name: "Disable mapping?" })).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Disable mapping" }));
    expect(settingsService.putApiV1SettingsWorktreeMappingsById).toHaveBeenCalledWith(
      { id: "1" },
      {
        enabled: false,
        layout: "explicit",
        machine: "remote-host",
        path_prefix: "/srv/worktrees/example",
        project: "canonical-project",
        pattern: "",
      },
    );
  });

  function retryButton() {
    return screen.queryByRole("button", { name: "Retry" });
  }

  it("recovers a failed first load on Retry", async () => {
    dataService.getApiV1DataProjectRules.mockRejectedValueOnce(new Error("rules down"));
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    component = mountRules();
    await flush();
    expect(screen.getByText("rules down")).toBeTruthy();

    await fireEvent.click(retryButton()!);
    await flush();
    expect(screen.queryByText("rules down")).toBeNull();
    expect(screen.getByText("/srv/worktrees/example")).toBeTruthy();
  });

  it("keeps the old rules after a failed reload and retries the same machine", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValueOnce(response("remote-host", [rule()]));
    dataService.getApiV1DataProjectRules.mockRejectedValueOnce(new Error("reload down"));
    const retry = deferred<ReturnType<typeof response>>();
    dataService.getApiV1DataProjectRules.mockReturnValue(retry.promise);
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockResolvedValue(undefined);
    component = mountRules();
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await fireEvent.click(screen.getByRole("button", { name: "Delete mapping" }));
    await flush();

    const apply = () => screen.getByRole<HTMLButtonElement>("button", { name: "Apply mappings" });
    expect(screen.getByText("reload down")).toBeTruthy();
    expect(screen.getByText("/srv/worktrees/example")).toBeTruthy();
    expect(apply().disabled).toBe(true);

    await fireEvent.click(retryButton()!);
    await flush();
    expect(dataService.getApiV1DataProjectRules.mock.lastCall?.[0]).toEqual({
      machine: "remote-host",
    });
    expect(screen.getByText("/srv/worktrees/example")).toBeTruthy();
    expect(screen.queryByText("Loading mappings...")).toBeNull();

    retry.resolve(response("remote-host", [rule()]));
    await flush();
    expect(screen.queryByText("reload down")).toBeNull();
    expect(apply().disabled).toBe(false);
  });

  it("disables Edit and Delete while the rules reload", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValueOnce(response("remote-host", [rule()]));
    dataService.getApiV1DataProjectRules.mockReturnValue(new Promise(() => {}));
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockResolvedValue(undefined);
    component = mountRules();
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await fireEvent.click(screen.getByRole("button", { name: "Delete mapping" }));
    await flush();

    for (const name of ["Edit", "Delete"]) {
      expect(screen.getByRole<HTMLButtonElement>("button", { name }).disabled).toBe(true);
    }
  });

  it("keeps a save error when the load Retry succeeds", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValueOnce(response("remote-host", [rule()]));
    dataService.getApiV1DataProjectRules.mockRejectedValueOnce(new Error("reload down"));
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockResolvedValue(undefined);
    settingsService.postApiV1SettingsWorktreeMappings.mockRejectedValue(
      new Error("worktree mapping already exists"),
    );
    component = mountRules();
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await fireEvent.click(screen.getByRole("button", { name: "Delete mapping" }));
    await flush();
    expect(screen.getByText("reload down")).toBeTruthy();

    await fireEvent.input(screen.getByRole("textbox", { name: "Path prefix" }), {
      target: { value: "/srv/worktrees/example" },
    });
    await fireEvent.input(screen.getByRole("textbox", { name: "Project" }), {
      target: { value: "example" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Add mapping" }));
    await flush();
    expect(screen.getByText("worktree mapping already exists")).toBeTruthy();

    await fireEvent.click(retryButton()!);
    await flush();
    expect(screen.queryByText("reload down")).toBeNull();
    expect(screen.getByText("worktree mapping already exists")).toBeTruthy();
  });

  it("offers no Retry for a failed delete", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValue(response("remote-host", [rule()]));
    settingsService.deleteApiV1SettingsWorktreeMappingsById.mockRejectedValue(
      new Error("delete refused"),
    );
    component = mountRules();
    await flush();
    await fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await fireEvent.click(screen.getByRole("button", { name: "Delete mapping" }));
    await flush();
    expect(screen.getByText("delete refused")).toBeTruthy();
    expect(retryButton()).toBeNull();
  });

  it("keeps a first-load error and Retry during a background refresh", async () => {
    dataService.getApiV1DataProjectRules.mockRejectedValueOnce(new Error("rules down"));
    dataService.getApiV1DataProjectRules.mockReturnValue(new Promise(() => {}));
    const view = render(WorktreeMappingRules, { props: { refreshVersion: 0 } });
    await flush();

    await view.rerender({ refreshVersion: 1 });
    await flush();
    expect(screen.getByText("rules down")).toBeTruthy();
    expect(retryButton()).not.toBeNull();
    view.unmount();
  });

  it("keeps a refresh error and Retry until a load succeeds", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValueOnce(response("remote-host"));
    dataService.getApiV1DataProjectRules.mockRejectedValueOnce(new Error("reload down"));
    dataService.getApiV1DataProjectRules.mockReturnValue(new Promise(() => {}));
    const view = render(WorktreeMappingRules, { props: { refreshVersion: 0 } });
    await flush();
    await view.rerender({ refreshVersion: 1 });
    await flush();

    await view.rerender({ refreshVersion: 2 });
    await flush();
    expect(screen.getByText("reload down")).toBeTruthy();
    expect(retryButton()).not.toBeNull();
    expect(screen.queryByText("Loading mappings...")).toBeNull();
    view.unmount();
  });

  it("drops one machine's load error when another machine is selected", async () => {
    dataService.getApiV1DataProjectRules.mockResolvedValueOnce(response("remote-host"));
    dataService.getApiV1DataProjectRules.mockRejectedValueOnce(new Error("reload down"));
    dataService.getApiV1DataProjectRules.mockReturnValue(new Promise(() => {}));
    const view = render(WorktreeMappingRules, { props: { refreshVersion: 0 } });
    await flush();
    await view.rerender({ refreshVersion: 1 });
    await flush();
    expect(screen.getByText("reload down")).toBeTruthy();

    await fireEvent.click(screen.getByTitle("Select machine"));
    await fireEvent.mouseDown(screen.getByRole("option", { name: /local-host/ }));
    await flush();
    expect(dataService.getApiV1DataProjectRules.mock.lastCall?.[0]).toEqual({
      machine: "local-host",
    });
    expect(screen.queryByText("reload down")).toBeNull();
    view.unmount();
  });
});
