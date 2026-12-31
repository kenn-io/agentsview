import { expect, test, type Locator, type Page, type Route } from "@playwright/test";
import { SessionsPage } from "./pages/sessions-page";

const activeRoutes = new WeakMap<Page, Set<Promise<void>>>();

async function trackRoute(page: Page, url: string, handler: (route: Route) => Promise<void>) {
  let active = activeRoutes.get(page);
  if (!active) {
    active = new Set();
    activeRoutes.set(page, active);
  }
  const pending = active;
  await page.route(url, async (route) => {
    const handling = handler(route);
    pending.add(handling);
    try {
      await handling;
    } finally {
      pending.delete(handling);
    }
  });
}

async function finishRoutes(page: Page) {
  // Removing routes while two callbacks are active can make Playwright
  // continue the second request when the first callback finishes.
  const pending = activeRoutes.get(page);
  while (pending?.size) await Promise.allSettled(pending);
  await page.unrouteAll({ behavior: "wait" });
}

test.afterEach(async ({ page }) => {
  await finishRoutes(page);
});

test("route cleanup lets concurrent callbacks finish their responses", async ({ page }) => {
  await page.goto("/sessions");
  const started = [Promise.withResolvers<void>(), Promise.withResolvers<void>()];
  const release = [Promise.withResolvers<void>(), Promise.withResolvers<void>()];
  await trackRoute(page, "**/route-cleanup/*", async (route) => {
    const index = Number(route.request().url().at(-1));
    started[index]!.resolve();
    await release[index]!.promise;
    await route.fulfill({ body: `handled ${index}` });
  });
  const responses = page.evaluate(() =>
    Promise.all([0, 1].map((index) => fetch(`/route-cleanup/${index}`).then((r) => r.text()))),
  );
  await Promise.all(started.map((entry) => entry.promise));
  const firstFinished = page.waitForEvent("requestfinished", {
    predicate: (request) => request.url().endsWith("/route-cleanup/0"),
  });
  const cleanup = finishRoutes(page);
  try {
    release[0]!.resolve();
    await firstFinished;
    // Give the browser a round trip while the second callback is held.
    await page.evaluate(() => fetch("/api/v1/openers").then((response) => response.text()));
  } finally {
    release[1]!.resolve();
  }
  await cleanup;
  expect(await responses).toEqual(["handled 0", "handled 1"]);
});

type Box = { x: number; y: number; width: number; height: number };

async function box(page: Page, selector: string): Promise<Box> {
  const found = await page.locator(selector).first().boundingBox();
  if (!found) throw new Error(`${selector} has no box`);
  return found;
}

// Give the open session usage steps so the header shows the usage
// breakdown trigger; the fixture sessions have none.
async function withUsageSteps(page: Page) {
  await trackRoute(page, "**/api/v1/sessions/*/usage**", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    const url = new URL(route.request().url());
    const rows = Array.from({ length: 6 }, (_, index) => ({
      ordinal: index + 1,
      source: "message",
      label: `Prompt ${index + 1}`,
      timestamp: "2026-02-20T12:30:00Z",
      model: "claude-opus-4-6",
      input_tokens: 1000,
      output_tokens: 100,
      cache_creation_input_tokens: 0,
      cache_read_input_tokens: 0,
      cost: body.cost,
      has_cost: false,
    }));
    await route.fulfill({
      response,
      json: {
        ...body,
        breakdown_count: rows.length,
        breakdown: url.searchParams.get("breakdown") === "true" ? rows : [],
      },
    });
  });
}

test("the usage breakdown stays inside a narrow transcript pane", async ({ page }) => {
  await withUsageSteps(page);
  await page.setViewportSize({ width: 1000, height: 900 });
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const analysis = page.getByRole("button", { name: "Show session analysis" });
  if (await analysis.isVisible()) await analysis.click();

  const trigger = page.locator(".usage-breakdown-trigger").first();
  await expect(trigger).toBeVisible();
  const pane = await box(page, ".session-breadcrumb");
  const anchor = (await trigger.boundingBox())!;
  // The scenario under test: a menu right-aligned to the trigger would
  // run past the pane's left edge.
  expect(anchor.x + anchor.width - 460).toBeLessThan(pane.x);

  await trigger.click();
  const menu = page.locator(".usage-breakdown-menu");
  await expect(menu.locator(".usage-breakdown-row").first()).toBeVisible();
  const placed = (await menu.boundingBox())!;
  expect(placed.x).toBeGreaterThanOrEqual(pane.x);
  expect(placed.x + placed.width).toBeLessThanOrEqual(pane.x + pane.width);
  expect(placed.y).toBeGreaterThanOrEqual(anchor.y + anchor.height);
});

test("a metadata group that wraps does not start its line with a separator", async ({ page }) => {
  await withUsageSteps(page);
  await page.setViewportSize({ width: 1000, height: 900 });
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  // The analysis panel narrows the pane so the metadata row wraps.
  const analysis = page.getByRole("button", { name: "Show session analysis" });
  if (await analysis.isVisible()) await analysis.click();
  await expect(page.locator(".usage-breakdown-trigger").first()).toBeVisible();

  await expect(async () => {
    const groups = await page.locator(".session-breadcrumb .meta-group").evaluateAll((els) => {
      let previous: DOMRect | null = null;
      return els.flatMap((el, index) => {
        const rect = el.getBoundingClientRect();
        if (rect.width === 0 && rect.height === 0) return [];
        const startsLine = previous !== null && rect.top >= previous.bottom - 1;
        previous = rect;
        return [
          {
            index,
            startsLine,
            separator: getComputedStyle(el, "::before").content,
            separatorVisibility: getComputedStyle(el, "::before").visibility,
          },
        ];
      });
    });
    const wrapped = groups.filter((group) => group.startsLine);
    expect(wrapped.length).toBeGreaterThan(0);
    for (const group of wrapped) expect(group.separatorVisibility).toBe("hidden");
    // Groups that continue a line keep their middot.
    for (const group of groups.filter((g) => g.index > 0 && !g.startsLine)) {
      expect(group.separator).toBe('"\u00b7"');
      expect(group.separatorVisibility).toBe("visible");
    }
  }).toPass();
});

async function expectMenuInsidePane(page: Page) {
  const menu = page.locator(".usage-breakdown-menu");
  await expect(menu.locator(".usage-breakdown-row").first()).toBeVisible();
  await expect(async () => {
    const pane = await box(page, ".session-breadcrumb");
    const placed = (await menu.boundingBox())!;
    expect(placed.x).toBeGreaterThanOrEqual(pane.x - 0.5);
    expect(placed.x + placed.width).toBeLessThanOrEqual(pane.x + pane.width + 0.5);
  }).toPass();
}

test("the usage breakdown stays inside the pane at interface zoom", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("agentsview-zoom-level", "150"));
  await withUsageSteps(page);
  await page.setViewportSize({ width: 1400, height: 900 });
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const analysis = page.getByRole("button", { name: "Show session analysis" });
  if (await analysis.isVisible()) await analysis.click();

  await page.locator(".usage-breakdown-trigger").first().click();
  await expectMenuInsidePane(page);
});

test("the usage breakdown follows the pane when the sidebar opens", async ({ page }) => {
  await withUsageSteps(page);
  await page.setViewportSize({ width: 1000, height: 900 });
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const analysis = page.getByRole("button", { name: "Show session analysis" });
  if (await analysis.isVisible()) await analysis.click();
  const sidebar = page.locator("#session-sidebar");
  await page.keyboard.press("b");
  await expect(sidebar).toBeHidden();

  await page.locator(".usage-breakdown-trigger").first().click();
  await expectMenuInsidePane(page);
  // Opening the sidebar narrows the pane without resizing the window.
  await page.locator(".usage-breakdown-trigger").first().focus();
  await page.keyboard.press("b");
  await expect(sidebar).toBeVisible();
  await expect(page.locator(".usage-breakdown-menu")).toBeVisible();
  await expectMenuInsidePane(page);
});

test("the usage breakdown follows a pane wider than the reading column when the sidebar opens", async ({
  page,
}) => {
  // At this width the pane is wider than the reading column with the
  // sidebar shown or hidden, so opening the sidebar changes only the
  // pane's centring padding, never its content box. The menu starts
  // right-aligned to its trigger and must end up clamped to the pane.
  await withUsageSteps(page);
  await page.setViewportSize({ width: 1300, height: 900 });
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const sidebar = page.locator("#session-sidebar");
  await page.keyboard.press("b");
  await expect(sidebar).toBeHidden();
  const contentWidth = () =>
    page.locator(".session-breadcrumb").evaluate((el) => {
      const s = getComputedStyle(el);
      return el.clientWidth - parseFloat(s.paddingLeft) - parseFloat(s.paddingRight);
    });
  const contentBefore = await contentWidth();

  const trigger = page.locator(".usage-breakdown-trigger").first();
  await trigger.click();
  await expectMenuInsidePane(page);
  await trigger.focus();
  await page.keyboard.press("b");
  await expect(sidebar).toBeVisible();
  await expect(page.locator(".usage-breakdown-menu")).toBeVisible();
  expect(await contentWidth()).toBeCloseTo(contentBefore, 0);
  await expectMenuInsidePane(page);
});

test("transcript controls fit a very narrow transcript pane", async ({ page }) => {
  // Just above the phone layout, the sidebar and analysis panel at their
  // minimum widths leave the transcript about 260px.
  await page.setViewportSize({ width: 770, height: 900 });
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  await page.getByRole("button", { name: "Show session analysis" }).click();
  await page.locator(".view-trigger").click();
  await page.getByRole("menuitemradio", { name: "Only your prompts and final answers" }).click();
  await page.keyboard.press("Escape");

  const pane = await box(page, ".session-breadcrumb");
  expect(pane.width).toBeLessThan(300);
  for (const name of ["Follow latest messages", "Toggle sort order (o)"]) {
    const control = page.locator(".session-breadcrumb").getByRole("button", { name, exact: true });
    const placed = (await control.boundingBox())!;
    expect(placed.x).toBeGreaterThanOrEqual(pane.x);
    expect(placed.x + placed.width).toBeLessThanOrEqual(pane.x + pane.width);
  }
  const view = await box(page, ".session-breadcrumb .view-trigger");
  expect(view.x).toBeGreaterThanOrEqual(pane.x);
  expect(view.x + view.width).toBeLessThanOrEqual(pane.x + pane.width);
});

test("the View trigger shows its full label and keeps its width across layouts and modes", async ({
  page,
}) => {
  const sp = new SessionsPage(page);
  await sp.goto();
  await sp.selectFirstSession();
  const trigger = page.locator(".session-breadcrumb .view-trigger");
  const label = trigger.locator(".view-trigger-text");
  const widths = new Set<number>();
  // Layout and mode picks keep the menu open, so one open covers them all.
  await trigger.click();
  const layoutGroup = page.getByRole("group", { name: "Layout" });
  for (const mode of ["All messages and tool calls", "Only your prompts and final answers"]) {
    await page.getByRole("menuitemradio", { name: new RegExp(`^${mode}`) }).click();
    for (const layout of ["Default", "Compact", "Stream", "Skim"]) {
      await layoutGroup.getByRole("menuitemradio", { name: new RegExp(`^${layout}`) }).click();
      await expect(label).toContainText(layout);
      // The label is drawn in full: nothing clipped behind an ellipsis.
      const clip = await label.evaluate((el) => el.scrollWidth - el.clientWidth);
      expect(clip, `${mode} / ${layout}`).toBeLessThanOrEqual(0);
      widths.add(Math.round((await trigger.boundingBox())!.width));
    }
  }
  // Switching layouts or modes does not move the trigger's neighbors.
  expect([...widths]).toHaveLength(1);
});

for (const width of [600, 760]) {
  // The transcript controls sit in the session header, leaving the top bar
  // the same with or without a session.
  test(`every header control stays on screen with a session open at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 800 });
    const listed = await page.request.get("/api/v1/sessions?limit=1");
    const id = (await listed.json()).sessions[0].id;
    await page.goto(`/sessions/${id}`);
    await expect(page.locator(".virtual-row").first()).toBeVisible();
    const header = page.locator(".session-breadcrumb");
    await expect(header.locator(".view-trigger")).toBeVisible();
    const offscreen = await header.evaluate((element) => {
      const pane = element.getBoundingClientRect();
      const right = Math.min(pane.right, window.innerWidth);
      return (
        [...element.querySelectorAll<HTMLElement>("button, summary, a[href]")]
          .filter((control) => {
            const r = control.getBoundingClientRect();
            return r.width > 0 && r.height > 0 && getComputedStyle(control).visibility !== "hidden";
          })
          // The phone metadata strip scrolls sideways.
          .filter((control) => window.innerWidth > 640 || !control.closest(".meta-groups"))
          .filter((control) => {
            const r = control.getBoundingClientRect();
            return r.left < pane.left - 0.5 || r.right > right + 0.5;
          })
          .map(
            (control) =>
              control.getAttribute("aria-label") ??
              control.textContent?.trim() ??
              control.className,
          )
      );
    });
    expect(offscreen).toEqual([]);
  });
}

for (const width of [320, 360, 400]) {
  test(`phone-width header metadata scrolls instead of overlapping at ${width}px`, async ({
    page,
  }) => {
    // A long model name with an effort badge gives the metadata strip more
    // content than a phone header can show at once.
    await trackRoute(page, "**/api/v1/sessions/*/messages*", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      for (const message of body.messages ?? []) {
        if (message.role !== "assistant") continue;
        message.model = "claude-opus-4-6-20260101-extended-context";
        message.reasoning_effort = "high";
      }
      await route.fulfill({ response, json: body });
    });
    await page.setViewportSize({ width, height: 800 });
    await page.goto("/sessions/test-session-duration-showcase");
    await expect(page.locator(".model-badge")).toBeVisible();
    // A resumable session shows the Resume menu, the widest fixed control.
    await expect(page.locator(".session-breadcrumb .open-group")).toBeVisible();

    // The header rewraps as late session data arrives, so read every box
    // from one layout and retry until it settles.
    await expect(async () => {
      const layout = await page.evaluate(() => {
        const visible = (el: Element) => el.getBoundingClientRect().width > 0;
        const title = document.querySelector(".breadcrumb-current")!.getBoundingClientRect();
        // Compare rendered items, not group boxes: a badge can overflow a
        // group that shrank, while the boxes still sit side by side.
        const badge = document.querySelector(".model-badge")!.getBoundingClientRect();
        const next = [...document.querySelectorAll(".meta-group:not(.meta-identity) > *")].find(
          visible,
        );
        const actions = document.querySelector(".actions-wrapper")!.getBoundingClientRect();
        return {
          titleWidth: title.width,
          badgeOverlap: next ? badge.right - next.getBoundingClientRect().left : null,
          actionsRight: actions.right,
          pageOverflow: document.documentElement.scrollWidth - window.innerWidth,
        };
      });
      expect(layout.titleWidth).toBeGreaterThan(16);
      expect(layout.badgeOverlap).not.toBeNull();
      expect(layout.badgeOverlap!).toBeLessThanOrEqual(0.5);
      // The actions sit outside the scrolling metadata, so they stay on
      // screen.
      expect(layout.actionsRight).toBeLessThanOrEqual(width);
      expect(layout.pageOverflow).toBeLessThanOrEqual(0);
    }).toPass({ timeout: 5_000 });
  });
}

const PHONE_SESSION = "test-session-duration-showcase";
const PHONE_LOCALES = ["en", "zh-CN", "zh-TW", "ko", "fr", "ja", "az", "es"];

for (const width of [320, 390]) {
  test(`phone-width header keeps transcript warnings reachable at ${width}px`, async ({ page }) => {
    await trackRoute(page, `**/api/v1/sessions/${PHONE_SESSION}`, async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      await route.fulfill({
        response,
        json: {
          ...body,
          agent: "antigravity-cli",
          transcript_fidelity: "summary",
          parser_malformed_lines: 12,
          decode_confidence: "low",
          health_grade: "A",
          total_output_tokens: 1234567,
          has_total_output_tokens: true,
          peak_context_tokens: 765432,
          has_peak_context_tokens: true,
        },
      });
    });
    // The session list's agent wins over the session details.
    await trackRoute(page, "**/api/v1/sessions/sidebar-index**", async (route) => {
      const response = await route.fetch();
      const index = await response.json();
      for (const row of index.sessions ?? []) {
        if (row.id === PHONE_SESSION) row.agent = "antigravity-cli";
      }
      await route.fulfill({ response, json: index });
    });
    await page.setViewportSize({ width, height: 800 });
    await page.goto(`/sessions/${PHONE_SESSION}`);

    for (const selector of [".summary-badge", ".malformed-badge", ".decode-badge"]) {
      const badge = page.locator(selector);
      await expect(badge).toBeVisible();
      await expect(async () => {
        const reachable = await badge.evaluate((el) => {
          return (["start", "end"] as const).every((inline) => {
            el.scrollIntoView({ inline, block: "nearest" });
            const box = el.getBoundingClientRect();
            const x = inline === "start" ? box.left + 2 : box.right - 2;
            return el.contains(document.elementFromPoint(x, box.top + box.height / 2));
          });
        });
        expect(reachable, selector).toBe(true);
      }).toPass({ timeout: 5_000 });
    }
  });
}

test("usage figures stay clear of the health grade on a phone", async ({ page }) => {
  await trackRoute(page, `**/api/v1/sessions/${PHONE_SESSION}`, async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    await route.fulfill({
      response,
      json: {
        ...body,
        health_grade: "A",
        total_output_tokens: 1234567,
        has_total_output_tokens: true,
        peak_context_tokens: 765432,
        has_peak_context_tokens: true,
      },
    });
  });
  await trackRoute(page, "**/api/v1/sessions/*/usage**", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    await route.fulfill({
      response,
      json: { ...body, plan_usage: { outcome_kind: "settled_no_row" } },
    });
  });
  await openPhoneHeader(page, "en");
  const meta = page.locator(".breadcrumb-meta");
  for (const selector of [
    ".token-badge--mobile",
    ".cost-badge",
    ".plan-usage-trigger",
    ".grade-badge",
  ]) {
    await expect(meta.locator(selector)).toBeVisible();
  }
  for (const fraction of [0, 0.5, 1]) {
    const layout = await meta.evaluate((el, fraction) => {
      const strip = el.querySelector(".meta-groups")!;
      strip.scrollLeft = (strip.scrollWidth - strip.clientWidth) * fraction;
      const viewport = strip.getBoundingClientRect();
      const items = [
        ...el.querySelectorAll(".token-badge--mobile, .cost-badge, .plan-usage, .grade-badge"),
      ].map((item) => {
        const rect = item.getBoundingClientRect();
        return {
          left: strip.contains(item) ? Math.max(rect.left, viewport.left) : rect.left,
          right: strip.contains(item) ? Math.min(rect.right, viewport.right) : rect.right,
          top: rect.top,
          bottom: rect.bottom,
        };
      });
      return {
        items,
        costWidth: el.querySelector(".cost-badge")!.getBoundingClientRect().width,
        viewportWidth: el.getBoundingClientRect().width,
      };
    }, fraction);
    expect(layout.costWidth).toBeLessThanOrEqual(layout.viewportWidth + 0.5);
    for (let i = 0; i < layout.items.length; i++) {
      for (let j = i + 1; j < layout.items.length; j++) {
        const a = layout.items[i]!;
        const b = layout.items[j]!;
        const width = Math.min(a.right, b.right) - Math.max(a.left, b.left);
        const height = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
        expect(width <= 0.5 || height <= 0.5, `items ${i} and ${j} at ${fraction}`).toBe(true);
      }
    }
  }
});

// Opens a resumable session with a long model name, a terminal
// opener, and the given interface language.
async function openPhoneHeader(
  page: Page,
  locale: string,
  { width = 320, model = "claude-opus-4-6-20260101-extended-context", effort = "high" } = {},
) {
  await page.addInitScript((value) => {
    localStorage.setItem("agentsview-locale", value);
  }, locale);
  await trackRoute(page, "**/api/v1/sessions/*/messages*", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    for (const message of body.messages ?? []) {
      if (message.role !== "assistant") continue;
      message.model = model;
      message.reasoning_effort = effort;
    }
    await route.fulfill({ response, json: body });
  });
  await trackRoute(page, "**/api/v1/openers", (route) =>
    route.fulfill({
      json: {
        openers: [{ id: "wt", name: "Windows Terminal", kind: "terminal", bin: "wt" }],
      },
    }),
  );
  await page.setViewportSize({ width, height: 800 });
  await page.goto(`/sessions/${PHONE_SESSION}`);
  await expect(page.locator(".model-badge")).toBeVisible();
  const header = page.locator(".session-breadcrumb");
  await expect(header.locator(".open-group")).toBeVisible();
  return header;
}

// Reads the phone header in one layout pass: the metadata viewport and
// every control outside it that falls past either screen edge.
async function phoneHeaderLayout(page: Page) {
  return page.evaluate(() => {
    const header = document.querySelector(".session-breadcrumb")!;
    const meta = header.querySelector<HTMLElement>(".meta-groups")!;
    const offscreen = [
      ...header.querySelectorAll<HTMLElement>("button, input, a[href], .open-group"),
    ]
      .filter((el) => !meta.contains(el))
      .filter((el) => {
        const r = el.getBoundingClientRect();
        return r.width > 0 && (r.left < -0.5 || r.right > window.innerWidth + 0.5);
      })
      .map((el) => el.getAttribute("aria-label") ?? el.className);
    return {
      metaWidth: meta.getBoundingClientRect().width,
      metaOverflow: meta.scrollWidth - meta.clientWidth,
      // A classic scrollbar takes height from the strip's content box.
      nativeScrollbar: meta.offsetHeight - meta.clientHeight,
      offscreen,
      pageOverflow: document.documentElement.scrollWidth - window.innerWidth,
    };
  });
}

async function expectPhoneHeaderFits(page: Page, state: string) {
  // The header rewraps as late session data arrives, so retry until the
  // layout settles.
  await expect(async () => {
    const layout = await phoneHeaderLayout(page);
    expect(layout.metaWidth, `${state}: metadata viewport`).toBeGreaterThanOrEqual(40);
    expect(layout.nativeScrollbar, `${state}: classic scrollbar`).toBe(0);
    expect(layout.offscreen, `${state}: controls off screen`).toEqual([]);
    expect(layout.pageOverflow, `${state}: page overflow`).toBeLessThanOrEqual(0);
  }).toPass({ timeout: 1_500 });
}

// Show classic scrollbars using Playwright's configured browser, including CI's remote browser.
test.use({ launchOptions: { ignoreDefaultArgs: ["--hide-scrollbars"] } });
test.describe("phone session details", () => {
  test.use({ hasTouch: true, isMobile: true });

  const longModel = "us.anthropic.claude-sonnet-4-5-20250929-v1:0";

  async function expectDetails(header: Locator) {
    for (const selector of [
      ".cost-badge",
      ".grade-badge",
      ".malformed-badge",
      ".token-badge--mobile",
    ]) {
      await expect(header.locator(selector)).toBeVisible();
    }
  }

  test.beforeEach(async ({ page }) => {
    await trackRoute(page, `**/api/v1/sessions/${PHONE_SESSION}`, async (route) => {
      const response = await route.fetch();
      await route.fulfill({
        response,
        json: {
          ...(await response.json()),
          parser_malformed_lines: 12,
          health_grade: "B",
          total_output_tokens: 1234567,
          has_total_output_tokens: true,
        },
      });
    });
  });

  async function boxOf(control: Locator) {
    return (await control.boundingBox())!;
  }

  const middle = (box: { y: number; height: number }) => box.y + box.height / 2;

  test("tapping the model reveals its full name and effort before and after rotating the phone", async ({
    page,
  }) => {
    const header = await openPhoneHeader(page, "en", { model: longModel, effort: "medium" });
    await expectDetails(header);
    const model = header.locator("button.model-badge");
    const name = model.locator(".model-badge__model");
    await expect(name).toHaveText(longModel);
    // Measure five characters of width, including the ellipsis.
    const visible = await name.evaluate((el) => {
      const box = el.getBoundingClientRect();
      const button = el.closest("button")!.getBoundingClientRect();
      const context = document.createElement("canvas").getContext("2d")!;
      context.font = getComputedStyle(el).font;
      return (
        (Math.min(box.right, button.right) - Math.max(box.left, button.left)) /
        context.measureText("0").width
      );
    });
    expect(visible).toBeGreaterThanOrEqual(4.99);
    const panel = page.getByRole("dialog", { name: "Model" });
    for (const width of [320, 844]) {
      if (width === 844) await page.setViewportSize({ width, height: 390 });
      await model.tap();
      await expect(panel).toContainText(longModel);
      await expect(panel).toContainText("medium");
      await expect(panel).toBeInViewport({ ratio: 1 });
      await page.keyboard.press("Escape");
      await expect(panel).toBeHidden();
      await expect(header).toBeVisible();
    }
  });

  for (const width of [320, 390]) {
    test(`cost and grade stay in view as details scroll at ${width}px`, async ({ page }) => {
      const header = await openPhoneHeader(page, "en", {
        width,
        model: longModel,
        effort: "medium",
      });
      await expectDetails(header);
      expect((await boxOf(header)).height).toBe(77);
      const find = await boxOf(header.locator(".find-btn"));
      expect(middle(await boxOf(header.locator(".model-badge")))).toBeCloseTo(middle(find), 0);
      const strip = header.locator(".meta-groups");
      const view = await boxOf(strip);
      const cost = header.locator(".cost-badge");
      const grade = header.locator(".grade-badge");
      const price = await boxOf(cost);
      const chip = await boxOf(grade);
      expect(price.x).toBeGreaterThanOrEqual(view.x + view.width);
      expect(chip.x).toBeGreaterThanOrEqual(price.x + price.width);
      expect(chip.x + chip.width).toBeLessThanOrEqual(
        (await boxOf(header.locator(".phone-actions"))).x,
      );
      await expect(cost).toBeInViewport({ ratio: 1 });
      await expect(grade).toBeInViewport({ ratio: 1 });
      await strip.evaluate((el) => (el.scrollLeft = el.scrollWidth));
      expect(await strip.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0);
      expect(await boxOf(cost)).toEqual(price);
      expect(await boxOf(grade)).toEqual(chip);
    });
  }
});

for (const locale of PHONE_LOCALES) {
  test(`the 320px header keeps its metadata scrollable and its controls on screen in ${locale}`, async ({
    page,
  }, testInfo) => {
    // The rename below is faked, so the server never stores the name.
    // Serve the saved name from the session detail and the sidebar index,
    // as the server would after a real rename. The index row decides the
    // header title, and its first read can land after the rename, so these
    // routes go in before the page loads.
    let savedName: string | undefined;
    await trackRoute(page, `**/api/v1/sessions/${PHONE_SESSION}`, async (route) => {
      const response = await route.fetch();
      const detail = await response.json();
      detail.total_output_tokens = 1234567;
      detail.has_total_output_tokens = true;
      await route.fulfill({
        response,
        json: savedName ? { ...detail, display_name: savedName } : detail,
      });
    });
    await trackRoute(page, "**/api/v1/sessions/sidebar-index**", async (route) => {
      const response = await route.fetch();
      const index = await response.json();
      for (const row of index.sessions ?? []) {
        if (savedName && row.id === PHONE_SESSION) row.display_name = savedName;
      }
      await route.fulfill({ response, json: index });
    });
    await trackRoute(page, "**/api/v1/sessions/*/rename", async (route) => {
      savedName = route.request().postDataJSON().display_name;
      const detail = await (await page.request.get(`/api/v1/sessions/${PHONE_SESSION}`)).json();
      await route.fulfill({ json: { ...detail, display_name: savedName } });
    });
    // Show classic scrollbars, as a desktop browser narrowed to phone
    // width does, so a native scrollbar on the metadata strip is measured.
    await openPhoneHeader(page, locale);
    await expectPhoneHeaderFits(page, "normal");

    // A sideways wheel over the strip brings its last item into view.
    // Usage badges can arrive after the first wheel, so wheel again on
    // each retry.
    const meta = page.locator(".session-breadcrumb .meta-groups");
    expect((await phoneHeaderLayout(page)).metaOverflow).toBeGreaterThan(0);
    await expect(async () => {
      await meta.hover();
      await page.mouse.wheel(1000, 0);
      const scrolled = await meta.evaluate((el) => {
        const items = [...el.querySelectorAll(".meta-group > *")].filter(
          (item) => item.getBoundingClientRect().width > 0,
        );
        const last = items.at(-1)!.getBoundingClientRect();
        const view = el.getBoundingClientRect();
        return {
          scrollLeft: el.scrollLeft,
          lastInView: Math.abs(last.right - view.right) <= 1,
        };
      });
      expect(scrolled.scrollLeft).toBeGreaterThan(0);
      expect(scrolled.lastInView).toBe(true);
    }).toPass({ timeout: 1_500 });
    if (locale === "en") {
      await page.locator(".session-breadcrumb").screenshot({
        path: testInfo.outputPath("header-320-normal.png"),
      });
    }

    // Rename swaps the title for an input; a long name still fits.
    const renamed = "A much longer session name than a phone header can show";
    await page.locator(".session-breadcrumb .actions-btn").click();
    await page.locator(".actions-menu-item:has(+ .actions-menu-item.danger)").click();
    const input = page.locator(".session-breadcrumb .kit-inline-rename input");
    await expect(input).toBeFocused();
    await input.fill(renamed);
    await expectPhoneHeaderFits(page, "rename");
    if (locale === "en") {
      await page.locator(".session-breadcrumb").screenshot({
        path: testInfo.outputPath("header-320-rename.png"),
      });
    }
    await input.press("Enter");
    await expect(page.locator(".session-breadcrumb .breadcrumb-current")).toHaveText(renamed);
    await page.reload();
    await expect(page.locator(".session-breadcrumb .breadcrumb-current")).toHaveText(renamed);
    await expectPhoneHeaderFits(page, "renamed");

    // A successful launch names the terminal in the Resume button.
    await trackRoute(page, "**/api/v1/sessions/*/resume", (route) =>
      route.fulfill({ json: { launched: true, terminal: "Windows Terminal" } }),
    );
    await page.locator(".session-breadcrumb .resume-btn").click();
    await page.locator(".open-menu-item", { hasText: "Windows Terminal" }).click();
    await expect(page.locator(".resume-btn.has-feedback-success")).toBeVisible();
    await expectPhoneHeaderFits(page, "resume feedback");
    if (locale === "en") {
      await page.locator(".session-breadcrumb").screenshot({
        path: testInfo.outputPath("header-320-resumed.png"),
      });
    }
  });
}

test("the translated cost badge fits in the phone metadata viewport", async ({ page }) => {
  await openPhoneHeader(page, "zh-CN");
  const cost = page.locator(".session-breadcrumb .breadcrumb-meta .cost-badge");
  await expect(cost).toBeVisible();
  await expect(async () => {
    const bounds = await cost.evaluate((el) => {
      const badge = el.getBoundingClientRect();
      const view = el.closest(".breadcrumb-meta")!.getBoundingClientRect();
      return {
        left: badge.left - view.left,
        right: badge.right - view.right,
        top: badge.top - view.top,
        bottom: badge.bottom - view.bottom,
      };
    });
    expect(bounds.left).toBeGreaterThanOrEqual(-1);
    expect(bounds.right).toBeLessThanOrEqual(1);
    expect(bounds.top).toBeGreaterThanOrEqual(-0.5);
    expect(bounds.bottom).toBeLessThanOrEqual(0.5);
  }).toPass({ timeout: 1_500 });
  await expectPhoneHeaderFits(page, "translated cost");
  expect((await page.locator(".breadcrumb-current").boundingBox())!.width).toBeGreaterThan(16);
});

test("the phone header stays reachable at 125% zoom", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("agentsview-zoom-level", "125"));
  await trackRoute(page, `**/api/v1/sessions/${PHONE_SESSION}`, async (route) => {
    const response = await route.fetch();
    await route.fulfill({
      response,
      json: {
        ...(await response.json()),
        total_output_tokens: 1234567,
        has_total_output_tokens: true,
      },
    });
  });
  await trackRoute(page, "**/api/v1/sessions/*/usage**", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    await route.fulfill({
      response,
      json: { ...body, plan_usage: { outcome_kind: "settled_no_row" } },
    });
  });
  await openPhoneHeader(page, "en");
  await expectPhoneHeaderFits(page, "125% zoom");
  expect((await page.locator(".breadcrumb-current").boundingBox())!.width).toBeGreaterThan(16);
  const meta = page.locator(".session-breadcrumb .meta-groups");
  const trigger = page.locator(".session-breadcrumb .plan-usage-trigger");
  await expect(trigger).toBeAttached();
  expect((await phoneHeaderLayout(page)).metaOverflow).toBeGreaterThan(0);
  await meta.evaluate((el) => {
    const trigger = el.querySelector(".plan-usage-trigger")!.getBoundingClientRect();
    el.scrollLeft += (trigger.left - el.getBoundingClientRect().left) / 1.25;
  });
  expect(await meta.evaluate((el) => el.scrollLeft)).toBeGreaterThan(0);
  const point = await trigger.evaluate((el) => {
    const rect = el.getBoundingClientRect();
    const viewport = el.closest(".meta-groups")!.getBoundingClientRect();
    return {
      x: (Math.max(rect.left, viewport.left) + Math.min(rect.right, viewport.right)) / 2,
      y: rect.bottom - 1,
    };
  });
  await page.mouse.click(point.x, point.y);
  await expect(page.locator(".plan-usage-headline")).toBeVisible();
  // At this width the actions sit under the metadata row, where the popup
  // opens, so close it before using them.
  await page.mouse.click(point.x, point.y);
  await expect(page.locator(".plan-usage-headline")).toBeHidden();
  await page.locator(".session-breadcrumb .actions-btn").click();
  const menu = page.locator(".session-breadcrumb .actions-menu");
  await expect(menu).toBeVisible();
  const bounds = (await menu.boundingBox())!;
  expect(bounds.x).toBeGreaterThanOrEqual(0);
  expect(bounds.x + bounds.width).toBeLessThanOrEqual(320);
});

test("the analysis toggle matches the panel breakpoint", async ({ page }) => {
  await openPhoneHeader(page, "en");
  const toggle = page.locator(".session-breadcrumb .minimap-btn");
  await page.setViewportSize({ width: 760, height: 800 });
  await expect(toggle).toBeHidden();
  await page.setViewportSize({ width: 761, height: 800 });
  await expect(toggle).toBeVisible();
});

test("the 320px Resume menu opens from the header's right edge inside the screen", async ({
  page,
}) => {
  await openPhoneHeader(page, "en");
  await page.locator(".session-breadcrumb .resume-btn").click();
  const menu = page.locator(".session-breadcrumb .open-menu");
  await expect(menu).toBeVisible();
  // The menu belongs to the open group, outside the metadata scroller, so
  // the scroller cannot clip it.
  expect(await menu.evaluate((el) => el.closest(".meta-groups") === null)).toBe(true);
  const header = await box(page, ".session-breadcrumb");
  const placed = (await menu.boundingBox())!;
  expect(placed.x).toBeGreaterThanOrEqual(0);
  expect(placed.x + placed.width).toBeLessThanOrEqual(320);
  expect(header.x + header.width - (placed.x + placed.width)).toBeCloseTo(6, 0);
  expect(placed.y).toBeGreaterThanOrEqual(header.y + header.height);
  await expect(menu.locator(".open-menu-item", { hasText: "Windows Terminal" })).toBeVisible();
});

for (const zoom of [175, 200]) {
  test(`the 320px Resume menu stays inside the screen at ${zoom}% zoom`, async ({ page }) => {
    await page.addInitScript(
      (value) => localStorage.setItem("agentsview-zoom-level", value),
      String(zoom),
    );
    await openPhoneHeader(page, "en");
    await expectPhoneHeaderFits(page, `${zoom}% zoom`);
    expect((await page.locator(".breadcrumb-current").boundingBox())!.width).toBeGreaterThanOrEqual(
      31.5,
    );
    await page.locator(".session-breadcrumb .resume-btn").click();
    const menu = page.locator(".session-breadcrumb .open-menu");
    await expect(menu.locator(".open-menu-item", { hasText: "Windows Terminal" })).toBeVisible();
    const bounds = (await menu.boundingBox())!;
    expect(bounds.x).toBeGreaterThanOrEqual(0);
    expect(bounds.x + bounds.width).toBeLessThanOrEqual(320);
  });
}

test("phone Resume feedback names what happened in a visible status panel", async ({ page }) => {
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText: async () => {} },
      configurable: true,
    });
  });
  await openPhoneHeader(page, "en");
  await trackRoute(page, "**/api/v1/sessions/*/resume", (route) =>
    route.fulfill({
      json: {
        launched: false,
        command: "claude --resume synthetic-session",
        cwd: "/tmp/synthetic",
      },
    }),
  );
  const trigger = page.locator(".session-breadcrumb .resume-btn");
  const before = (await trigger.boundingBox())!;
  await trigger.click();
  await page.locator(".open-menu-item", { hasText: "Copy command" }).click();

  const status = page.locator(".session-breadcrumb").getByRole("status");
  await expect(status).toHaveText("Command copied!");
  await expect(status).toBeVisible();
  await expect(page.locator(".resume-btn.has-feedback-success")).toBeVisible();
  const header = await box(page, ".session-breadcrumb");
  const panel = (await status.boundingBox())!;
  // Below the header, so it takes none of the header's width.
  expect(panel.y).toBeGreaterThanOrEqual(header.y + header.height);
  expect(panel.x).toBeGreaterThanOrEqual(0);
  expect(panel.x + panel.width).toBeLessThanOrEqual(320);
  expect(await status.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
  // The trigger stays compact.
  expect((await trigger.boundingBox())!.width).toBeLessThanOrEqual(before.width + 0.5);
  await expectPhoneHeaderFits(page, "copied feedback");
});

test("a failed rename at 320px shows its error and keeps every action on screen", async ({
  page,
}) => {
  await openPhoneHeader(page, "en");
  const message =
    "Synthetic rename failure: the archive could not save this display name right now";
  await trackRoute(page, "**/api/v1/sessions/*/rename", (route) =>
    route.fulfill({ status: 400, json: { error: message } }),
  );
  await page.locator(".session-breadcrumb .actions-btn").click();
  await page.locator(".actions-menu-item:has(+ .actions-menu-item.danger)").click();
  const input = page.locator(".session-breadcrumb .kit-inline-rename input");
  await expect(input).toBeFocused();
  await input.fill("Synthetic name");
  await input.press("Enter");

  const error = page.locator(".session-breadcrumb .kit-inline-rename__error");
  await expect(error).toHaveText(message);
  await expect(error).toHaveAttribute("title", message);
  await expect(error).toBeVisible();
  await expectPhoneHeaderFits(page, "rename error");
  const layout = await error.evaluate((el) => {
    const r = el.getBoundingClientRect();
    const header = document.querySelector(".session-breadcrumb")!.getBoundingClientRect();
    return {
      left: r.left,
      right: r.right,
      top: r.top,
      headerBottom: header.bottom,
      clipped: el.scrollWidth > el.clientWidth || el.scrollHeight > el.clientHeight,
    };
  });
  expect(layout.left).toBeGreaterThanOrEqual(0);
  expect(layout.right).toBeLessThanOrEqual(320);
  expect(layout.top).toBeGreaterThanOrEqual(layout.headerBottom);
  expect(layout.clipped).toBe(false);
});

test("the plan usage popup opens inside a 320px screen after scrolling into view", async ({
  page,
}) => {
  // A plan usage outcome without figures gives any session the popup.
  await trackRoute(page, "**/api/v1/sessions/*/usage**", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    await route.fulfill({
      response,
      json: { ...body, plan_usage: { outcome_kind: "settled_no_row" } },
    });
  });
  await openPhoneHeader(page, "en");
  const trigger = page.locator(".session-breadcrumb .plan-usage-trigger");
  const meta = page.locator(".session-breadcrumb .meta-groups");
  await expect(trigger).toBeAttached();
  await meta.evaluate((el) => {
    const trigger = el.querySelector(".plan-usage-trigger")!.getBoundingClientRect();
    el.scrollLeft += trigger.left - el.getBoundingClientRect().left;
  });
  const visibleTrigger = await trigger.evaluate((el) => {
    const trigger = el.getBoundingClientRect();
    const viewport = el.closest(".meta-groups")!.getBoundingClientRect();
    return {
      x: (Math.max(trigger.left, viewport.left) + Math.min(trigger.right, viewport.right)) / 2,
      y: trigger.top + trigger.height / 2,
    };
  });
  await page.mouse.click(visibleTrigger.x, visibleTrigger.y);
  const menu = page.locator(".session-breadcrumb .plan-usage-menu");
  await expect(menu.locator(".plan-usage-headline")).toBeVisible();
  await expect(async () => {
    const placed = (await menu.boundingBox())!;
    const anchor = (await trigger.boundingBox())!;
    expect(placed.x).toBeGreaterThanOrEqual(0);
    expect(placed.x + placed.width).toBeLessThanOrEqual(320);
    expect(placed.y).toBeGreaterThanOrEqual(anchor.y + anchor.height - 0.5);
    expect(placed.y + placed.height).toBeLessThanOrEqual(800);
  }).toPass({ timeout: 1_500 });
});

test.describe("Escape in the session actions", () => {
  test.beforeEach(async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();
  });

  // Without a key up in between, the second press is a held key's repeat.
  async function holdEscape(page: Page) {
    await page.keyboard.down("Escape");
    await page.keyboard.down("Escape");
    await page.keyboard.up("Escape");
  }

  test("closes the menu, then the session", async ({ page }) => {
    const header = page.locator(".session-breadcrumb");
    const trigger = header.getByRole("button", { name: "Session actions" });
    const rename = header.getByRole("button", { name: "Rename" });
    await trigger.click();
    await rename.focus();

    await holdEscape(page);
    await expect(rename).toBeHidden();
    await expect(header).toBeVisible();
    await expect(trigger).toBeFocused();

    await page.keyboard.press("Escape");
    await expect(header).toBeHidden();
  });

  test("closes the command palette before the menu beneath it", async ({ page }) => {
    const header = page.locator(".session-breadcrumb");
    const rename = header.getByRole("button", { name: "Rename" });
    await header.getByRole("button", { name: "Session actions" }).click();
    await page.keyboard.press("ControlOrMeta+k");
    const palette = page.getByRole("dialog");
    await expect(palette).toBeVisible();

    await page.keyboard.press("Escape");
    await expect(palette).toBeHidden();
    await expect(rename).toBeVisible();

    await page.keyboard.press("Escape");
    await expect(rename).toBeHidden();
    await expect(header).toBeVisible();
  });

  test("closes the Resume menu, then the session", async ({ page }) => {
    const header = page.locator(".session-breadcrumb");
    const trigger = header.locator(".resume-btn");
    const menu = header.locator(".open-menu");
    await trigger.click();
    await menu.locator(".open-menu-item").first().focus();

    await holdEscape(page);
    await expect(menu).toBeHidden();
    await expect(header).toBeVisible();
    await expect(trigger).toBeFocused();

    await page.keyboard.press("Escape");
    await expect(header).toBeHidden();
  });

  test("closes the command palette before the Resume menu beneath it", async ({ page }) => {
    const header = page.locator(".session-breadcrumb");
    const menu = header.locator(".open-menu");
    await header.locator(".resume-btn").click();
    await expect(menu).toBeVisible();
    await page.keyboard.press("ControlOrMeta+k");
    const palette = page.getByRole("dialog");
    await expect(palette).toBeVisible();

    await page.keyboard.press("Escape");
    await expect(palette).toBeHidden();
    await expect(menu).toBeVisible();

    await page.keyboard.press("Escape");
    await expect(menu).toBeHidden();
    await expect(header).toBeVisible();
  });

  test("closes the command palette before a rename beneath it", async ({ page }) => {
    let failSave = () => {};
    const held = new Promise<void>((resolve) => (failSave = resolve));
    await page.route("**/api/v1/sessions/*/rename", async (route) => {
      await held;
      await route.fulfill({ status: 400, json: { error: "Synthetic rename failure" } });
    });
    const header = page.locator(".session-breadcrumb");
    const input = header.locator(".kit-inline-rename input");
    const palette = page.getByRole("dialog");
    const escapePalette = async () => {
      await page.keyboard.press("ControlOrMeta+k");
      await expect(palette).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(palette).toBeHidden();
      await expect(input).toHaveValue("Unsaved name");
    };
    await header.getByRole("button", { name: "Session actions" }).click();
    await header.getByRole("button", { name: "Rename" }).click();
    await input.fill("Unsaved name");
    await input.press("Enter");
    try {
      await expect(input).toHaveAttribute("readonly", "");
      await escapePalette();
    } finally {
      // The cleanup waits for the held request, also after a failure here.
      failSave();
    }
    await expect(header.getByRole("alert")).toHaveText("Synthetic rename failure");
    await escapePalette();
  });

  test("cancels a rename without saving it, then closes the session", async ({ page }) => {
    const saves: string[] = [];
    await page.route("**/api/v1/sessions/*/rename", async (route) => {
      saves.push(route.request().postData() ?? "");
      await route.abort();
    });
    const header = page.locator(".session-breadcrumb");
    const trigger = header.getByRole("button", { name: "Session actions" });
    const title = await header.locator(".breadcrumb-current").textContent();
    await trigger.click();
    await header.getByRole("button", { name: "Rename" }).click();
    const input = header.locator(".kit-inline-rename input");
    await expect(input).toBeFocused();
    await input.fill("Discarded name");

    await holdEscape(page);
    await expect(input).toBeHidden();
    await expect(header.locator(".breadcrumb-current")).toHaveText(title!.trim());
    await expect(trigger).toBeFocused();

    await page.keyboard.press("Escape");
    await expect(header).toBeHidden();
    expect(saves).toEqual([]);
  });
});
