import { createRequire } from "node:module";
import { test, expect } from "@playwright/test";
import { SessionsPage } from "./pages/sessions-page";
import { clickNavTab } from "./helpers/nav";
import { settle } from "./helpers/settle";
import {
  createMockSessions,
  handleSessionsRoute,
  sessionsRoutePattern,
} from "./helpers/mock-sessions";

type RenderLintModule = {
  renderLintSnippet: (scopeSelector: string, options?: Record<string, unknown>) => string;
};

const require = createRequire(import.meta.url);
const renderLintPath = process.env.PR_RENDER_LINT_PATH;
const renderLint = renderLintPath ? (require(renderLintPath) as RenderLintModule) : undefined;

// Test-fixture assumptions: project-alpha has 3 sessions (including the
// tool-sequences fixture), project-beta has 3, project-duration has 1,
// project-edits has 1, and project-reclassification has 2, totalling 13.
const TOTAL_SESSIONS = 13;
const ALPHA_SESSIONS = 3;
const BETA_SESSIONS = 3;
const SLOW_SESSION_RESPONSE_MS = 5_500;

test("CI session startup tolerates a slow initial response", async ({ browserName, page }) => {
  test.skip(process.env.CI !== "true", "exercises the CI timeout policy");
  test.skip(browserName !== "webkit", "covers the observed WebKit failure");

  let delayedRequests = 0;
  await page.route(/\/api\/v1\/sessions\/sidebar-index(?:\?|$)/, async (route) => {
    delayedRequests += 1;
    await new Promise((resolve) => setTimeout(resolve, SLOW_SESSION_RESPONSE_MS));
    await route.continue();
  });

  const sp = new SessionsPage(page);
  await sp.goto();

  expect(delayedRequests).toBeGreaterThan(0);
  await expect(sp.sessionItems.first()).toBeVisible();
});

test("session previews hide a leading system-reminder envelope", async ({ page }) => {
  const session = {
    ...createMockSessions(1, "preview", () => "project-preview")[0]!,
    first_message:
      '<system-reminder data-role="user-context">ctx</system-reminder>\nrefactor the auth guard',
  };
  await page.route(
    sessionsRoutePattern,
    handleSessionsRoute([{ sessions: [session], project: null }]),
  );
  await page.route("**/api/v1/projects*", (route) =>
    route.fulfill({ json: { projects: [{ name: "project-preview", session_count: 1 }] } }),
  );

  const sp = new SessionsPage(page);
  for (const width of [1280, 768, 400]) {
    await page.setViewportSize({ width, height: 900 });
    await page.goto("/sessions");
    if (width === 400) {
      const drawer = page.locator("#session-sidebar");
      if (!(await drawer.evaluate((sidebar) => sidebar.classList.contains("open")))) {
        await page.locator("button.hamburger").click();
      }
      await expect(drawer).toHaveClass(/open/);
    }
    await expect(sp.sessionItems.first()).toBeVisible();
    const name = sp.sessionItems.first().locator(".session-name");
    await expect(name).toHaveText("refactor the auth guard");
    await expect(name).toHaveAttribute("title", "refactor the auth guard");
    if (renderLint) {
      const violations = await page.evaluate(renderLint.renderLintSnippet("#session-sidebar"));
      console.log(`render-lint width=${width}px violations=${JSON.stringify(violations)}`);
      expect(violations).toEqual([]);
    }
  }
});

for (const showYear of [false, true]) {
  test(`double-clicking a session title starts a rename (year in dates: ${showYear})`, async ({
    page,
  }) => {
    // With the year shown, the title row uses display: contents; the title
    // must still sit above the row's stretched session link.
    await page.addInitScript(
      (value) => localStorage.setItem("agentsview-always-show-year", value),
      String(showYear),
    );
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.sessionItems.first().locator(".session-name").dblclick();
    await expect(sp.sessionItems.first().locator(".kit-inline-rename input")).toBeFocused();
  });
}

test.describe("Session list", () => {
  let sp: SessionsPage;

  test.beforeEach(async ({ page }) => {
    // Rolling ranges refresh on entry. Keep today stable when comparing
    // selected and restored dates across navigation, even across midnight.
    await page.clock.setFixedTime(new Date());
    sp = new SessionsPage(page);
    await sp.goto();
  });

  test("sessions load and display", async () => {
    await expect(sp.sessionItems).toHaveCount(TOTAL_SESSIONS);
  });

  test("clicking a session marks it active", async () => {
    await sp.sessionItems.first().click();
    await expect(sp.sessionItems.first()).toHaveClass(/active/);
  });

  test("plain arrows follow the last session or message interaction", async ({ page }) => {
    const sessionWithMessages = sp.sessionItems
      .filter({
        has: page.locator(".session-count", { hasText: /[1-9]/ }),
      })
      .first();
    const sessionId = await sessionWithMessages.getAttribute("data-session-id");
    expect(sessionId).toBeTruthy();
    await page.goto(`/sessions/${encodeURIComponent(sessionId!)}`);
    const hasMessages = await expect(sp.messageRows.first())
      .toBeVisible({ timeout: 5_000 })
      .then(() => true)
      .catch(() => false);
    expect(hasMessages).toBe(true);
    await expect(sessionWithMessages).toHaveClass(/active/);
    await expect(sp.sessionItems).toHaveCount(TOTAL_SESSIONS);
    await settle(page);

    await sessionWithMessages.locator(".session-info-link").focus();
    const activeSessionBefore = await sessionWithMessages.getAttribute("data-session-id");
    await page.keyboard.press("ArrowDown");
    await expect(page.locator('.session-item[aria-current="page"]')).not.toHaveAttribute(
      "data-session-id",
      activeSessionBefore!,
    );

    if (!hasMessages) return;

    await sp.messageRows.first().click();
    await page.keyboard.press("ArrowDown");
    await expect(sp.messageRows.nth(1)).toHaveClass(/selected/);
  });

  const filterCases = [
    { project: "project-alpha", expectedCount: ALPHA_SESSIONS },
    { project: "project-beta", expectedCount: BETA_SESSIONS },
    { project: "", expectedCount: TOTAL_SESSIONS },
  ];

  for (const { project, expectedCount } of filterCases) {
    const label = project || "all";

    test(`filtering by ${label} shows ${expectedCount} sessions`, async () => {
      if (project) {
        await sp.filterByProject(project);
      } else {
        await sp.clearProjectFilter();
      }
      await expect(sp.sessionItems.first()).toBeVisible();
      await expect(sp.sessionListHeader).toContainText(`${expectedCount} sessions`);
      await expect(sp.sessionItems).toHaveCount(expectedCount);
    });
  }

  test("URL updates when filter changes on bare /sessions", async ({ page }) => {
    await sp.filterByProject("project-alpha");
    await expect(page).toHaveURL(/[?&]project=project-alpha/);
  });

  test("URL re-syncs filter from localStorage on tab switch back", async ({ page }) => {
    // Apply a filter so the URL and localStorage record it.
    await sp.filterByProject("project-alpha");
    await expect(page).toHaveURL(/[?&]project=project-alpha/);

    // Switch to Usage; the sessions URL leaves view.
    await clickNavTab(page, "Usage");
    await expect(page).toHaveURL(/\/usage/);

    // Return to Sessions. The bare /sessions navigation should
    // re-acquire the filter from localStorage and reflect it
    // back into the URL so it matches what's displayed.
    await clickNavTab(page, "Sessions");
    await expect(page).toHaveURL(/[?&]project=project-alpha/);
  });

  test("restored rolling dates reach the first Sessions request", async ({ page }) => {
    await page.locator(".kit-date-range-picker__trigger").click();
    await page.getByRole("button", { name: "90d", exact: true }).click();
    await expect(page).toHaveURL(/window_days=90/);
    const selectedUrl = new URL(page.url());
    const expectedFrom = selectedUrl.searchParams.get("date_from");
    const expectedTo = selectedUrl.searchParams.get("date_to");
    expect(expectedFrom).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    expect(expectedTo).toMatch(/^\d{4}-\d{2}-\d{2}$/);

    await clickNavTab(page, "Quality");
    await expect(page).toHaveURL(/\/quality/);

    const requestPromise = page.waitForRequest((request) =>
      new URL(request.url()).pathname.endsWith("/api/v1/sessions/sidebar-index"),
    );
    await clickNavTab(page, "Sessions");
    const requestUrl = new URL((await requestPromise).url());

    expect(requestUrl.searchParams.get("date_from")).toBe(expectedFrom);
    expect(requestUrl.searchParams.get("date_to")).toBe(expectedTo);
  });

  test("linked dates reach the first request on direct detail entry", async ({ page }) => {
    const sessionId = await sp.sessionItems.first().getAttribute("data-session-id");
    expect(sessionId).toBeTruthy();

    await page.locator(".kit-date-range-picker__trigger").click();
    await page.getByRole("button", { name: "90d", exact: true }).click();
    await expect(page).toHaveURL(/window_days=90/);
    const selectedUrl = new URL(page.url());
    const expectedFrom = selectedUrl.searchParams.get("date_from");
    const expectedTo = selectedUrl.searchParams.get("date_to");

    await page.getByRole("button", { name: "Settings" }).click();
    await page
      .getByRole("navigation", { name: "Settings" })
      .locator("button", { hasText: "General" })
      .click();
    await page.getByRole("switch", { name: "Link date ranges across pages" }).check();

    await page.goto("about:blank");
    const requestPromise = page.waitForRequest((request) =>
      new URL(request.url()).pathname.endsWith("/api/v1/sessions/sidebar-index"),
    );
    await page.goto(`/sessions/${encodeURIComponent(sessionId!)}`);
    const requestUrl = new URL((await requestPromise).url());

    expect(requestUrl.searchParams.get("date_from")).toBe(expectedFrom);
    expect(requestUrl.searchParams.get("date_to")).toBe(expectedTo);
    await expect(page).toHaveURL(/date_from=/);
    await expect(page).toHaveURL(/date_to=/);
  });

  test("rolling detail routes refresh bounds and preserve message targets", async ({ page }) => {
    const sessionId = await sp.sessionItems.first().getAttribute("data-session-id");
    expect(sessionId).toBeTruthy();
    await page.clock.setFixedTime(new Date("2026-07-10T12:00:00"));

    // Unload the previous page so its live refresh cannot satisfy this listener.
    await page.goto("about:blank");
    const requestPromise = page.waitForRequest((request) =>
      new URL(request.url()).pathname.endsWith("/api/v1/sessions/sidebar-index"),
    );
    await page.goto(
      `/sessions/${encodeURIComponent(sessionId!)}?msg=last&window_days=30&date_from=2026-01-01&date_to=2026-01-30`,
    );
    const requestUrl = new URL((await requestPromise).url());

    expect(requestUrl.searchParams.get("date_from")).toBe("2026-06-11");
    expect(requestUrl.searchParams.get("date_to")).toBe("2026-07-10");
    const routeUrl = new URL(page.url());
    expect(routeUrl.searchParams.get("msg")).toBe("last");
    expect(routeUrl.searchParams.get("window_days")).toBe("30");
    expect(routeUrl.searchParams.get("date_from")).toBe("2026-06-11");
    expect(routeUrl.searchParams.get("date_to")).toBe("2026-07-10");
  });

  test("explicit detail dates replace the shared range", async ({ page }) => {
    const sessionId = await sp.sessionItems.first().getAttribute("data-session-id");
    expect(sessionId).toBeTruthy();

    await page.locator(".kit-date-range-picker__trigger").click();
    await page.getByRole("button", { name: "90d", exact: true }).click();
    await page.getByRole("button", { name: "Settings" }).click();
    await page
      .getByRole("navigation", { name: "Settings" })
      .locator("button", { hasText: "General" })
      .click();
    await page.getByRole("switch", { name: "Link date ranges across pages" }).check();

    await page.goto(
      `/sessions/${encodeURIComponent(sessionId!)}?date_from=2026-05-01&date_to=2026-05-07`,
    );
    const requestPromise = page.waitForRequest((request) =>
      new URL(request.url()).pathname.endsWith("/api/v1/usage/summary"),
    );
    await clickNavTab(page, "Usage");
    const requestUrl = new URL((await requestPromise).url());

    expect(requestUrl.searchParams.get("from")).toBe("2026-05-01");
    expect(requestUrl.searchParams.get("to")).toBe("2026-05-07");
    await expect(page.locator(".kit-date-range-picker__trigger")).toContainText("2026-05-01");
    await expect(page.locator(".kit-date-range-picker__trigger")).toContainText("2026-05-07");
  });
});

test("Escape in the branch filter closes only the filter's list", async ({ page }) => {
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const header = page.locator(".session-breadcrumb");
  await page.locator("#session-sidebar").getByRole("button", { name: "Filters" }).click();
  const trigger = page.locator("#session-sidebar .branch-picker-trigger");
  const list = page.locator(".branch-picker-panel [role=listbox]");

  // Focus on the trigger is outside the list's panel.
  await trigger.click();
  await expect(list).toBeVisible();
  await trigger.focus();
  await page.keyboard.press("Escape");
  await expect(list).toBeHidden();
  await expect(trigger).toBeFocused();
  await expect(header).toBeVisible();

  // The palette takes focus as it opens, so nothing stays open beneath it.
  await trigger.click();
  await expect(list).toBeVisible();
  await page.keyboard.press("ControlOrMeta+k");
  const palette = page.getByRole("dialog");
  await expect(palette).toBeVisible();
  await expect(list).toBeHidden();
  await page.keyboard.press("Escape");
  await expect(palette).toBeHidden();
  await expect(header).toBeVisible();
});

test("Escape clears selected sessions before it closes the open one", async ({ page }) => {
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const header = page.locator(".session-breadcrumb");
  await page.getByRole("button", { name: "Multi-select", exact: true }).click();
  const checked = page.locator(".select-checkbox.checked");
  await page.getByRole("button", { name: "Select session" }).first().click();
  await expect(checked).toHaveCount(1);

  // Without a key up in between, the second press is a held key's repeat.
  await page.keyboard.down("Escape");
  await page.keyboard.down("Escape");
  await page.keyboard.up("Escape");
  await expect(page.locator(".batch-toolbar")).toBeHidden();
  await expect(checked).toHaveCount(0);
  await expect(header).toBeVisible();

  await page.keyboard.press("Escape");
  await expect(header).toBeHidden();
});

test("a conversation over the descendant limit opens whole when asked", async ({ page }) => {
  const [root, newest, middle, old] = createMockSessions(4, "tree", () => "project-tree").map(
    (session, i) => ({
      ...session,
      id: ["tree-root", "tree-new", "tree-mid", "tree-old"][i]!,
      display_name: ["Root task", "Newest step", "Middle step", "Oldest step"][i]!,
      parent_session_id: [null, "tree-root", "tree-root", "tree-mid"][i]!,
      relationship_type: i === 0 ? null : "subagent",
    }),
  );
  const whole = [root!, newest!, middle!, old!];
  let listReads = 0;
  await page.clock.install();
  await page.route(sessionsRoutePattern, async (route) => {
    const url = new URL(route.request().url());
    if (!url.pathname.endsWith("/sidebar-index")) {
      await handleSessionsRoute([{ sessions: whole, project: null }])(route);
      return;
    }
    const tree = url.searchParams.has("session_id");
    if (!tree) listReads += 1;
    const listed = [{ ...root!, omitted_runs: [["tree-new", "tree-mid", "tree-old"]] }, newest!];
    const sessions = tree ? whole : listed;
    await route.fulfill({ json: { sessions, total: 1 } });
  });

  const sp = new SessionsPage(page);
  const row = (id: string) => page.locator(`.session-item[data-session-id="${id}"]`);

  // Opening an omitted session by link lists it under its conversation.
  await page.goto("/sessions/tree-old");
  await expect(row("tree-old")).toHaveClass(/active/);
  await expect(row("tree-mid")).toBeVisible();

  await row("tree-root").getByRole("button", { name: "Collapse" }).click();
  await expect(sp.sessionItems).toHaveCount(1);
  await row("tree-root").getByRole("button", { name: "Expand" }).click();
  await expect(sp.sessionItems).toHaveCount(4);

  await row("tree-mid").click();
  await expect(row("tree-mid")).toHaveClass(/active/);

  const reads = listReads;
  await page.clock.fastForward("05:01");
  await expect.poll(() => listReads).toBeGreaterThan(reads);
  await expect(sp.sessionItems).toHaveCount(4);
});

test("a linked session in a long conversation stays in view", async ({ page }) => {
  const all = createMockSessions(71, "tree", () => "project-tree");
  const before = all.slice(0, 30);
  const root = { ...all[30]!, id: "tree-root", parent_session_id: null };
  const kids = all.slice(31).map((s, i) => ({
    ...s,
    id: `kid-${i}`,
    display_name: `Kid ${i}`,
    parent_session_id: "tree-root",
    relationship_type: "subagent",
    ended_at: new Date(Date.UTC(2025, 0, 1, 0, 100 - i)).toISOString(),
  }));
  const tree = [...kids, root];
  const omitted = kids.slice(1).map((s) => s.id);
  const listed = [...before, { ...root, omitted_runs: [["kid-0", ...omitted]] }, kids[0]!];
  await page.route(sessionsRoutePattern, async (route) => {
    const url = new URL(route.request().url());
    if (url.pathname.endsWith("/sidebar-index")) {
      const whole = url.searchParams.has("session_id");
      await route.fulfill({ json: { sessions: whole ? tree : listed, total: 31 } });
      return;
    }
    const one = tree.find((s) => url.pathname.endsWith(`/sessions/${s.id}`));
    if (!one) {
      await handleSessionsRoute([{ sessions: [...before, ...tree], project: null }])(route);
      return;
    }
    await new Promise((resolve) => setTimeout(resolve, 1500));
    await route.fulfill({ json: one });
  });

  await page.goto("/sessions/kid-30");

  // Let the late details land before judging where the list settled.
  await page.waitForTimeout(6000);
  await expect(page.locator('.session-item[data-session-id="kid-30"]')).toBeInViewport();
});
