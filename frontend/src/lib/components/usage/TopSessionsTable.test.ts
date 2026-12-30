// @vitest-environment jsdom
import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { usage } from "../../stores/usage.svelte.js";
import { router } from "../../stores/router.svelte.js";
import { testMoney } from "../../test/money.js";
import { formatMoney } from "../../money.js";
import TopSessionsTable from "./TopSessionsTable.svelte";

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) {
    unmount(component);
    component = undefined;
  }
  usage.topSessions = null;
  vi.restoreAllMocks();
  usage.mode = "cost";
  usage.setSelectedTokenTypes(["input", "cache_write", "cache_read", "output"]);
  document.body.innerHTML = "";
});

describe("TopSessionsTable", () => {
  it("opens a ranked session from its row button", async () => {
    const nav = vi.spyOn(router, "navigateToSession").mockImplementation(() => {});
    usage.topSessions = [
      {
        sessionId: "session-1",
        displayName: "Costly session",
        agent: "codex",
        project: "demo",
        startedAt: "2026-07-01T00:00:00Z",
        inputTokens: 1,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        outputTokens: 1,
        totalTokens: 2,
        cost: testMoney(1),
      },
    ];
    component = mount(TopSessionsTable, { target: document.body });
    await tick();

    const row = document.querySelector<HTMLButtonElement>("button.session-row")!;
    expect(row.textContent).toContain("Costly session");
    row.click();
    expect(nav).toHaveBeenCalledExactlyOnceWith("session-1");
  });

  it("reports the analytics kind for a visible ranking error", async () => {
    usage.errors.topSessions = "Ranking failed";
    component = mount(TopSessionsTable, { target: document.body });
    await tick();
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("analytics");
    usage.errors.topSessions = null;
  });

  it("renders and labels the selected output-token ranking", async () => {
    usage.mode = "token";
    usage.setSelectedTokenTypes(["output"]);
    usage.topSessions = [
      {
        sessionId: "session-1",
        displayName: "Output-heavy session",
        agent: "codex",
        project: "demo",
        startedAt: "2026-07-01T00:00:00Z",
        inputTokens: 100,
        cacheCreationTokens: 40,
        cacheReadTokens: 800,
        outputTokens: 25,
        totalTokens: 965,
        cost: testMoney(1),
      },
    ];

    component = mount(TopSessionsTable, {
      target: document.body,
    });
    await tick();

    expect(document.querySelector(".chart-title")?.textContent?.trim()).toBe(
      "Top Sessions by Output Tokens",
    );
    expect(document.querySelector(".session-tokens")?.textContent?.trim()).toBe("25");
  });

  it("labels the input-only ranking as uncached input", async () => {
    usage.mode = "token";
    usage.setSelectedTokenTypes(["input"]);
    usage.topSessions = [
      {
        sessionId: "session-1",
        displayName: "Input-heavy session",
        agent: "codex",
        project: "demo",
        startedAt: "2026-07-01T00:00:00Z",
        inputTokens: 100,
        cacheCreationTokens: 40,
        cacheReadTokens: 800,
        outputTokens: 25,
        totalTokens: 965,
        cost: testMoney(1),
      },
    ];

    component = mount(TopSessionsTable, {
      target: document.body,
    });
    await tick();

    expect(document.querySelector(".chart-title")?.textContent?.trim()).toBe(
      "Top Sessions by Uncached Input",
    );
  });

  it("reads Unpriced only for a zero-cost unpriced session", async () => {
    const session = {
      agent: "claude",
      project: "demo",
      startedAt: "2026-07-01T00:00:00Z",
      inputTokens: 1,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      outputTokens: 1,
      totalTokens: 2,
    };
    usage.topSessions = [
      {
        ...session,
        sessionId: "partial",
        displayName: "Partial",
        cost: testMoney(1),
        unpriced: true,
      },
      {
        ...session,
        sessionId: "missing",
        displayName: "Missing",
        cost: testMoney(0),
        unpriced: true,
      },
      { ...session, sessionId: "free", displayName: "Free", cost: testMoney(0) },
    ];
    component = mount(TopSessionsTable, { target: document.body });
    await tick();

    expect(
      [...document.querySelectorAll(".session-cost")].map((el) => el.textContent?.trim()),
    ).toEqual([formatMoney(testMoney(1)), "Unpriced", formatMoney(testMoney(0))]);
  });
});
