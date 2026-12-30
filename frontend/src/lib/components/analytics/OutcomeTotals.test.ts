// @vitest-environment jsdom
import { composingKeydowns } from "../../test/ime.js";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render as renderComponent, screen } from "@testing-library/svelte";
import { mount, tick } from "svelte";
import OutcomeTotals from "./OutcomeTotals.svelte";
import {
  ConfigService,
  SettingsService,
  type DbStatsOutcomeStats,
} from "../../api/generated/index.js";
import { settings } from "../../stores/settings.svelte.js";

// The API has always been able to return git and GitHub outcomes, and no page
// ever asked for them, so commits and pull requests existed on the command
// line only. These tests pin what the page shows once it does ask.

async function render(props: {
  stats: DbStatsOutcomeStats | null;
  loading?: boolean;
  unavailable?: boolean;
  githubConfigured?: boolean;
  error?: string | null;
  includePullRequests?: boolean;
  onIncludePullRequests?: () => void;
}): Promise<HTMLElement> {
  const target = document.createElement("div");
  document.body.appendChild(target);
  mount(OutcomeTotals, {
    target,
    props: {
      loading: false,
      error: null,
      includePullRequests: false,
      githubConfigured: true,
      backendAvailable: true,
      onIncludePullRequests: () => {},
      onRetry: () => {},
      ...props,
    },
  });
  await tick();
  return target;
}

function metric(target: HTMLElement, label: string): string {
  const card = [...target.querySelectorAll(".outcome-card")].find(
    (element) => element.querySelector(".outcome-label")?.textContent?.trim() === label,
  );
  return card?.querySelector(".outcome-value")?.textContent?.trim() ?? "";
}

describe("OutcomeTotals", () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    settings.githubConfigured = false;
    document.body.innerHTML = "";
  });

  const setupProps = {
    stats: null,
    loading: false,
    error: null,
    includePullRequests: false,
    githubConfigured: false,
    backendAvailable: true,
    onRetry: () => {},
  };

  async function submitToken(): Promise<HTMLInputElement> {
    await fireEvent.click(screen.getByRole("button", { name: "Add GitHub token" }));
    const input = screen.getByLabelText<HTMLInputElement>("Add GitHub token");
    await fireEvent.input(input, { target: { value: "ghp_example" } });
    await fireEvent.click(screen.getByRole("button", { name: "Save token" }));
    return input;
  }

  it("shows the commit totals the API returns", async () => {
    const target = await render({
      stats: {
        repos_active: 12,
        commits: 1254,
        loc_added: 54321,
        loc_removed: 1823,
        files_changed: 127,
      },
    });
    expect(metric(target, "Repositories")).toBe("12");
    expect(metric(target, "Commits")).toBe("1.3K");
    expect(metric(target, "Lines added")).toBe("54.3K");
    expect(metric(target, "Lines removed")).toBe("1.8K");
    expect(metric(target, "Files changed")).toBe("127");
  });

  it("shows pull-request totals only once they were requested", async () => {
    const withoutPRs = await render({
      stats: { repos_active: 1, commits: 2, loc_added: 3, loc_removed: 4, files_changed: 5 },
    });
    expect(metric(withoutPRs, "Pull requests opened")).toBe("");
    expect(withoutPRs.querySelector(".outcome-load-prs")).not.toBeNull();

    document.body.innerHTML = "";
    const withPRs = await render({
      includePullRequests: true,
      stats: {
        repos_active: 1,
        commits: 2,
        loc_added: 3,
        loc_removed: 4,
        files_changed: 5,
        prs_opened: 25,
        prs_merged: 21,
      },
    });
    expect(metric(withPRs, "Pull requests opened")).toBe("25");
    expect(metric(withPRs, "Pull requests merged")).toBe("21");
    expect(withPRs.querySelector(".outcome-load-prs")).toBeNull();
  });

  it("names the repositories a lookup could not read", async () => {
    const target = await render({
      stats: {
        repos_active: 2,
        commits: 84,
        loc_added: 0,
        loc_removed: 0,
        files_changed: 0,
        skipped: [
          { repo: "/repos/first", op: "pr", reason: "no git remotes found" },
          { repo: "/repos/second", op: "log", reason: "signal: killed" },
        ],
      },
    });
    const partial = target.querySelector(".outcome-partial");
    expect(partial).not.toBeNull();
    expect(partial?.textContent).toContain("/repos/first");
    expect(partial?.textContent).toContain("no git remotes found");
    expect(partial?.textContent).toContain("/repos/second");
    expect(partial?.textContent).toContain("signal: killed");
  });

  it("stays silent about partial totals when nothing was skipped", async () => {
    const target = await render({
      stats: { repos_active: 2, commits: 84, loc_added: 0, loc_removed: 0, files_changed: 0 },
    });
    expect(target.querySelector(".outcome-partial")).toBeNull();
  });

  it("reports an error instead of showing zeros", async () => {
    const target = await render({ stats: null, error: "daemon unreachable" });
    expect(target.textContent).toContain("daemon unreachable");
    expect(metric(target, "Commits")).toBe("");
  });

  it("says the window has no git activity rather than showing zeros", async () => {
    const target = await render({ stats: null });
    expect(target.querySelector(".outcome-empty")).not.toBeNull();
    expect(metric(target, "Commits")).toBe("");
  });

  it.each([true, false])(
    "explains unsupported filters without totals, a lookup, or a token form (githubConfigured: %s)",
    async (githubConfigured) => {
      const target = await render({
        githubConfigured,
        unavailable: true,
        stats: { repos_active: 1, commits: 7, loc_added: 0, loc_removed: 0, files_changed: 1 },
      });
      expect(target.textContent).toContain(
        "Clear branch, machine, model, termination, minimum-message, recent-activity, and time-of-day filters",
      );
      expect(target.textContent).not.toContain("Add a GitHub token to load pull-request totals.");
      expect(metric(target, "Commits")).toBe("");
      expect(target.querySelector(".outcome-load-prs")).toBeNull();
      expect(target.querySelector(".outcome-add-token")).toBeNull();
    },
  );

  it("explains how to enable PR totals while keeping Git totals visible", async () => {
    const target = await render({
      githubConfigured: false,
      stats: { repos_active: 1, commits: 7, loc_added: 0, loc_removed: 0, files_changed: 1 },
    });
    expect(target.textContent).toContain("Add a GitHub token to load pull-request totals.");
    expect(target.querySelector(".outcome-load-prs")).toBeNull();
    expect(metric(target, "Commits")).toBe("7");
  });

  it("waits for the word before saving a typed GitHub token", async () => {
    const post = vi.spyOn(ConfigService, "postApiV1ConfigGithub").mockResolvedValue({} as never);
    renderComponent(OutcomeTotals, {
      props: { ...setupProps, onIncludePullRequests: vi.fn() },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Add GitHub token" }));
    const input = screen.getByLabelText<HTMLInputElement>("Add GitHub token");
    await fireEvent.input(input, { target: { value: "ghp_example" } });

    for (const event of composingKeydowns("Enter")) await fireEvent(input, event);
    expect(post).not.toHaveBeenCalled();
  });

  it("keeps a rejected token and its error across a filter change", async () => {
    vi.spyOn(ConfigService, "postApiV1ConfigGithub").mockRejectedValue(new Error("bad token"));
    const onIncludePullRequests = vi.fn();
    const props = { ...setupProps, onIncludePullRequests };
    const { rerender } = renderComponent(OutcomeTotals, { props });
    const input = await submitToken();
    await vi.waitFor(() => expect(screen.queryByText("bad token")).not.toBeNull());

    await rerender({ ...props, unavailable: true });
    await rerender({ ...props, unavailable: false });

    expect(input.isConnected).toBe(true);
    expect(input.value).toBe("ghp_example");
    expect(screen.queryByText("bad token")).not.toBeNull();
    expect(screen.queryByText("GitHub token saved.")).toBeNull();
    expect(onIncludePullRequests).not.toHaveBeenCalled();
  });

  it.each(["Save button", "Enter"])(
    "replaces the form with a focused saved line after saving with the %s",
    async (via) => {
      const post = vi.spyOn(ConfigService, "postApiV1ConfigGithub").mockResolvedValue({} as never);
      const onIncludePullRequests = vi.fn();
      const props = { ...setupProps, onIncludePullRequests };
      const { rerender } = renderComponent(OutcomeTotals, { props });
      await fireEvent.click(screen.getByRole("button", { name: "Add GitHub token" }));
      const input = screen.getByLabelText<HTMLInputElement>("Add GitHub token");
      expect(document.activeElement).toBe(input);
      await fireEvent.input(input, { target: { value: "ghp_example" } });
      if (via === "Enter") {
        await fireEvent.keyDown(input, { key: "Enter" });
      } else {
        const save = screen.getByRole("button", { name: "Save token" });
        save.focus();
        await fireEvent.click(save);
      }
      await vi.waitFor(() => expect(onIncludePullRequests).toHaveBeenCalledTimes(1));
      await rerender({ ...props, githubConfigured: true, includePullRequests: true });

      expect(post).toHaveBeenCalledTimes(1);
      expect(post).toHaveBeenCalledWith({ token: "ghp_example" });
      expect(input.isConnected).toBe(false);
      expect(screen.queryByRole("button", { name: "Save token" })).toBeNull();
      const saved = screen.getByRole("status");
      expect(saved.textContent?.trim()).toBe("GitHub token saved.");
      expect(document.activeElement).toBe(saved);
    },
  );

  it("does not claim a token was saved when a settings read finds one", async () => {
    const post = vi.spyOn(ConfigService, "postApiV1ConfigGithub");
    const props = { ...setupProps, onIncludePullRequests: vi.fn() };
    const { rerender } = renderComponent(OutcomeTotals, { props });
    await fireEvent.click(screen.getByRole("button", { name: "Add GitHub token" }));
    const input = screen.getByLabelText<HTMLInputElement>("Add GitHub token");
    await fireEvent.input(input, { target: { value: "ghp_example" } });
    await rerender({ ...props, githubConfigured: true });

    expect(post).not.toHaveBeenCalled();
    expect(input.isConnected).toBe(true);
    expect(input.value).toBe("ghp_example");
    expect(screen.queryByText("GitHub token saved.")).toBeNull();
  });

  it("ignores a settings read that started before the token was saved", async () => {
    vi.spyOn(ConfigService, "postApiV1ConfigGithub").mockResolvedValue({} as never);
    const answers: ((configured: boolean) => void)[] = [];
    vi.spyOn(SettingsService, "getApiV1Settings").mockImplementation(
      () =>
        new Promise((resolve) => {
          answers.push((configured) =>
            resolve({ github_configured: configured, chart_palette: "agentsview" } as never),
          );
        }),
    );
    renderComponent(OutcomeTotals, { props: { ...setupProps, onIncludePullRequests: vi.fn() } });
    const stale = settings.load();

    await submitToken();
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    answers[0]!(false);
    await stale;

    expect(settings.githubConfigured).toBe(true);
    answers[1]!(true);
    await vi.waitFor(() => expect(settings.loading).toBe(false));
  });

  it.each(["filtered", "unmounted"])("starts no lookup when the save finishes %s", async (when) => {
    let finishSave!: () => void;
    vi.spyOn(ConfigService, "postApiV1ConfigGithub").mockImplementation(
      () =>
        new Promise((resolve) => {
          finishSave = () => resolve({} as never);
        }),
    );
    const onIncludePullRequests = vi.fn();
    const props = { ...setupProps, onIncludePullRequests };
    const { rerender, unmount } = renderComponent(OutcomeTotals, { props });
    await submitToken();

    if (when === "filtered") await rerender({ ...props, unavailable: true });
    else unmount();
    finishSave();

    await vi.waitFor(() => expect(settings.saving).toBe(false));
    expect(onIncludePullRequests).not.toHaveBeenCalled();
  });
});
