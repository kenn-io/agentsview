import { test, expect } from "@playwright/test";
import {
  createMockSessions,
  handleSessionsRoute,
  sessionsRoutePattern,
} from "./helpers/mock-sessions";
import { getScrollTop, scrollListTo, waitForScrollHeight } from "./helpers/virtual-list-helpers";
import { SessionsPage } from "./pages/sessions-page";

const TOTAL_SESSIONS = 500;
const DEEP_SESSIONS = 64;
const MIDDLE_INDEX = Math.floor(DEEP_SESSIONS / 2);
const LAST_INDEX = DEEP_SESSIONS - 1;

/** Expected header text after all deep sessions load (en-US). */
const DEEP_COUNT_TEXT = "64 sessions";

const sessions = createMockSessions(TOTAL_SESSIONS, "session", (i) =>
  i % 2 === 0 ? "project-alpha" : "project-beta",
);

const deepSessions = createMockSessions(DEEP_SESSIONS, "deep-session", () => "deep");

const tinySessions = sessions.slice(0, 1);

test.describe("Virtual list behavior", () => {
  let sp: SessionsPage;

  test.beforeEach(async ({ page }) => {
    await page.route(
      sessionsRoutePattern,
      handleSessionsRoute([
        { sessions, project: null },
        { sessions: deepSessions, project: "deep" },
        { sessions: tinySessions, project: "tiny" },
      ]),
    );

    await page.route("**/api/v1/projects*", async (route) => {
      await route.fulfill({
        json: {
          projects: [
            { name: "project-alpha", session_count: 250 },
            { name: "project-beta", session_count: 250 },
            { name: "tiny", session_count: 1 },
            { name: "deep", session_count: DEEP_SESSIONS },
          ],
        },
      });
    });

    sp = new SessionsPage(page);
    await sp.goto();
  });

  test("renders end of list when scrolling down", async () => {
    await scrollListTo(sp.sessionListScroll, "bottom");

    await expect(sp.page.getByText(`Hello from session ${TOTAL_SESSIONS - 1}`)).toBeVisible();
  });

  test("clamps scroll position when filtering", async () => {
    await scrollListTo(sp.sessionListScroll, 2000);

    await expect.poll(() => getScrollTop(sp.sessionListScroll)).toBeGreaterThan(0);

    // Scrolling starts best-effort hydration for the newly visible rows.
    // Wait for those observable labels to settle before opening the
    // typeahead so late row updates cannot steal focus in WebKit.
    await expect
      .poll(
        async () => {
          const labels = await sp.sessionItems.allTextContents();
          return labels.length > 0 && labels.every((label) => label.includes("Hello from session"));
        },
        { timeout: 15_000 },
      )
      .toBe(true);

    await sp.filterByProject("tiny");

    // Wait for filtered results to render before checking
    // scroll position — on CI the re-render can be slow.
    await expect(sp.sessionCount).toHaveText("1 session", {
      timeout: 5_000,
    });

    await expect
      .poll(() => getScrollTop(sp.sessionListScroll), {
        timeout: 5_000,
      })
      .toBe(0);
  });

  test("scrolls to an unloaded middle range", async () => {
    const targetRequests: string[] = [];
    sp.page.on("request", (request) => {
      if (
        new URL(request.url()).pathname.endsWith(`/api/v1/sessions/deep-session-${MIDDLE_INDEX}`)
      ) {
        targetRequests.push(request.url());
      }
    });
    await sp.filterByProject("deep");

    // The sidebar index returns all rows at once; wait for the list to size itself.
    await expect(sp.sessionListHeader).toContainText(DEEP_COUNT_TEXT, { timeout: 15_000 });
    const rowHeight = await sp.sessionItems
      .first()
      .evaluate((row) => row.getBoundingClientRect().height);
    await waitForScrollHeight(sp.sessionListScroll, DEEP_SESSIONS * rowHeight);
    expect(targetRequests).toHaveLength(0);

    await scrollListTo(sp.sessionListScroll, "middle");

    await expect(
      sp.page.getByRole("link", {
        name: new RegExp(`Hello from deep-session ${MIDDLE_INDEX}`, "i"),
      }),
    ).toBeVisible({ timeout: 10_000 });
  });

  test("scrolls to the end of a large list", async () => {
    await sp.filterByProject("deep");

    await expect(sp.sessionListHeader).toContainText(DEEP_COUNT_TEXT, { timeout: 15_000 });
    const rowHeight = await sp.sessionItems
      .first()
      .evaluate((row) => row.getBoundingClientRect().height);
    await waitForScrollHeight(sp.sessionListScroll, DEEP_SESSIONS * rowHeight);

    await scrollListTo(sp.sessionListScroll, "bottom");

    await expect(
      sp.page.getByRole("link", {
        name: new RegExp(`Hello from deep-session ${LAST_INDEX}`, "i"),
      }),
    ).toBeVisible({ timeout: 10_000 });
  });
});
