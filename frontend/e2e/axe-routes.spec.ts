import AxeBuilder from "@axe-core/playwright";
import { test, expect, type Page } from "@playwright/test";
import { settle } from "./helpers/settle";
import { SessionsPage } from "./pages/sessions-page";

// PRODUCT.md sets WCAG 2.2 AA as the target; these tags select its A and AA
// success criteria. The spec fails on serious and critical violations.
const WCAG_TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];

type Theme = "light" | "dark";

interface Finding {
  rule: string;
  impact: string | null | undefined;
  help: string;
  targets: string[];
}

// Documented exceptions, each with its reason in PRODUCT.md or DESIGN.md.
function isDocumentedException(rule: string, target: string): boolean {
  // kit-ui's StatusDot puts aria-label on a role-less <span>. DESIGN.md tracks
  // it as a kit-ui gap; drop this once kit-ui gives the dot role="img".
  if (rule === "aria-prohibited-attr" && target.includes(".kit-status-dot")) return true;
  // The sidebar row's gutter stacks its star and expand buttons in 42px, so
  // neither can reach 24px. The row's context menu offers both at full size,
  // which WCAG 2.5.8 accepts as an equivalent control.
  return rule === "target-size" && /\.(star-btn|tree-toggle)\b/.test(target);
}

async function seriousViolations(page: Page): Promise<Finding[]> {
  await settle(page);
  return currentViolations(page);
}

async function currentViolations(page: Page): Promise<Finding[]> {
  const results = await new AxeBuilder({ page }).withTags(WCAG_TAGS).analyze();
  return results.violations
    .filter((v) => v.impact === "serious" || v.impact === "critical")
    .map((v) => ({
      rule: v.id,
      impact: v.impact,
      help: v.help,
      targets: v.nodes
        .map((node) => node.target.join(" "))
        .filter((target) => !isDocumentedException(v.id, target)),
    }))
    .filter((finding) => finding.targets.length > 0);
}

async function useTheme(page: Page, theme: Theme): Promise<void> {
  await page.addInitScript((value) => localStorage.setItem("theme", value), theme);
}

const ROUTES = [
  "usage",
  "token-usage",
  "activity",
  "recall",
  "quality",
  "friction",
  "pinned",
  "trash",
  "recent-edits",
  "data",
  "settings",
];

for (const theme of ["light", "dark"] as const) {
  test.describe(`axe on main routes (${theme})`, () => {
    // axe evaluates the DOM and computed styles, which match across engines
    // for these checks; one engine keeps the suite fast.
    test.skip(({ browserName }) => browserName !== "chromium", "axe runs on Chromium only");

    test.beforeEach(async ({ page }) => {
      await useTheme(page, theme);
    });

    test("sessions list and analytics", async ({ page }) => {
      const sp = new SessionsPage(page);
      await sp.goto();
      await expect(sp.analyticsPage).toBeVisible();
      expect(await seriousViolations(page)).toEqual([]);
    });

    test("session transcript", async ({ page }) => {
      const sp = new SessionsPage(page);
      await sp.goto();
      await sp.selectFirstSession();
      expect(await seriousViolations(page)).toEqual([]);
    });

    test("command palette", async ({ page }) => {
      const sp = new SessionsPage(page);
      await sp.goto();
      await page.keyboard.press("ControlOrMeta+k");
      await expect(page.locator(".palette-input")).toBeVisible();
      await page.locator(".palette-input").fill("test");
      await expect(page.locator(".palette-item").first()).toBeVisible();
      expect(await seriousViolations(page)).toEqual([]);
    });

    for (const route of ["sessions", "usage", "quality"]) {
      test(`${route} while it refreshes`, async ({ page }) => {
        // Keep live-stream requests in this page so the route below can stop them.
        await page.addInitScript(() => {
          Object.defineProperty(window, "SharedWorker", { value: undefined });
        });
        // HTTP 204 stops the stream without reconnecting. A late readiness event
        // could start a paused background query and disable Refresh before the click.
        await page.route("**/api/v1/events*", (route) => route.fulfill({ status: 204 }));
        await page.goto(`/${route}`);
        await settle(page);
        // Never answered, so the page keeps refreshing.
        await page.route(/\/api\/v1\/(analytics|usage)\//, () => {});
        await page.locator(".kit-refresh-control__btn").click();
        await expect(page.locator(".query-progress")).toBeVisible();
        expect(await currentViolations(page)).toEqual([]);
      });
    }

    for (const route of ROUTES) {
      test(route, async ({ page }) => {
        await page.goto(`/${route}`);
        await expect(page.locator(".kit-top-bar")).toBeVisible();
        const expectedPath = route === "token-usage" ? "/usage" : `/${route}`;
        expect(new URL(page.url()).pathname).toBe(expectedPath);
        expect(await seriousViolations(page)).toEqual([]);
      });
    }
  });
}
