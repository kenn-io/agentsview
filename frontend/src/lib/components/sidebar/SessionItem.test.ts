// @vitest-environment jsdom
import { composingKeydowns } from "../../test/ime.js";
import { afterEach, describe, expect, it, vi, onTestFinished } from "vite-plus/test";
import { flushSync, mount, unmount, tick } from "svelte";
import { createClassComponent } from "svelte/legacy";
import { escapeLayer } from "@kenn-io/kit-ui";
import SessionItem from "./SessionItem.svelte";
import { sessions } from "../../stores/sessions.svelte.js";
import { starred } from "../../stores/starred.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import { formatTimestamp } from "../../utils/format.js";
import { registerShortcuts } from "../../utils/keyboard.js";

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  document.body.innerHTML = "";
  ui.alwaysShowYear = false;
  sessions.machineLabels = {};
  sessions.details.clear();
});

describe("SessionItem identity", () => {
  const baseSession = {
    compaction_count: 0,
    consecutive_failure_max: 0,
    edit_churn_count: 0,
    ended_with_role: "",
    final_failure_streak: 0,
    has_peak_context_tokens: false,
    has_total_output_tokens: false,
    peak_context_tokens: 0,
    total_output_tokens: 0,
    mid_task_compaction_count: 0,
    outcome: "",
    outcome_confidence: "",
    secret_leak_count: 0,
    tool_failure_signal_count: 0,
    tool_retry_count: 0,
    id: "session",
    project: "project",
    machine: "local",
    agent: "claude",
    first_message: "Inspect the issue",
    started_at: "2024-01-01T00:00:00Z",
    ended_at: "2024-01-01T00:01:00Z",
    created_at: "2024-01-01T00:00:00Z",
    message_count: 1,
    user_message_count: 1,
  };

  function mountSession(overrides: Record<string, unknown> = {}, props = {}) {
    component = mount(SessionItem, {
      target: document.body,
      props: {
        session: { ...baseSession, ...overrides },
        ...props,
      },
    });
    flushSync();
  }

  it.each([false, true])(
    "updates the date and keeps the full hover time in compact=%s",
    (compact) => {
      const ended = "2024-06-01T12:00:00Z";
      mountSession({ ended_at: ended }, { compact });
      const time = () => document.querySelector<HTMLElement>(".session-time")!;
      expect(time().title).toBe(formatTimestamp(ended, true));
      expect(time().textContent).not.toContain("2024");
      ui.alwaysShowYear = true;
      flushSync();
      expect(time().textContent).toContain("2024");
      ui.alwaysShowYear = false;
      flushSync();
      expect(time().textContent).not.toContain("2024");
    },
  );

  it("updates a mounted row when its title arrives", () => {
    mountSession({ first_message: null, is_index_only: true });
    const row = document.querySelector(".session-item");
    sessions.details.set("session", {
      ...baseSession,
      is_automated: false,
      first_message: "Loaded title",
    });
    flushSync();
    expect(document.querySelector(".session-item")).toBe(row);
    expect(document.querySelector(".session-name")?.textContent).toBe("Loaded title");
  });

  it("renders the session label and puts the entrypoint in the agent tooltip", () => {
    sessions.machineLabels = { "installation-a": "Workstation A" };
    mountSession({
      id: "custom-label",
      display_name: "A session with a long title",
      agent_label: "Claude Triage",
      entrypoint: "sdk-cli",
      machine: "installation-a",
    });

    const agentTag = document.querySelector<HTMLElement>(".agent-tag");
    expect(agentTag?.querySelector('[role="img"]')?.getAttribute("aria-label")).toBe(
      "Claude Triage",
    );
    expect(agentTag?.title).toBe("Claude Triage · sdk-cli");
    // The entrypoint is detail: it no longer takes room on the row.
    expect(document.querySelector(".entrypoint-tag")).toBeNull();
    expect(document.querySelector<HTMLElement>(".session-name")?.title).toBe(
      "A session with a long title",
    );
    expect(document.querySelector<HTMLElement>(".session-project")?.title).toBe("project");
    expect(document.querySelector(".machine-tag")?.textContent).toBe("Workstation A");
  });

  it("writes the prompt count in full and names it for hover and screen readers", () => {
    mountSession({ id: "count", user_message_count: 1284 });
    const count = document.querySelector<HTMLElement>(".session-count");
    expect(count?.querySelector('[aria-hidden="true"]:not(svg)')?.textContent).toBe("1,284");
    expect(count?.title).toBe("1,284 prompts");
    expect(count?.querySelector(".kit-sr-only")?.textContent).toBe("1,284 prompts");
  });

  it("shows no count on a row without prompts", () => {
    mountSession({ id: "no-prompts", user_message_count: 0 });
    expect(document.querySelector(".session-count")).toBeNull();
  });

  it("marks an automated run with a robot and its name for screen readers", () => {
    mountSession({ id: "automated", is_automated: true, user_message_count: 0 });
    const mark = document.querySelector<HTMLElement>(".automated-mark");
    expect(mark?.title).toBe("Automated run");
    expect(mark?.textContent?.trim()).toBe("Automated run");
    unmount(component!);
    component = undefined;
    document.body.innerHTML = "";
    mountSession({ id: "typed" });
    expect(document.querySelector(".automated-mark")).toBeNull();
  });

  it("renders the title's inline Markdown as styled text", () => {
    mountSession({ first_message: "## Fix **the** `parser` with $review" });
    const name = document.querySelector<HTMLElement>(".session-name")!;
    // The chip keeps the typed $, so a misread token still matches the prompt.
    expect(name.textContent).toBe("Fix the parser with $review");
    expect(name.title).toBe("Fix the parser with $review");
    expect(name.querySelector("strong")?.textContent).toBe("the");
    expect(name.querySelector(".title-code")?.textContent).toBe("parser");
    expect(name.querySelector<HTMLElement>(".title-skill")?.title).toBe("$review");
  });

  it("draws each agent in a collapsed group once, with a letter tile when it has no glyph", () => {
    const codex = { ...baseSession, id: "child-codex", agent: "codex" };
    const api = { ...baseSession, id: "child-api", agent: "direct-api" };
    mountSession(
      {},
      { groupSessions: [{ ...baseSession }, codex, api, { ...codex, id: "again" }] },
    );
    const marks = [...document.querySelectorAll<HTMLElement>(".agent-tag")];
    expect(marks.map((mark) => mark.title)).toEqual(["Claude", "Codex", "Direct API"]);
    expect(marks[1]!.querySelector('[role="img"]')?.getAttribute("aria-label")).toBe("Codex");
    expect(marks[2]!.classList.contains("agent-tile")).toBe(true);
    expect(marks[2]!.textContent).toBe("D");
  });

  it("draws three agents, then a +N tile naming the rest", () => {
    const agents = ["codex", "gemini", "cursor", "amp"];
    mountSession(
      {},
      {
        groupSessions: agents.map((agent, i) => ({ ...baseSession, id: `child-${i}`, agent })),
      },
    );
    const marks = [...document.querySelectorAll<HTMLElement>(".agent-tag")];
    expect(marks.map((mark) => mark.title)).toEqual(["Claude", "Codex", "Gemini", "Cursor, Amp"]);
    expect(marks[3]!.textContent).toBe("+2");
    expect(marks[3]!.getAttribute("aria-label")).toBe("Cursor, Amp");
  });

  it("leaves off only the agent its Group by agent section already names", () => {
    const codex = { ...baseSession, id: "child-codex", agent: "codex" };
    mountSession({}, { groupSessions: [{ ...baseSession }, codex], sectionAgent: "claude" });
    const marks = [...document.querySelectorAll<HTMLElement>(".agent-tag")];
    expect(marks.map((mark) => mark.title)).toEqual(["Codex"]);
  });

  it("ends a cut teammate task at its last whole word", () => {
    const boilerplate = '<teammate-message teammate_id="lead">You are a teammate. Task #2: ';
    // The 300-rune cut lands inside a "roadmap".
    const raw = `${boilerplate}${"roadmap ".repeat(40)}`;
    const cut = `${Array.from(raw).slice(0, 300).join("")}...`;
    mountSession({ first_message: cut });
    expect(document.querySelector<HTMLElement>(".session-name")?.title).toMatch(/ roadmap…$/);
  });

  it("removes the star while the title is being renamed", () => {
    mountSession({ id: "rename-star" });
    expect(document.querySelector(".star-btn")).not.toBeNull();

    document
      .querySelector<HTMLElement>(".session-name")!
      .dispatchEvent(new MouseEvent("dblclick", { bubbles: true, cancelable: true }));
    flushSync();

    const input = document.querySelector<HTMLInputElement>(".kit-inline-rename input");
    expect(input).not.toBeNull();
    expect(document.querySelector(".star-btn")).toBeNull();

    input!.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    flushSync();

    expect(document.querySelector(".kit-inline-rename input")).toBeNull();
    expect(document.querySelector(".star-btn")).not.toBeNull();
  });

  it("focuses the rename input with its text selected", () => {
    mountSession({ id: "rename-focus", display_name: "Current name" });

    document
      .querySelector<HTMLElement>(".session-name")!
      .dispatchEvent(new MouseEvent("dblclick", { bubbles: true, cancelable: true }));
    flushSync();

    const input = document.querySelector<HTMLInputElement>(".kit-inline-rename input")!;
    expect(document.activeElement).toBe(input);
    expect(input.value).toBe("Current name");
    expect(input.selectionStart).toBe(0);
    expect(input.selectionEnd).toBe("Current name".length);
  });

  it("renames only on a double-click of the title, not the rest of the row", () => {
    mountSession({ id: "rename-meta" });

    document
      .querySelector<HTMLElement>(".session-count")!
      .dispatchEvent(new MouseEvent("dblclick", { bubbles: true, cancelable: true }));
    flushSync();

    expect(document.querySelector(".kit-inline-rename input")).toBeNull();
  });

  it("starts a focused rename from the context menu and returns focus to the row", async () => {
    mountSession({ id: "rename-menu", display_name: "Menu name" });

    document
      .querySelector<HTMLElement>(".session-info-link")!
      .dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true }));
    flushSync();
    Array.from(document.querySelectorAll<HTMLButtonElement>(".context-menu-item"))
      .find((button) => button.textContent?.trim() === "Rename")!
      .click();
    flushSync();

    const input = document.querySelector<HTMLInputElement>(".kit-inline-rename input")!;
    expect(document.activeElement).toBe(input);
    expect(document.querySelector(".context-menu")).toBeNull();

    input.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
    );
    await tick();
    expect(document.activeElement).toBe(document.querySelector(".session-info-link"));
  });

  it("offers star and expand in the context menu as full-size equivalents", () => {
    const onToggleExpand = vi.fn();
    mountSession({ id: "menu-star" }, { continuationCount: 2, onToggleExpand });
    const menuItem = (label: string) =>
      Array.from(document.querySelectorAll<HTMLButtonElement>(".context-menu-item")).find(
        (button) => button.textContent?.trim() === label,
      );
    const openMenu = () => {
      document
        .querySelector<HTMLElement>(".session-info-link")!
        .dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true }));
      flushSync();
    };

    openMenu();
    menuItem("Star session")!.click();
    flushSync();
    expect(starred.isStarred("menu-star")).toBe(true);
    expect(document.querySelector(".context-menu")).toBeNull();

    openMenu();
    expect(menuItem("Unstar session")).toBeTruthy();
    menuItem("Expand")!.click();
    flushSync();
    expect(onToggleExpand).toHaveBeenCalledOnce();
    starred.toggle("menu-star");
  });

  it("keeps a context menu opened near the viewport corner fully on screen", () => {
    vi.spyOn(window, "innerWidth", "get").mockReturnValue(800);
    vi.spyOn(window, "innerHeight", "get").mockReturnValue(600);
    const rect = HTMLElement.prototype.getBoundingClientRect;
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      return this.classList.contains("context-menu")
        ? DOMRect.fromRect({ width: 150, height: 190 })
        : rect.call(this);
    });
    mountSession({ id: "menu-edge" });

    document.querySelector<HTMLElement>(".session-info-link")!.dispatchEvent(
      new MouseEvent("contextmenu", {
        bubbles: true,
        cancelable: true,
        clientX: 780,
        clientY: 565,
      }),
    );
    flushSync();

    const menu = document.querySelector<HTMLElement>(".context-menu")!;
    expect(menu.style.left).toBe(`${800 - 4 - 150}px`);
    expect(menu.style.top).toBe(`${600 - 4 - 190}px`);
    vi.restoreAllMocks();
  });

  it("lets keyboard users open, navigate, and dismiss the context menu without closing the transcript", () => {
    const prevActive = sessions.activeSessionId;
    sessions.activeSessionId = "menu-kb";
    const deselect = vi.spyOn(sessions, "deselectSession").mockImplementation(() => {});
    const unregister = registerShortcuts({
      navigateMessage: () => {},
      navigateUserPrompt: () => {},
    });
    onTestFinished(() => {
      unregister();
      deselect.mockRestore();
      sessions.activeSessionId = prevActive;
    });

    mountSession({ id: "menu-kb" }, { continuationCount: 2, onToggleExpand: vi.fn() });
    const link = document.querySelector<HTMLAnchorElement>(".session-info-link")!;
    link.focus();

    // Keyboard-triggered contextmenu fires with (0, 0) coordinates.
    link.dispatchEvent(
      new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 0, clientY: 0 }),
    );
    flushSync();

    const menu = document.querySelector<HTMLElement>('.context-menu[role="menu"]')!;
    expect(menu).not.toBeNull();
    const items = Array.from(menu.querySelectorAll<HTMLButtonElement>('[role="menuitem"]'));
    expect(items.length).toBeGreaterThanOrEqual(4);
    expect(document.activeElement).toBe(items[0]);

    menu.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true }));
    expect(document.activeElement).toBe(items[1]);

    menu.dispatchEvent(new KeyboardEvent("keydown", { key: "End", bubbles: true }));
    expect(document.activeElement).toBe(items[items.length - 1]);

    menu.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true }));
    expect(document.activeElement).toBe(items[0]);

    const escape = new KeyboardEvent("keydown", {
      key: "Escape",
      bubbles: true,
      cancelable: true,
    });
    menu.dispatchEvent(escape);
    flushSync();
    expect(escape.defaultPrevented).toBe(true);
    expect(document.querySelector(".context-menu")).toBeNull();
    expect(document.activeElement).toBe(link);
    expect(deselect).not.toHaveBeenCalled();
  });

  it("leaves Escape to a layer opened over the context menu", () => {
    mountSession({ id: "menu-beneath" });
    document
      .querySelector<HTMLElement>(".session-info-link")!
      .dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true }));
    flushSync();
    const closeAbove = vi.fn();
    const removeAbove = escapeLayer(closeAbove);
    const pressEscape = () => {
      document.body.dispatchEvent(
        new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
      );
      flushSync();
    };

    pressEscape();
    expect(closeAbove).toHaveBeenCalledOnce();
    expect(document.querySelector(".context-menu")).not.toBeNull();

    removeAbove();
    pressEscape();
    expect(document.querySelector(".context-menu")).toBeNull();
  });

  it("lets keyboard users expand a continuation chain and reports its state", () => {
    const onToggleExpand = vi.fn();
    mountSession({}, { continuationCount: 3, onToggleExpand, expanded: false });
    const toggle = document.querySelector<HTMLButtonElement>(".tree-toggle")!;

    expect(toggle.tabIndex).toBe(0);
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    toggle.focus();
    toggle.click();
    expect(onToggleExpand).toHaveBeenCalledOnce();
  });

  it("does not save the prefilled title when the rename loses focus unchanged", async () => {
    const rename = vi.spyOn(sessions, "renameSession").mockResolvedValue(undefined);
    onTestFinished(() => rename.mockRestore());
    mountSession();
    document
      .querySelector<HTMLElement>(".session-name")!
      .dispatchEvent(new MouseEvent("dblclick", { bubbles: true }));
    await tick();
    document.querySelector<HTMLInputElement>(".kit-inline-rename input")!.blur();
    await tick();
    expect(rename).not.toHaveBeenCalled();
    expect(document.querySelector(".kit-inline-rename input")).toBeNull();
  });

  it("leaves a rename open while a word is composing", async () => {
    const rename = vi.spyOn(sessions, "renameSession").mockResolvedValue(undefined);
    onTestFinished(() => rename.mockRestore());
    mountSession();
    document
      .querySelector<HTMLElement>(".session-name")!
      .dispatchEvent(new MouseEvent("dblclick", { bubbles: true }));
    await tick();
    const input = document.querySelector<HTMLInputElement>(".kit-inline-rename input")!;
    for (const event of [...composingKeydowns("Enter"), ...composingKeydowns("Escape")]) {
      input.dispatchEvent(event);
    }
    await tick();
    expect(document.querySelector(".kit-inline-rename input")).toBe(input);
    expect(rename).not.toHaveBeenCalled();
  });

  it.each([
    { popup: ".context-menu", item: undefined },
    { popup: ".project-editor", item: "Change project" },
  ])("keeps $popup open when Escape dismisses a composing word", async ({ popup, item }) => {
    mountSession({ id: "menu-ime" });
    document
      .querySelector<HTMLElement>(".session-info-link")!
      .dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true }));
    flushSync();
    if (item) {
      Array.from(document.querySelectorAll<HTMLButtonElement>(".context-menu-item"))
        .find((button) => button.textContent?.trim().startsWith(item))!
        .click();
      await tick();
    }
    const open = document.querySelector(popup)!;

    for (const event of composingKeydowns("Escape")) open.dispatchEvent(event);
    await tick();
    expect(document.querySelector(popup)).toBe(open);
  });

  it("keeps a rejected rename for retry and returns focus once it is saved", async () => {
    let finishSave = () => {};
    const rename = vi
      .spyOn(sessions, "renameSession")
      .mockRejectedValueOnce(new Error("retry shortly"))
      .mockReturnValueOnce(new Promise((resolve) => (finishSave = resolve)));
    onTestFinished(() => rename.mockRestore());
    mountSession();
    document
      .querySelector<HTMLElement>(".session-name")!
      .dispatchEvent(new MouseEvent("dblclick", { bubbles: true }));
    await tick();
    const input = document.querySelector<HTMLInputElement>(".kit-inline-rename input")!;
    input.value = "My new name";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    input.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    await vi.waitFor(() =>
      expect(document.querySelector('[role="alert"]')?.textContent).toContain("retry shortly"),
    );
    expect(document.querySelector<HTMLInputElement>(".kit-inline-rename input")?.value).toBe(
      "My new name",
    );
    expect(rename).toHaveBeenCalledTimes(1);
    document
      .querySelector<HTMLInputElement>(".kit-inline-rename input")!
      .dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    await tick();
    expect(rename).toHaveBeenLastCalledWith("session", "My new name");
    expect(document.querySelector(".kit-inline-rename input")).not.toBeNull();
    finishSave();
    await vi.waitFor(() =>
      expect(document.activeElement).toBe(document.querySelector(".session-info-link")),
    );
    expect(document.querySelector(".kit-inline-rename input")).toBeNull();
  });
  it("uses the singular for one message", () => {
    mountSession({ id: "count-one", user_message_count: 1 });
    expect(document.querySelector<HTMLElement>(".session-count")?.title).toBe("1 prompt");
  });

  it("uses the registry label when no override exists", () => {
    mountSession({ agent: "qwen" });

    const agentTag = document.querySelector<HTMLElement>(".agent-tag");
    expect(agentTag?.querySelector('[role="img"]')?.getAttribute("aria-label")).toBe("Qwen Code");
    expect(agentTag?.title).toBe("Qwen Code");
  });

  it("shows all hosted source devices instead of the projection machine", () => {
    sessions.machineLabels = { "raw-device:61": "Laptop", "raw-device:62": "Desktop" };
    mountSession({ machine: "hosted", source_machines: ["raw-device:61", "raw-device:62"] });

    const badge = document.querySelector<HTMLElement>(".machine-tag");
    expect(badge?.textContent).toBe("Laptop, Desktop");
  });

  it("uses the registry label for a whitespace-only override", () => {
    mountSession({ agent: "qwen", agent_label: "   " });

    const agentTag = document.querySelector<HTMLElement>(".agent-tag");
    expect(agentTag?.querySelector('[role="img"]')?.getAttribute("aria-label")).toBe("Qwen Code");
    expect(agentTag?.title).toBe("Qwen Code");
  });

  it("updates the visible label and title when the session prop changes", () => {
    const session = { ...baseSession, agent: "qwen", agent_label: "Initial Label" };
    const legacyComponent = createClassComponent({
      component: SessionItem,
      target: document.body,
      props: { session },
    });
    component = legacyComponent as unknown as ReturnType<typeof mount>;
    flushSync();

    legacyComponent.$set({
      session: { ...session, agent_label: "Updated Label" },
    });
    flushSync();

    const agentTag = document.querySelector<HTMLElement>(".agent-tag");
    expect(agentTag?.querySelector('[role="img"]')?.getAttribute("aria-label")).toBe(
      "Updated Label",
    );
    expect(agentTag?.title).toBe("Updated Label");
  });

  it("suppresses the default cli entrypoint badge", () => {
    mountSession({ id: "default-entrypoint", entrypoint: "cli" });

    expect(document.querySelector<HTMLElement>(".agent-tag")?.title).toBe("Claude");
    expect(document.querySelector(".entrypoint-tag")).toBeNull();
  });

  it("preserves compact and grouped metadata visibility", () => {
    mountSession({ machine: "remote", agent: "codex" }, { compact: true });
    // A child row keeps its agent, so expanding a group hides none of them.
    expect(document.querySelector<HTMLElement>(".agent-tag")?.title).toBe("Codex");
    expect(document.querySelector(".machine-tag")).toBeNull();
    expect(document.querySelector(".session-item")?.classList.contains("compact")).toBe(true);

    unmount(component!);
    component = undefined;
    document.body.innerHTML = "";

    mountSession({ machine: "remote", agent_label: "Grouped Label" }, { sectionAgent: "claude" });
    expect(document.querySelector(".agent-tag")).toBeNull();
    expect(document.querySelector(".machine-tag")?.textContent).toBe("remote");
  });
});
