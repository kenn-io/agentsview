import { test, expect, type Locator } from "@playwright/test";
import {
  expectControlsBelow,
  expectReadableError,
  failGenerationOnPhone,
} from "./helpers/insight-error";
import { measureRows } from "./helpers/row-fit";

test("keeps the concurrency overlay selector inside its chart card", async ({ page }) => {
  await page.setViewportSize({ width: 2048, height: 768 });
  await page.goto("/activity");

  const chartCard = page.locator(".chart-panel").first();
  const overlaySelector = chartCard.locator(".overlay-toggle .kit-typeahead__trigger");
  await expect(overlaySelector).toBeVisible();

  const [cardBox, selectorBox] = await Promise.all([
    chartCard.boundingBox(),
    overlaySelector.boundingBox(),
  ]);
  expect(cardBox).not.toBeNull();
  expect(selectorBox).not.toBeNull();
  expect(selectorBox!.x + selectorBox!.width).toBeLessThanOrEqual(cardBox!.x + cardBox!.width);
});

test("switches message metrics by keyboard and fits narrow chart cards", async ({ page }) => {
  // This seeded day includes 750 user messages from the two large sessions.
  const response = await page.request.get("/api/v1/sessions/test-session-xlarge-5500");
  expect(response.ok()).toBe(true);
  const session = await response.json();
  const date = new Date(session.started_at).toISOString().slice(0, 10);
  await page.goto(`/activity?preset=day&date=${date}&timezone=UTC`);
  const chart = page.locator(".timeline");
  const user = chart.getByRole("radio", { name: "User messages", exact: true });
  await user.click();
  await expect(user).toBeChecked();
  await expect(chart.locator(".chart-peak")).toHaveText("750 total");
  await expect(chart.locator(".concurrency-seg.user_messages").first()).toBeVisible();
  await user.press("ArrowRight");
  await expect(chart.getByRole("radio", { name: "Assistant messages", exact: true })).toBeChecked();
  await expect(chart.locator(".concurrency-seg.assistant_messages").first()).toBeVisible();

  for (const locale of ["en", "fr", "ja"]) {
    await page.evaluate((value) => localStorage.setItem("agentsview-locale", value), locale);
    await page.reload();
    await page.setViewportSize({ width: 320, height: 844 });
    const control = chart.getByRole("radiogroup");
    await expect(control).toBeVisible();
    const cardBox = await chart.boundingBox();
    const controlBox = await control.boundingBox();
    expect(controlBox!.x + controlBox!.width).toBeLessThanOrEqual(cardBox!.x + cardBox!.width);
  }
});

test("sorts the sessions table repeatedly without moving its columns", async ({ page }) => {
  // A sort loads a different set of rows. Give the model-sorted rows a long
  // model name, which an automatically sized table would widen its column for.
  await page.route("**/api/v1/activity/report/*/sessions?*", async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    if (new URL(route.request().url()).searchParams.get("sort") === "model") {
      body.sessions[0].primary_model = "a-very-long-model-name-".repeat(4);
      body.sessions[0].models = [body.sessions[0].primary_model];
    }
    await route.fulfill({ response, json: body });
  });
  // The fixture dates its sessions within the 30 days before it was built.
  const day = (offset: number) =>
    new Date(Date.now() + offset * 86_400_000).toISOString().slice(0, 10);
  await page.goto(`/activity?preset=custom&from=${day(-45)}&to=${day(1)}`);
  const table = page.locator(".sessions-table table");
  await expect(table.locator("tbody tr").first()).toBeVisible();
  const headers = table.locator("thead th");
  const widths = () =>
    headers.evaluateAll((cells) => cells.map((cell) => cell.getBoundingClientRect().width));
  const initialWidths = await widths();

  const clicks: [string, "ascending" | "descending"][] = [
    ["Session", "ascending"],
    ["Session", "descending"],
    ["Model", "ascending"],
    ["Cost", "descending"],
    ["Cost", "ascending"],
    ["Window", "descending"],
    ["Agent-min", "descending"],
  ];
  for (const [label, direction] of clicks) {
    const header = headers.filter({ hasText: label });
    await header.getByRole("button").click();
    await expect(header).toHaveAttribute("aria-sort", direction);
    await expect(table.locator("thead th[aria-sort]")).toHaveCount(1);
    expect(await widths()).toEqual(initialWidths);
  }
});

test("shows the whole Sessions breakdown in narrow summary cards", async ({ page }) => {
  const response = await page.request.get("/api/v1/sessions/test-session-xlarge-5500");
  expect(response.ok()).toBe(true);
  const session = await response.json();
  const date = new Date(session.started_at).toISOString().slice(0, 10);
  // A large mixed breakdown, as on a busy day; the fixture day has none.
  await page.route("**/api/v1/activity/report?*", async (route) => {
    // Ask for the plain JSON form; the page reads either form.
    const upstream = await route.fetch({ headers: { accept: "application/json" } });
    const report = await upstream.json();
    Object.assign(report.totals, {
      sessions: 857,
      interactive_sessions: 95,
      subagent_sessions: 79,
      automated_sessions: 683,
    });
    await route.fulfill({ response: upstream, json: report });
  });
  // Seven cards share this width, so the breakdown cannot fit on one line.
  await page.setViewportSize({ width: 900, height: 800 });
  await page.goto(`/activity?preset=day&date=${date}&timezone=UTC`);

  const sessions = page.locator(".summary-cards .stat-card").filter({ hasText: "Sessions" });
  const sub = sessions.locator(".card-sub");
  await expect(sub).toHaveText("95 interactive / 79 subagents / 683 automated");
  const box = await sub.evaluate((el) => ({
    clientHeight: el.clientHeight,
    scrollHeight: el.scrollHeight,
    clientWidth: el.clientWidth,
    scrollWidth: el.scrollWidth,
  }));
  expect(box.scrollWidth).toBeLessThanOrEqual(box.clientWidth);
  expect(box.scrollHeight).toBeLessThanOrEqual(box.clientHeight);

  // Cards on one line of the wrapped row share a height whatever their
  // sublabels hold.
  const boxes = await page.locator(".summary-cards .stat-card").evaluateAll((cards) =>
    cards.map((card) => {
      const { top, height } = card.getBoundingClientRect();
      return { top: Math.round(top), height: Math.round(height) };
    }),
  );
  const sessionsTop = Math.round((await sessions.boundingBox())!.y);
  const line = boxes.filter((box) => box.top === sessionsTop);
  expect(line.length).toBeGreaterThan(1);
  expect(new Set(line.map((box) => box.height)).size).toBe(1);
});

// Open, the search box and list share one width that covers the chip, no
// wider than the chip or the widest row needs.
async function expectOpenOverChip(chip: Locator, closed: { x: number; width: number }) {
  const input = (await chip.locator(".kit-typeahead__input").boundingBox())!;
  const list = chip.page().locator(".kit-typeahead__panel");
  const panel = (await list.boundingBox())!;
  const rows = await measureRows(list.locator(".kit-typeahead__option"));
  // A row's side padding, then the list's padding and border.
  const widestRow = Math.max(...rows.map((row) => row.width)) + 16 + 6;
  expect(input.x).toBeLessThanOrEqual(closed.x + 0.5);
  expect(input.x + input.width).toBeGreaterThan(closed.x);
  expect(input.width).toBeGreaterThanOrEqual(closed.width - 0.5);
  expect(input.width).toBeLessThanOrEqual(Math.max(closed.width, widestRow) + 2);
  expect(Math.abs(panel.width - input.width)).toBeLessThanOrEqual(1);
  expect(Math.abs(panel.x - input.x)).toBeLessThanOrEqual(1);
}

const isClipped = (label: Locator) => label.evaluate((el) => el.scrollWidth > el.clientWidth);

for (const route of ["/activity", "/quality"]) {
  test(`keeps each ${route} filter chip one width whatever is picked`, async ({ page }) => {
    await page.goto(route);
    const chips = page.locator(".filter-chip");
    await expect(chips.first()).toBeVisible();
    const count = await chips.count();
    expect(count).toBeGreaterThan(1);
    const panel = page.locator(".kit-typeahead__panel");
    const options = panel.locator(".kit-typeahead__option:not(.kit-typeahead__option--group)");
    const positions = () =>
      chips.evaluateAll((els) => els.map((el) => el.getBoundingClientRect().x));

    for (let i = 0; i < count; i++) {
      const chip = chips.nth(i);
      const trigger = chip.locator(".kit-typeahead__trigger");
      const label = chip.locator(".kit-typeahead__value-label");
      const closed = (await trigger.boundingBox())!;
      const name = (await label.textContent())!;
      const before = await positions();

      await trigger.click();
      await expect(panel).toBeVisible();
      await expectOpenOverChip(chip, closed);
      expect(await positions()).toEqual(before);
      const optionCount = await options.count();
      expect(optionCount).toBeGreaterThan(1);
      // A pick reads as its row does, less any count, unless it has its own
      // chip text.
      const picks = (await options.locator(".kit-typeahead__option-label").allTextContents()).map(
        (row) => {
          const text = row.trim();
          return text === "Both" ? "Incl. automated" : text.replace(/ \([\d.,]+[kKM]?\)$/, "");
        },
      );
      // Every list row, label and count, fits the list without clipping.
      const rows = await measureRows(options);
      expect(rows.filter((row) => row.clipped)).toEqual([]);
      await page.keyboard.press("Escape");
      await expect(panel).toBeHidden();

      // Choosing any item shows it whole and leaves the chip's width alone.
      for (let j = 0; j < optionCount; j++) {
        await trigger.click();
        await options.nth(j).click();
        await expect(panel).toBeHidden();
        expect(Math.abs((await trigger.boundingBox())!.width - closed.width)).toBeLessThanOrEqual(
          0.5,
        );
        // The first item clears the filter and leaves the chip's name; any
        // other shows alone.
        await expect(label).toHaveText(j === 0 ? name : picks[j]!);
        expect(await isClipped(label)).toBe(false);
      }
    }
  });
}

test("shows the longest project name whole without resizing its chip", async ({ page }) => {
  const long = "an-unusually-long-project-name-from-a-deeply-nested-monorepo";
  await page.route("**/api/v1/projects*", (route) =>
    route.fulfill({
      json: {
        projects: [
          { name: "docs", session_count: 1234 },
          { name: "web", session_count: 567 },
          { name: long, session_count: 2 },
          { name: "Project explorer", session_count: 1 },
        ],
      },
    }),
  );
  await page.goto("/activity");
  const chip = page.locator(".filter-chip").first();
  const trigger = chip.locator(".kit-typeahead__trigger");
  await expect(trigger).toBeVisible();
  const closed = (await trigger.boundingBox())!;
  const label = chip.locator(".kit-typeahead__value-label");
  await expect(label).toHaveText("Project");

  const panel = page.locator(".kit-typeahead__panel");
  await trigger.click();
  await panel.locator(".kit-typeahead__option", { hasText: long }).click();
  await expect(panel).toBeHidden();
  await expect(label).toHaveText(long);
  expect(await isClipped(label)).toBe(false);
  expect(Math.abs((await trigger.boundingBox())!.width - closed.width)).toBeLessThanOrEqual(0.5);
  await expect(trigger).toHaveAttribute("aria-label", `Project: ${long}`);

  await trigger.click();
  await expect(panel).toBeVisible();
  await expectOpenOverChip(chip, closed);
  const rows = await measureRows(panel.locator(".kit-typeahead__option"));
  expect(rows.filter((row) => row.clipped)).toEqual([]);

  // A value that contains the chip's name still shows exactly.
  await panel.locator(".kit-typeahead__option", { hasText: "Project explorer" }).click();
  await expect(label).toHaveText("Project explorer");
});

test("shows a long insight error above its controls", async ({ page }) => {
  await failGenerationOnPhone(page);
  await page.goto("/activity");
  await page.getByRole("button", { name: "Generate", exact: true }).click();

  await expectReadableError(page.locator(".state.error > span"));
  const retry = page.locator(".state.error").getByRole("button", { name: "Retry" });
  await retry.scrollIntoViewIfNeeded();
  const box = (await retry.boundingBox())!;
  expect(box.x + box.width).toBeLessThanOrEqual(390);
  await expectControlsBelow(page, page.locator(".state.error > span"));
});
