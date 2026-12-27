import { test, expect, type Page } from "@playwright/test";
import type { UsageSummaryResponse } from "../src/lib/api/generated/index";
import { clickNavTab, expectActiveNavTab } from "./helpers/nav";

test.describe("Usage page", () => {
  test.beforeEach(async ({ page }) => {
    await page.goto("/usage");
    // Wait for the page shell to render.
    await expect(page.locator(".usage-page")).toBeVisible({ timeout: 10_000 });
  });

  test("shows cost time series chart", async ({ page }) => {
    // Wait for summary data to load.
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });
    await expect(page.locator(".chart-container")).toBeVisible();
    await expect(
      page.locator(".chart-container").getByRole("figure", { name: "Cost over time" }),
    ).toBeVisible();
  });

  test("keeps summary cards and the chart fixed through brush selection", async ({ page }) => {
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });

    const chart = page.locator(".chart-container").first();
    const plot = chart.locator("svg").first();
    const brush = chart.locator(".chart-body");
    const summaryRow = page.locator(".summary-cards");
    const summaryCards = summaryRow.locator(".card");
    await expect(plot).toBeVisible({ timeout: 10_000 });
    await expect(brush).toBeVisible({ timeout: 10_000 });

    const measureLayout = async () => {
      const row = await summaryRow.boundingBox();
      const chartBox = await chart.boundingBox();
      const plotBox = await plot.boundingBox();
      const cardBoxes = await summaryCards.evaluateAll((cards) =>
        cards.map((card) => card.getBoundingClientRect().height),
      );
      expect(row).not.toBeNull();
      expect(chartBox).not.toBeNull();
      expect(plotBox).not.toBeNull();
      if (!row || !chartBox || !plotBox) {
        throw new Error("Usage layout is not measurable");
      }
      expect(new Set(cardBoxes).size).toBe(1);
      return { row, chart: chartBox, plot: plotBox, cardBoxes };
    };

    const beforeLayout = await measureLayout();
    const brushBounds = await brush.boundingBox();
    expect(brushBounds).not.toBeNull();
    if (!brushBounds) return;

    const y = brushBounds.y + brushBounds.height / 2;
    await page.mouse.move(brushBounds.x + brushBounds.width * 0.25, y);
    await page.mouse.down();
    await page.mouse.move(brushBounds.x + brushBounds.width * 0.65, y, { steps: 8 });
    await page.mouse.up();

    await expect(chart.getByRole("button", { name: "Clear selection" })).toBeVisible();
    const selectedLayout = await measureLayout();
    expect(selectedLayout.plot.y - selectedLayout.chart.y).toBe(
      beforeLayout.plot.y - beforeLayout.chart.y,
    );
    expect(selectedLayout.cardBoxes).toEqual(beforeLayout.cardBoxes);
    expect(selectedLayout.row.height).toBe(beforeLayout.row.height);
    expect(selectedLayout.chart.y).toBe(beforeLayout.chart.y);
    expect(selectedLayout.plot.y).toBe(beforeLayout.plot.y);

    await chart.getByRole("button", { name: "Clear selection" }).click();
    await expect(chart.getByRole("button", { name: "Clear selection" })).toBeHidden();
    const clearedLayout = await measureLayout();
    expect(clearedLayout.cardBoxes).toEqual(beforeLayout.cardBoxes);
    expect(clearedLayout.row.height).toBe(beforeLayout.row.height);
    expect(clearedLayout.chart.y).toBe(beforeLayout.chart.y);
    expect(clearedLayout.plot.y).toBe(beforeLayout.plot.y);
  });

  test("shows attribution panel with treemap", async ({ page }) => {
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });
    await expect(page.locator(".attribution-panel")).toBeVisible();
    await expect(
      page.locator(".treemap-container").getByRole("figure", { name: "Treemap" }),
    ).toBeVisible();
  });

  test("filter dropdown opens and shows items", async ({ page }) => {
    // Wait for data so filter items are populated.
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });

    // Click the first filter dropdown (Project).
    const trigger = page.locator(".usage-toolbar .kit-filter-dropdown__btn").first();
    await trigger.click();

    // Dropdown panel should appear with rows.
    await expect(page.locator(".usage-toolbar .kit-filter-dropdown__panel").first()).toBeVisible();
    await expect(page.locator(".usage-toolbar .kit-filter-dropdown__item").first()).toBeVisible();
  });

  test("excluding a project updates total cost", async ({ page }) => {
    // Wait for data to load.
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });

    // Grab the initial total cost text.
    const totalCostBefore = await page.locator(".card.featured .card-value").textContent();

    // Open the project filter and exclude the first item.
    const trigger = page.locator(".usage-toolbar .kit-filter-dropdown__btn").first();
    await trigger.click();
    await page
      .locator(".usage-toolbar .kit-filter-dropdown__item")
      .filter({ hasText: "project-delta" })
      .first()
      .click();

    // Close dropdown by clicking outside the menu.
    await page.mouse.click(10, 10);

    // Total cost should change after refetch.
    await expect(async () => {
      const after = await page.locator(".card.featured .card-value").textContent();
      expect(after).not.toBe(totalCostBefore);
    }).toPass({ timeout: 5_000 });
  });

  test("select all / deselect all buttons work", async ({ page }) => {
    // Wait for data so items populate.
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });

    // Open the project filter.
    const trigger = page.locator(".usage-toolbar .kit-filter-dropdown__btn").first();
    await trigger.click();
    await expect(page.locator(".usage-toolbar .kit-filter-dropdown__item").first()).toBeVisible();

    // Click "Deselect all".
    await page
      .locator(".usage-toolbar .kit-filter-dropdown__bulk-btn")
      .filter({ hasText: "Deselect all" })
      .first()
      .click();

    // Trigger label should show "None".
    await expect(trigger).toContainText("None");

    // Click "Select all".
    await page
      .locator(".usage-toolbar .kit-filter-dropdown__bulk-btn")
      .filter({ hasText: "Select all" })
      .first()
      .click();

    // Trigger label should show "All".
    await expect(trigger).toContainText("All");
  });

  test("top nav shows Usage as the active destination", async ({ page }) => {
    await expectActiveNavTab(page, "Usage");
  });

  test("switches between cost and token views with canonical URLs", async ({ page }) => {
    const metric = page.getByRole("radiogroup", {
      name: "Usage metric",
    });

    await metric.getByRole("radio", { name: "Tokens" }).click();
    await expect(page).toHaveURL(/\/usage\?.*view=tokens/);
    await expect(metric.getByRole("radio", { name: "Tokens" })).toHaveAttribute(
      "aria-checked",
      "true",
    );

    await metric.getByRole("radio", { name: "Cost" }).click();
    await expect(page).toHaveURL(/\/usage(?:\?.*)?$/);
    expect(new URL(page.url()).searchParams.has("view")).toBe(false);
  });

  test("ranks token panels by an Output-only selection", async ({ page }) => {
    await page.getByRole("radio", { name: "Tokens" }).click();
    const picker = page.locator('.usage-toolbar button[title="Token types"]');
    await expect(picker).toHaveAttribute("aria-label", "Token types: All");
    await picker.click();

    const menu = page.locator(".usage-toolbar .kit-filter-dropdown__panel");
    await menu.locator("button", { hasText: "Input" }).click();
    await menu.locator("button", { hasText: "Cache Writes" }).click();
    const outputRequest = page.waitForRequest((request) => {
      const url = new URL(request.url());
      return (
        url.pathname.endsWith("/api/v1/usage/top-sessions") &&
        url.searchParams.get("token_types") === "output"
      );
    });
    await menu.locator("button", { hasText: "Cached Read" }).click();
    await outputRequest;

    await expect(picker).toHaveAttribute("aria-label", "Token types: Output");
    await expect(page).toHaveURL(
      (url) =>
        url.pathname === "/usage" &&
        url.searchParams.get("view") === "tokens" &&
        url.searchParams.get("token_types") === "output",
    );
    await expect(page.locator(".top-sessions-container .chart-title")).toHaveText(
      "Top Sessions by Output Tokens",
    );
  });

  test("normalizes legacy token links without dropping filters", async ({ page }) => {
    await page.goto("/token-usage?window_days=90&project=project-delta");

    await expect(page).toHaveURL(
      (url) =>
        url.pathname === "/usage" &&
        url.searchParams.get("view") === "tokens" &&
        url.searchParams.get("window_days") === "90" &&
        url.searchParams.get("project") === "project-delta",
    );
    await expect(page.getByRole("radio", { name: "Tokens" })).toHaveAttribute(
      "aria-checked",
      "true",
    );
  });

  test("project filters use stable keys without writing them to the URL", async ({ page }) => {
    // Wait for data.
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });

    // Exclude a project.
    const trigger = page.locator(".usage-toolbar .kit-filter-dropdown__btn").first();
    await trigger.click();
    const projectOption = page
      .locator(".usage-toolbar .kit-filter-dropdown__item")
      .filter({ hasText: "project-delta" })
      .first();
    await expect(projectOption).toBeVisible();
    const filteredRequest = page.waitForRequest((request) => {
      const url = new URL(request.url());
      return (
        url.pathname.endsWith("/api/v1/usage/summary") &&
        !!url.searchParams.get("exclude_project_key")
      );
    });
    await projectOption.click();
    const requestUrl = new URL((await filteredRequest).url());
    await page.mouse.click(10, 10);

    expect(requestUrl.searchParams.get("exclude_project_key")).toBeTruthy();
    await expect(page).toHaveURL(
      (url) =>
        url.pathname === "/usage" &&
        !url.searchParams.has("exclude_project") &&
        !url.searchParams.has("exclude_project_key"),
    );
  });

  test("returning bare refreshes rolling bounds after midnight", async ({ page }) => {
    await page.clock.setFixedTime(new Date("2026-07-09T23:59:00"));
    await page.goto("/usage?window_days=30");
    await expect(page.locator(".usage-page")).toBeVisible();
    await expect(page.locator(".kit-date-range-picker__trigger")).toContainText("Last 30 days");

    await clickNavTab(page, "Sessions");
    await page.clock.setFixedTime(new Date("2026-07-10T00:01:00"));
    const requestPromise = page.waitForRequest((request) =>
      new URL(request.url()).pathname.endsWith("/api/v1/usage/summary"),
    );
    await clickNavTab(page, "Usage");
    const requestUrl = new URL((await requestPromise).url());

    expect(requestUrl.searchParams.get("from")).toBe("2026-06-11");
    expect(requestUrl.searchParams.get("to")).toBe("2026-07-10");
    await expect(page.locator(".kit-date-range-picker__trigger")).toContainText("Last 30 days");
  });

  test("adopts a retained Quality range after linking is enabled", async ({ page }) => {
    await page.goto("/quality");
    await expect(page.locator(".quality-page")).toBeVisible();

    await page.locator(".kit-date-range-picker__trigger").click();
    await page.getByRole("button", { name: "90d", exact: true }).click();
    await expect(page).toHaveURL(/window_days=90/);

    await page.getByRole("button", { name: "Settings" }).click();
    await page
      .getByRole("navigation", { name: "Settings" })
      .locator("button", { hasText: "General" })
      .click();
    await page.getByRole("switch", { name: "Link date ranges across pages" }).check();

    await clickNavTab(page, "Usage");

    await expect(page.locator(".usage-page")).toBeVisible();
    await expect(page.locator(".kit-date-range-picker__trigger")).toContainText("Last 90 days");
  });
});

test.describe("Usage input cards", () => {
  const totals = {
    inputTokens: 248_600_000,
    cacheCreationTokens: 1_400_000,
    cacheReadTokens: 7_650_000_000,
    outputTokens: 20_000_000,
  };
  const summary: UsageSummaryResponse = {
    from: "2026-07-01",
    to: "2026-07-01",
    projects: {},
    totals: {
      ...totals,
      totalCost: { microdollars: 1_000_000 },
      cacheSavings: { microdollars: 0 },
    },
    daily: [
      {
        date: "2026-07-01",
        ...totals,
        totalCost: { microdollars: 1_000_000 },
        modelsUsed: ["model"],
        modelBreakdowns: [],
        projectBreakdowns: [],
        agentBreakdowns: [],
        machineBreakdowns: [],
        branchBreakdowns: [],
      },
    ],
    projectTotals: [],
    modelTotals: [],
    agentTotals: [],
    branchTotals: [],
    sessionCounts: { total: 1, byProject: {}, byAgent: {} },
    cacheStats: {
      cacheReadTokens: totals.cacheReadTokens,
      cacheCreationTokens: totals.cacheCreationTokens,
      uncachedInputTokens: totals.inputTokens,
      outputTokens: totals.outputTokens,
      hitRate: 0.97,
      savingsVsUncached: { microdollars: 0 },
    },
  };

  const openUsage = async (page: Page, width: number) => {
    await page.setViewportSize({ width, height: 900 });
    await page.route(/\/api\/v1\/usage\/summary(\?|$)/, (route) =>
      route.fulfill({ json: summary }),
    );
    await page.route(/\/api\/v1\/usage\/comparison(\?|$)/, (route) =>
      route.fulfill({
        json: {
          deltaPct: 0,
          priorFrom: "2026-06-30",
          priorTo: "2026-06-30",
          priorTotalCost: { microdollars: 444_444 },
        },
      }),
    );
    await page.goto("/usage");
    await expect(page.locator(".summary-cards .card-value").first()).toBeVisible({
      timeout: 10_000,
    });
  };

  const card = (page: Page, label: string) =>
    page.locator(".summary-cards .card").filter({
      has: page.locator(".card-label", { hasText: new RegExp(`^${label}$`) }),
    });

  const expectStableCards = async (page: Page, equalHeights = true) => {
    const cards = page.locator(".summary-cards .card");
    await expect(cards).toHaveCount(10);
    await expect(cards.locator(".card-sub").first()).toContainText("+125%");
    const boxes = await cards.evaluateAll((els) =>
      els.map((el) => ({
        label: el.querySelector(".card-label")?.textContent,
        height: el.getBoundingClientRect().height,
        overflowX: el.scrollWidth > el.clientWidth,
        overflowY: el.scrollHeight > el.clientHeight,
      })),
    );
    if (equalHeights) {
      expect(new Set(boxes.map((box) => box.height)).size).toBe(1);
    }
    expect(boxes.filter((box) => box.overflowX || box.overflowY)).toEqual([]);
  };

  for (const width of [1280, 768, 400]) {
    test(`shows total and uncached input at ${width}px`, async ({ page }) => {
      await openUsage(page, width);

      await expect(card(page, "Total Input").locator(".card-value")).toHaveText("7.9B");
      const uncached = card(page, "Uncached Input");
      await expect(uncached.locator(".card-value")).toHaveText("248.6M");
      await expect(uncached.locator(".card-sub")).toHaveText("+7.7B cached");
      await expect(page.locator(".card-label", { hasText: /^Input Tokens$/ })).toHaveCount(0);
      await expectStableCards(page);
    });
  }

  for (const width of [1280, 768, 400]) {
    test(`keeps az labels inside the cards at ${width}px`, async ({ page }) => {
      await page.addInitScript(() => localStorage.setItem("agentsview-locale", "az"));
      await openUsage(page, width);

      // Counts use the browser's Intl compact notation for the app language.
      // WebKit has the Azerbaijani CLDR data ("7,9 mlrd", "248,6 mln");
      // Chromium's trimmed ICU lacks it and uses the root forms ("7.9G",
      // "248.6M"). Either way the longer az figures must fit the cards.
      await expect(card(page, "Cəmi giriş").locator(".card-value")).toHaveText(
        /^(7\.9G|7,9\smlrd)$/,
      );
      await expect(card(page, "Keşsiz giriş").locator(".card-value")).toHaveText(
        /^(248\.6M|248,6\smln)$/,
      );
      await expectStableCards(page, false);
    });
  }
});

test.describe("Usage cost bars", () => {
  // One project's bar can be a fraction of a pixel tall, so only the painted
  // result shows whether borders or separators hide it.
  test("paints a small day split across many projects beside a large one", async ({ page }) => {
    const day = (date: string, dollars: number[]) => {
      const tokens = {
        inputTokens: 100,
        outputTokens: 50,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
      };
      const total = dollars.reduce((sum, cost) => sum + cost, 0);
      return {
        date,
        ...tokens,
        totalCost: { microdollars: total * 1_000_000 },
        modelsUsed: ["model"],
        modelBreakdowns: [],
        projectBreakdowns: dollars.map((cost, i) => ({
          ...tokens,
          project_key: `project-${i}`,
          project: `project-${i}`,
          cost: { microdollars: cost * 1_000_000 },
        })),
        agentBreakdowns: [],
        machineBreakdowns: [],
        branchBreakdowns: [],
      };
    };
    const summary: UsageSummaryResponse = {
      from: "2026-07-01",
      to: "2026-07-03",
      projects: {},
      totals: {
        inputTokens: 300,
        outputTokens: 150,
        cacheCreationTokens: 0,
        cacheReadTokens: 0,
        totalCost: { microdollars: 10_100_000_000 },
        cacheSavings: { microdollars: 0 },
      },
      daily: [
        day("2026-07-01", [2_500, 2_500, 2_500, 2_500]),
        day("2026-07-02", [25, 25, 25, 25]),
        day("2026-07-03", []),
      ],
      projectTotals: [],
      modelTotals: [],
      agentTotals: [],
      branchTotals: [],
      sessionCounts: { total: 2, byProject: {}, byAgent: {} },
      cacheStats: {
        cacheReadTokens: 0,
        cacheCreationTokens: 0,
        uncachedInputTokens: 300,
        outputTokens: 150,
        hitRate: 0,
        savingsVsUncached: { microdollars: 0 },
      },
    };
    await page.route(/\/api\/v1\/usage\/summary(\?|$)/, (route) =>
      route.fulfill({ json: summary }),
    );
    await page.goto("/usage");
    const chart = page.locator(".chart-container").first();
    await chart.getByRole("radio", { name: "Bars", exact: true }).click();
    await expect(chart.locator("[data-cost-bar]")).toHaveCount(3);

    // The bottom pixels of a day's column, down to the $0 axis line.
    const large = (await chart.locator('[data-cost-bar="0"]').boundingBox())!;
    const baseline = async (index: number) => {
      const column = (await chart.locator(".slot-hit").nth(index).boundingBox())!;
      const image = await page.screenshot({
        clip: {
          x: Math.round(column.x + column.width / 2) - 10,
          y: Math.floor(large.y + large.height) - 2,
          width: 20,
          height: 2,
        },
      });
      return page.evaluate(
        async (source) => {
          const picture = new Image();
          picture.src = source;
          await picture.decode();
          const canvas = document.createElement("canvas");
          canvas.width = picture.width;
          canvas.height = picture.height;
          const context = canvas.getContext("2d")!;
          context.drawImage(picture, 0, 0);
          return Array.from(context.getImageData(0, 0, canvas.width, canvas.height).data);
        },
        `data:image/png;base64,${image.toString("base64")}`,
      );
    };
    const [largeDay, smallDay, emptyDay] = [
      await baseline(0),
      await baseline(1),
      await baseline(2),
    ];
    // How far the most different pixel is from the same pixel of the empty day.
    const contrast = (pixels: number[]) =>
      Math.max(...pixels.map((channel, i) => Math.abs(channel - emptyDay[i]!)));
    // Four project colors share two pixels, so they blend to a paler color than
    // a full segment. A hidden bar leaves about a tenth of the full contrast.
    expect(contrast(smallDay)).toBeGreaterThan(contrast(largeDay) / 3);
  });
});

test.describe("Usage filter chips", () => {
  const agents = [
    { name: "claude", session_count: 9 },
    { name: "antigravity-cli", session_count: 4 },
  ];

  test("all four filters span the toolbar on phones", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto("/usage");
    const toolbar = page.locator(".usage-toolbar .toolbar-controls");
    const buttons = toolbar.locator(".kit-filter-dropdown__btn, .branch-picker-trigger");
    await expect(buttons).toHaveCount(4);
    const bounds = (await toolbar.boundingBox())!;
    for (const button of await buttons.all()) {
      const box = (await button.boundingBox())!;
      expect(box.x).toBeCloseTo(bounds.x);
      expect(box.width).toBeCloseTo(bounds.width);
    }
  });

  test("the Agent chip is as wide as its widest item and keeps that width", async ({ page }) => {
    await page.route("**/api/v1/agents*", (route) => route.fulfill({ json: { agents } }));
    await page.goto("/usage");
    const button = page.locator('.kit-filter-dropdown__btn[aria-label^="Agent:"]');
    await expect(button).toBeVisible();
    const width = () => button.evaluate((el) => el.getBoundingClientRect().width);

    await button.click();
    const panel = page.locator(".kit-filter-dropdown__panel");
    await expect(panel.getByText("antigravity-cli")).toBeVisible();
    const before = await width();
    // The list fits its items: no 200px floor beyond the chip's own width.
    const panelWidth = (await panel.boundingBox())!.width;
    expect(panelWidth).toBeGreaterThanOrEqual(before - 1);
    expect(panelWidth).toBeLessThanOrEqual(before + 80);

    // Leaving only the longest agent selected shows its whole name
    // without resizing the chip.
    await panel.getByRole("button", { name: "Deselect all" }).click();
    await panel.getByText("antigravity-cli").click();
    await page.keyboard.press("Escape");
    await expect(button).toContainText("antigravity-cli");
    expect(Math.abs((await width()) - before)).toBeLessThanOrEqual(0.5);
    const clipped = await button
      .locator(".kit-filter-dropdown__trigger-label")
      .evaluate((el) => el.scrollWidth > el.clientWidth);
    expect(clipped).toBe(false);
  });

  test("each chip fits its widest label and left-aligns its text", async ({ page }) => {
    await page.route("**/api/v1/agents*", (route) => route.fulfill({ json: { agents } }));
    await page.goto("/usage");
    const chips = page.locator(".usage-toolbar .filter-chip-dropdown");
    await expect(chips).toHaveCount(3);
    await expect(page.locator('.kit-filter-dropdown__btn[aria-label^="Agent:"]')).toBeVisible();

    const measured = await chips.evaluateAll((wrappers) =>
      wrappers.map((wrapper) => {
        const button = wrapper.querySelector(".kit-filter-dropdown__btn")!;
        const label = button.querySelector(".kit-filter-dropdown__trigger-label")!;
        const widest = Math.max(
          ...[...wrapper.querySelectorAll(".sizer > span")].map((span) => {
            const range = document.createRange();
            range.selectNodeContents(span);
            return range.getBoundingClientRect().width;
          }),
        );
        const text = document.createRange();
        text.selectNodeContents(label);
        return {
          name: button.getAttribute("aria-label"),
          width: button.getBoundingClientRect().width,
          widest,
          textGap: text.getBoundingClientRect().left - label.getBoundingClientRect().left,
        };
      }),
    );
    // Chrome beside the label: 10px padding each side, 1px borders, the
    // 5px gap, and the 12px chevron.
    const chrome = 20 + 2 + 5 + 12;
    for (const chip of measured) {
      expect(chip.width, chip.name!).toBeLessThanOrEqual(chip.widest + chrome + 1);
      expect(chip.width, chip.name!).toBeGreaterThanOrEqual(chip.widest + chrome - 2);
      expect(chip.textGap, chip.name!).toBeLessThanOrEqual(1);
    }
  });
});
