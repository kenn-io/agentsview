import { expect, test, type Page } from "@playwright/test";

const searchResults = [
  { session_id: "first", project: "project", agent: "codex", ordinal: 0, snippet: "first" },
  { session_id: "second", project: "project", agent: "codex", ordinal: 0, snippet: "second" },
];

async function openSearch(page: Page, query: string) {
  // The app registers shortcuts on mount, which can happen after page load.
  await expect(page.locator(".kit-top-bar")).toBeVisible();
  await page.keyboard.press("ControlOrMeta+k");
  const input = page.locator(".palette-input");
  await expect(input).toBeVisible();
  await input.fill(query);
}

test.describe("mobile search", () => {
  test.use({ timezoneId: "UTC", hasTouch: true, isMobile: true });

  test("keeps the full date visible with a long project", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 900 });
    await page.addInitScript(() => localStorage.setItem("agentsview-always-show-year", "true"));
    await page.route("**/api/v1/search?**", (route) =>
      route.fulfill({
        json: {
          results: [
            {
              ...searchResults[0],
              session_id: "codex:0123456789abcdef",
              project: "mmmmmmmmmmmmmmmmmmmm",
              session_ended_at: "2024-01-15T12:00:00Z",
            },
          ],
        },
      }),
    );
    await page.goto("/usage");
    await openSearch(page, "first");
    const meta = page.locator(".palette-item .item-meta");
    await expect(meta).toContainText("2024");
    const bounds = await meta.evaluate((el) => {
      const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
      let node: Node | null;
      while ((node = walker.nextNode())) {
        const start = node.textContent!.indexOf("Jan 15, 2024");
        if (start < 0) continue;
        const range = document.createRange();
        range.setStart(node, start);
        range.setEnd(node, node.textContent!.length);
        return {
          dateLeft: range.getBoundingClientRect().left,
          dateRight: range.getBoundingClientRect().right,
          containerLeft: el.getBoundingClientRect().left,
          containerRight: el.getBoundingClientRect().right,
        };
      }
      throw new Error("Expected the January 2024 date");
    });
    expect(bounds.dateLeft).toBeGreaterThanOrEqual(bounds.containerLeft);
    expect(bounds.dateRight).toBeLessThanOrEqual(bounds.containerRight);
    await expect(page.locator(".item-id .kit-copy-value__icon").first()).toBeVisible();
    const idValue = page.locator(".item-id .kit-copy-value__value").first();
    await expect(idValue).toHaveText("codex:0123456789abcdef");
    expect(
      await idValue.evaluate((element) => element.getBoundingClientRect().width),
    ).toBeGreaterThan(50);
    expect(await idOverlapsDate(page)).toBe(0);
  });
});

// The ID box, with its copy icon showing, must stay clear of the result's
// date in every state that shows the icon.
async function idOverlapsDate(page: Page): Promise<number> {
  const row = page.locator(".palette-row").first();
  await expect(row.locator(".item-date")).toBeVisible();
  return row.evaluate((el) => {
    const date = el.querySelector(".item-date")!.getBoundingClientRect();
    const id = el.querySelector(".item-id .kit-copy-value")!.getBoundingClientRect();
    const vertical = Math.min(date.bottom, id.bottom) - Math.max(date.top, id.top);
    if (vertical <= 0) return 0;
    return Math.max(0, Math.min(date.right, id.right) - Math.max(date.left, id.left));
  });
}

const datedResult = {
  ...searchResults[0],
  session_id: "codex:0123456789abcdef",
  project: "mmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmm",
  session_ended_at: "2024-01-15T06:00:00Z",
};

test("a keyboard-selected result ID leaves the date uncovered", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("agentsview-always-show-year", "true"));
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", {
      value: {
        writeText: (text: string) => {
          (window as Window & { copiedId?: string }).copiedId = text;
          return Promise.resolve();
        },
      },
      configurable: true,
    });
  });
  await page.route("**/api/v1/search?**", (route) =>
    route.fulfill({ json: { results: [datedResult] } }),
  );
  await page.goto("/usage");
  await openSearch(page, "first");
  await expect(page.locator(".palette-row")).toHaveCount(1);
  await page.keyboard.press("ArrowRight");
  const activeId = await page.locator(".palette-input").getAttribute("aria-activedescendant");
  expect(activeId).toBeTruthy();
  await expect(page.locator(`[id="${activeId}"]`)).toHaveAccessibleName(
    "Copy session ID codex:0123456789abcdef",
  );
  await expect(page.locator(".item-id.active .kit-copy-value__icon")).toBeVisible();
  expect(await idOverlapsDate(page)).toBe(0);
  await page.keyboard.press("Enter");
  await expect
    .poll(() => page.evaluate(() => (window as Window & { copiedId?: string }).copiedId))
    .toBe(datedResult.session_id);
  await expect(page.locator('.item-id [role="status"]')).toHaveText("Copied!");
  await expect(page.locator('.item-id [role="button"]')).toHaveAttribute("tabindex", "-1");
});

for (const theme of ["light", "dark"] as const) {
  test(`search filters share one enabled field style in ${theme}`, async ({ page }) => {
    await page.addInitScript((t) => localStorage.setItem("theme", t), theme);
    await page.goto("/usage");
    await openSearch(page, "synchronous DB read");
    await expect(page.locator(".palette-item").first()).toBeVisible();

    const styles = await page.evaluate(() =>
      [
        ".palette-controls .kit-typeahead__trigger",
        ".palette-controls .kit-date-range-picker__trigger",
      ].map((selector) => {
        const el = document.querySelector<HTMLElement>(selector)!;
        const cs = getComputedStyle(el);
        return {
          background: cs.backgroundColor,
          border: cs.borderTopColor,
          color: cs.color,
          fontSize: cs.fontSize,
          radius: cs.borderTopLeftRadius,
          height: Math.round(el.getBoundingClientRect().height),
        };
      }),
    );
    const [project, dates] = styles;
    expect(project).toEqual(dates);
  });
}

test("search shows placeholder rows at a result-list size while it runs", async ({ page }) => {
  let release: () => void = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  await page.route("**/api/v1/search**", async (route) => {
    await held;
    await route.continue();
  });
  await page.goto("/usage");
  await openSearch(page, "synchronous DB read");

  const loading = page.locator(".palette-loading");
  const status = page.getByRole("status").filter({ hasText: "Searching" });
  await expect(loading).toBeVisible();
  await expect(status).toHaveCount(1);
  // The announcer sits outside the busy results, so it is not muted.
  expect(await status.evaluate((el) => el.closest("[aria-busy=true]"))).toBeNull();
  await expect(page.locator(".palette-results")).toHaveAttribute("aria-busy", "true");
  await expect(loading.locator(".skeleton-row").first()).toBeVisible();
  const sizes = await page.evaluate(() => {
    const palette = document.querySelector(".palette")!.getBoundingClientRect();
    const rows = document.querySelector(".palette-loading")!.getBoundingClientRect();
    return { palette: palette.height, rows: rows.height };
  });
  // The palette hugs the placeholder rows instead of stretching to its
  // maximum height around them.
  expect(sizes.palette - sizes.rows).toBeLessThan(140);

  release();
  await expect(page.locator(".palette-item").first()).toBeVisible();
  await expect(loading).toHaveCount(0);
  await expect(status).toHaveCount(0);
  await expect(page.locator(".palette-results")).toHaveAttribute("aria-busy", "false");
});

test("keeps keyboard focus inside the open palette and returns it on close", async ({ page }) => {
  await page.goto("/usage");
  const opener = page.locator(".kit-top-bar__tab, .kit-top-bar__nav-select button").first();
  await opener.focus();
  await openSearch(page, "synchronous DB read");
  await expect(page.locator(".palette-item").first()).toBeVisible();

  const insidePalette = () =>
    page.evaluate(() => document.querySelector(".palette")?.contains(document.activeElement));
  await page.keyboard.press("Shift+Tab");
  expect(await insidePalette()).toBe(true);
  for (let i = 0; i < 12; i += 1) {
    await page.keyboard.press("Tab");
    expect(await insidePalette()).toBe(true);
  }

  await page.keyboard.press("Escape");
  await expect(page.locator(".palette-input")).toHaveValue("");
  await expect(page.locator(".palette-input")).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(page.locator(".palette")).toHaveCount(0);
  await expect(opener).toBeFocused();
});

test("a press outside closes the date list, then the palette", async ({ page }) => {
  await page.goto("/usage");
  await openSearch(page, "synchronous DB read");
  await expect(page.locator(".palette-item").first()).toBeVisible();
  const dates = page.locator(".palette [role='dialog']");
  await page.locator(".palette-controls button[aria-haspopup='dialog']").click();
  await expect(dates).toBeVisible();

  await page.mouse.click(10, 10);
  await expect(dates).toBeHidden();
  await expect(page.locator(".palette-input")).toHaveValue("synchronous DB read");
  // The press took focus from the palette, so it goes back inside.
  await expect
    .poll(() =>
      page.evaluate(() => document.querySelector(".palette")?.contains(document.activeElement)),
    )
    .toBe(true);

  await page.mouse.click(10, 10);
  await expect(page.locator(".palette")).toHaveCount(0);
});

test("keeps a real result selected when a new search returns fewer rows", async ({ page }) => {
  let release: () => void = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  let first: ({ session_id: string } & Record<string, unknown>) | undefined;
  await page.route(
    (url) => url.pathname === "/api/v1/search",
    async (route) => {
      const query = new URL(route.request().url()).searchParams.get("q");
      const response = await route.fetch();
      const body = await response.json();
      if (query === "test") {
        first = body.results?.[0];
        expect(first, "the fixture has a result for the query").toBeTruthy();
        body.results = [0, 1, 2].map((i) => ({
          ...first,
          session_id: `${first!.session_id}-${i}`,
        }));
      } else {
        await held;
        body.results = [first];
      }
      await route.fulfill({ response, json: body });
    },
  );
  await page.goto("/usage");
  await openSearch(page, "test");
  await expect(page.locator(".palette-item")).toHaveCount(3);

  await page.locator(".palette-input").press("s");
  await expect(page.locator(".palette-loading")).toBeVisible();
  // Arrows and Enter while the new search runs must not act on the old,
  // hidden rows.
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("ArrowDown");
  const before = page.url();
  await page.keyboard.press("Enter");
  await expect(page.locator(".palette")).toBeVisible();
  expect(page.url()).toBe(before);
  release();
  await expect(page.locator(".palette-item")).toHaveCount(1);

  const input = page.locator(".palette-input");
  const active = await input.getAttribute("aria-activedescendant");
  expect(active).toBeTruthy();
  await expect(page.locator(`[id="${active}"]`)).toHaveClass(/palette-item/);
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/\/sessions\//);
});

test("Retry sends a new search and shows its results", async ({ page }) => {
  let attempts = 0;
  await page.route("**/api/v1/search?**", async (route) => {
    if (++attempts <= 2) await route.fulfill({ status: 503 });
    else await route.fulfill({ json: { results: [searchResults[0]] } });
  });
  await page.goto("/usage");
  await openSearch(page, "synchronous DB read");
  const retry = page.getByRole("button", { name: "Retry" });
  await expect(retry).toBeVisible();
  await retry.click();
  await expect(page.locator(".palette-item").first()).toBeVisible();
  expect(attempts).toBe(3);
});

test("automatic recovery selects the first result after a populated search", async ({ page }) => {
  let attempts = 0;
  let release: () => void = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  await page.route("**/api/v1/search?**", async (route) => {
    if (new URL(route.request().url()).searchParams.get("q") === "initial search") {
      await route.fulfill({ json: { results: searchResults } });
    } else if (++attempts === 1) {
      await held;
      await route.fulfill({ status: 503 });
    } else {
      await route.fulfill({ json: { results: [searchResults[0]] } });
    }
  });
  await page.goto("/usage");
  await openSearch(page, "initial search");
  await expect(page.locator(".palette-item")).toHaveCount(2);
  const input = page.locator(".palette-input");
  await input.evaluate((el: HTMLInputElement) => {
    el.value = "recovering search";
    el.dispatchEvent(new Event("input", { bubbles: true }));
    el.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
  });
  await expect(page.locator(".palette-loading")).toBeVisible();
  await input.press("Enter");
  await expect(input).toBeVisible();
  await input.press("ArrowDown");
  release();
  await expect(page.locator(".palette-item")).toHaveCount(1);
  await expect(page.locator(".palette-item").first()).toHaveClass(/selected/);
  await input.press("Enter");
  await expect(page).toHaveURL(/\/sessions\/first/);
  expect(attempts).toBe(2);
});

test("client errors stay visible after another manual attempt", async ({ page }) => {
  let attempts = 0;
  await page.route("**/api/v1/search?**", async (route) => {
    attempts++;
    await route.fulfill({ status: 400, body: "invalid search" });
  });
  await page.goto("/usage");
  await openSearch(page, "invalid search");
  const retry = page.getByRole("button", { name: "Retry" });
  await expect(retry).toBeVisible();
  expect(attempts).toBe(1);
  await retry.click();
  await expect(retry).toBeVisible();
  expect(attempts).toBe(2);
});

test("clearing a failed search prevents its delayed retry from reaching the server", async ({
  page,
}) => {
  let attempts = 0;
  await page.route("**/api/v1/search?**", async (route) => {
    attempts++;
    await route.fulfill({ status: 503 });
  });
  await page.goto("/usage");
  await page.clock.install();
  await page.clock.pauseAt(await page.evaluate(() => Date.now() + 60_000));
  await openSearch(page, "cancel this search");
  const failedResponse = page.waitForResponse(
    (response) => response.url().includes("/api/v1/search?") && response.status() === 503,
  );
  // Run the search debounce, then keep the retry clock paused while clearing.
  // Real time here lets a slow test controller lose the race to the retry.
  await page.clock.runFor(300);
  await (await failedResponse).finished();
  const input = page.locator(".palette-input");
  await input.fill("");
  await page.clock.runFor(500);
  // Timer callbacks can start fetches whose route events arrive asynchronously.
  await page.waitForTimeout(500);
  expect(attempts).toBe(1);
  await expect(input).toHaveValue("");
  await expect(page.locator(".palette-error")).toHaveCount(0);
});
