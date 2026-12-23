import { test, expect, Page, Locator } from '@playwright/test';
import { join } from 'path';
import { existsSync, readFileSync } from 'fs';

const DIR = process.env.SCREENSHOT_DIR;
const manifestPath = process.env.SCREENSHOT_MANIFEST;
if (!DIR || !manifestPath || !process.env.SCREENSHOT_NOW) {
  throw new Error('Capture requires an output directory, corpus manifest, and clock');
}
const CORPUS = JSON.parse(readFileSync(manifestPath, 'utf8'));
const CAPTURE_NOW = new Date(process.env.SCREENSHOT_NOW);
if (!Number.isFinite(CAPTURE_NOW.getTime())) throw new Error('Invalid capture clock');
const FULL = { width: 1440, height: 900 };
// Query latency is measured with performance.now(), independently of the fixed clock.
// Overlay scrollbars fade out 900ms after programmatic scrolls (such as revealing
// the active session in the sidebar), and focused inputs blink their text caret
// independently of CSS animations, so hide both for reproducible captures.
const CAPTURE_STYLE = `
  *, *::before, *::after { caret-color: transparent !important; }
  .session-id, .kit-refresh-control__text, .kit-scrollbar { visibility: hidden !important; }
`;
const PG_BASE_URL = process.env.PG_BASE_URL || '';

// API requests each page has in flight. Event streams stay open and are not counted.
const inFlight = new WeakMap<Page, Set<object>>();

test.beforeEach(async ({ page }) => {
  await page.clock.setFixedTime(CAPTURE_NOW);
  const requests = new Set<object>();
  inFlight.set(page, requests);
  page.on('request', (request) => {
    if (!new URL(request.url()).pathname.startsWith('/api/')) return;
    if (request.resourceType() === 'eventsource') return;
    if ((request.headers().accept || '').includes('text/event-stream')) return;
    requests.add(request);
  });
  const done = (request: object) => requests.delete(request);
  page.on('requestfinished', done);
  page.on('requestfailed', done);
});

// Wait until the page has had no API request in flight for longer than the
// 300ms live-refresh debounce, any visible sidebar has finished loading and
// hydrating its visible rows, async syntax highlighting and images have
// finished loading, and fonts plus two rendered frames have painted.
// Every screenshot waits for this, because captures run in parallel and a busy
// server answers more slowly.
async function settle(page: Page) {
  const requests = inFlight.get(page)!;
  const sidebar = page.locator('.session-list-scroll');
  let quietSince = Date.now();
  for (;;) {
    if (requests.size > 0) {
      quietSince = Date.now();
    } else if (Date.now() - quietSince >= 350) {
      const [sidebarPending, asyncPending] = await Promise.all([
        sidebar.evaluateAll((nodes) =>
          nodes.some(
            (el) =>
              el.getBoundingClientRect().height > 0 &&
              (el.getAttribute('data-sidebar-loaded') !== 'true' ||
                el.getAttribute('data-visible-hydrated') !== 'true')
          )
        ),
        page.evaluate(() => {
          const highlightPending = Number(document.documentElement.dataset.highlightPending || '0');
          if (highlightPending > 0) return true;
          return Array.from(document.images).some((img) => !img.complete);
        }),
      ]);
      if (!sidebarPending && !asyncPending && requests.size === 0) break;
      quietSince = Date.now();
    }
    await new Promise((resolve) => setTimeout(resolve, 25));
  }
  await page.evaluate(async () => {
    await document.fonts.ready;
    await Promise.all(
      Array.from(document.images)
        .filter((img) => img.naturalWidth > 0)
        .map((img) => img.decode().catch(() => {}))
    );
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  });
}

async function snap(page: Page, name: string) {
  await settle(page);
  await page.screenshot({
    animations: 'disabled',
    style: CAPTURE_STYLE,
    path: join(DIR, `${name}.png`),
    type: 'png',
  });
}

async function snapClip(
  page: Page,
  name: string,
  clip: { x: number; y: number; width: number; height: number }
) {
  await settle(page);
  await page.screenshot({
    animations: 'disabled',
    style: CAPTURE_STYLE,
    path: join(DIR, `${name}.png`),
    type: 'png',
    clip,
  });
}

// Height by which the element exceeds the scrolling area that shows it. An
// element screenshot past that area picks up fixed footers and blank space.
async function overflowHeight(loc: Locator): Promise<number> {
  return loc.evaluate((el) => {
    let area = el.parentElement;
    while (area && !/(auto|scroll)/.test(getComputedStyle(area).overflowY)) {
      area = area.parentElement;
    }
    const visible = area ? area.clientHeight : window.innerHeight;
    return Math.ceil(el.getBoundingClientRect().height - visible);
  });
}

async function snapEl(loc: Locator, name: string) {
  const page = loc.page();
  await settle(page);
  const size = page.viewportSize();
  const overflow = size ? await overflowHeight(loc) : 0;
  if (size && overflow > 0) {
    await page.setViewportSize({ ...size, height: size.height + overflow });
  }
  try {
    await loc.screenshot({
      animations: 'disabled',
      style: CAPTURE_STYLE,
      path: join(DIR, `${name}.png`),
      type: 'png',
    });
  } finally {
    if (size && overflow > 0) await page.setViewportSize(size);
  }
}

async function snapRange(
  page: Page,
  first: Locator,
  last: Locator,
  name: string
) {
  await settle(page);
  const firstBox = await first.boundingBox();
  const lastBox = await last.boundingBox();
  if (!firstBox || !lastBox) {
    throw new Error(`cannot resolve screenshot bounds for ${name}`);
  }
  const x = Math.min(firstBox.x, lastBox.x);
  const right = Math.max(
    firstBox.x + firstBox.width,
    lastBox.x + lastBox.width
  );
  await page.screenshot({
    animations: 'disabled',
    style: CAPTURE_STYLE,
    path: join(DIR, `${name}.png`),
    type: 'png',
    clip: {
      x,
      y: firstBox.y,
      width: right - x,
      height: lastBox.y + lastBox.height - firstBox.y,
    },
  });
}

async function waitForApp(page: Page) {
  await page.goto('/');
  await page.waitForSelector('.session-item', {
    timeout: 15_000,
  });
  await settle(page);
}

async function setDateRange1Y(page: Page) {
  const btn = page.locator('.preset-btn', { hasText: '1y' });
  if (await btn.count() > 0) {
    await btn.click();
    await expect(page.locator('.analytics-content')).toHaveAttribute('aria-busy', 'false');
    await settle(page);
  }
}

async function waitForSidebarReady(page: Page) {
  const sidebar = page.locator('.session-list-scroll');
  await expect(sidebar).toHaveAttribute('data-sidebar-loaded', 'true', { timeout: 15_000 });
  await expect(sidebar).toHaveAttribute('data-visible-hydrated', 'true', { timeout: 15_000 });
  await expect(page.locator('.session-list-header .loading-indicator')).toBeHidden({
    timeout: 15_000,
  });
}

async function openSessionView(
  page: Page,
  sessionId: string,
  options: { query?: string; waitForUsage?: boolean } = {}
) {
  const query = options.query ? `?${options.query}` : '';
  await page.goto(`/sessions/${encodeURIComponent(sessionId)}${query}`);
  const list = page.locator('.message-list-scroll');
  await expect(list).toHaveAttribute('data-messages-session-id', sessionId, { timeout: 15_000 });
  await expect(list).toHaveAttribute('data-loaded', 'true', { timeout: 15_000 });
  await expect(page.locator('.message').first()).toBeVisible({ timeout: 15_000 });
  if (options.waitForUsage !== false) {
    await expect(page.locator('.session-breadcrumb')).toHaveAttribute(
      'data-usage-loaded',
      'true',
      { timeout: 15_000 }
    );
  }
  await waitForSidebarReady(page);
  await expect(page.locator('.session-item.active')).toBeVisible({ timeout: 15_000 });
  await settle(page);
}

async function selectFirstSession(page: Page) {
  const first = page.locator('.session-item').first();
  const id = await first.getAttribute('data-session-id');
  await first.click();
  const list = page.locator('.message-list-scroll');
  if (id) {
    await expect(list).toHaveAttribute('data-messages-session-id', id, { timeout: 10_000 });
  }
  await expect(list).toHaveAttribute('data-loaded', 'true', { timeout: 10_000 });
  await expect(page.locator('.message').first()).toBeVisible({ timeout: 10_000 });
  await expect(page.locator('.session-breadcrumb')).toHaveAttribute(
    'data-usage-loaded',
    'true',
    { timeout: 10_000 }
  );
  await settle(page);
}

// Sessions holding only hook output appear in the sidebar but render
// no messages, so a scan skips them instead of failing. Waiting for the
// clicked session's transcript to load, rather than for a timeout,
// keeps both capture passes choosing the same session.
async function openSessionWithMessages(item: Locator): Promise<boolean> {
  const page = item.page();
  const id = await item.getAttribute('data-session-id');
  if (!id) throw new Error('session item has no id');
  await item.click();
  const list = page.locator('.message-list-scroll');
  await expect(list).toHaveAttribute('data-messages-session-id', id, { timeout: 10_000 });
  await expect(list).toHaveAttribute('data-loaded', 'true', { timeout: 10_000 });
  await settle(page);
  return (await page.locator('.message').count()) > 0;
}

async function selectRichSession(page: Page) {
  await openSessionView(page, CORPUS.targets.rich.session_id);
}

// ── Dashboard / Analytics ───────────────────────────────

test.describe('Dashboard', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    const rangePicker = page.locator('.analytics-toolbar .kit-date-range-picker__trigger');
    await rangePicker.click();
    await page.getByRole('dialog', { name: 'Select date range' })
      .getByRole('button', { name: '90d', exact: true }).click();
    await page.keyboard.press('Escape');
    await expect(rangePicker).toHaveText('Last 90 days');
    await expect(page.locator('.analytics-content')).toHaveAttribute('aria-busy', 'false');
    await settle(page);
  });

  test('full dashboard', async ({ page }) => {
    await snap(page, 'dashboard');
  });

  test('summary cards', async ({ page }) => {
    const el = page.locator('.summary-cards');
    if (await el.count() > 0) {
      await snapEl(el, 'summary-cards');
    }
  });

  test('outcome totals with pull requests', async ({ page }) => {
    // Illustrative totals: archived checkout paths are absent in the capture
    // container. Keep GitHub lookup on demand and fulfill it without contacting GitHub.
    await page.route('**/api/v1/settings', async (route) => {
      const response = await route.fetch();
      await route.fulfill({
        response,
        json: { ...await response.json(), github_configured: true },
      });
    });
    let pullRequestLookups = 0;
    await page.route('**/api/v1/session-stats?*', async (route) => {
      const url = new URL(route.request().url());
      if (url.searchParams.get('include_git_outcomes') !== 'true') {
        return route.continue();
      }
      const includePullRequests = url.searchParams.get('include_github_outcomes') === 'true';
      if (includePullRequests) pullRequestLookups++;
      url.searchParams.delete('include_git_outcomes');
      url.searchParams.delete('include_github_outcomes');
      const response = await route.fetch({ url: url.toString() });
      await route.fulfill({
        response,
        json: {
          ...await response.json(),
          outcome_stats: {
            repos_active: 1,
            commits: 42,
            loc_added: 3840,
            loc_removed: 1296,
            files_changed: 86,
            ...(includePullRequests ? { prs_opened: 9, prs_merged: 7 } : {}),
          },
        },
      });
    });
    await page.reload();
    await expect(page.locator('.analytics-content')).toHaveAttribute('aria-busy', 'false', {
      timeout: 15_000,
    });
    await settle(page);
    const panel = page.locator('.chart-panel:has(.outcome-container)');
    await panel.scrollIntoViewIfNeeded();
    await expect(panel.locator('.outcome-card')).toHaveCount(5);
    expect(pullRequestLookups).toBe(0);
    await panel.getByRole('button', { name: 'Include pull requests', exact: true }).click();
    await expect(panel.locator('.outcome-card')).toHaveCount(7);
    await expect(panel.locator('.outcome-card', { hasText: 'Pull requests opened' })).toContainText('9');
    await expect(panel.locator('.outcome-card', { hasText: 'Pull requests merged' })).toContainText('7');
    expect(pullRequestLookups).toBe(1);
    await page.mouse.move(0, 0);
    await snapEl(panel, 'dashboard-outcomes');
  });

  test('date range and toolbar', async ({ page }) => {
    const el = page.locator('.analytics-toolbar');
    if (await el.count() > 0) {
      await snapEl(el, 'date-range');
    }
  });

  test('activity heatmap', async ({ page }) => {
    const heatmap = page.locator('.heatmap-container');
    if (await heatmap.count() > 0) {
      // Wait for SVG cells to render
      await page.waitForSelector('.heatmap-cell', {
        timeout: 10_000,
      });
      await page.waitForTimeout(500);
      await snapEl(heatmap, 'heatmap');
    }
  });

  test('heatmap click-to-filter', async ({ page }) => {
    // Click a cell with data (has .clickable class)
    const clickable = page.locator('.heatmap-cell.clickable');
    if (await clickable.count() > 0) {
      await clickable.first().click();
      await page.mouse.move(0, 0);
      await expect(page.locator('.analytics-content')).toHaveAttribute('aria-busy', 'false', {
        timeout: 15_000,
      });
      await snap(page, 'heatmap-filtered');
      // Click again to deselect
      const selected = page.locator('.heatmap-cell.selected');
      if (await selected.count() > 0) {
        await selected.first().click();
        await page.waitForTimeout(500);
      }
    }
  });

  test('hour of week heatmap', async ({ page }) => {
    const heatmap = page.locator('.how-container');
    await expect(heatmap.locator('.how-chart')).toBeVisible();
    await snapEl(heatmap, 'hour-of-week');
  });

  test('activity timeline', async ({ page }) => {
    const timeline = page.locator('.timeline-container');
    if (await timeline.count() > 0) {
      await timeline.scrollIntoViewIfNeeded();
      await timeline.locator('.timeline-chart').waitFor({
        timeout: 10_000,
      });
      await page.waitForTimeout(500);
      await snapEl(timeline, 'activity-timeline');
    }
  });

  test('analytics message roles in percent view', async ({ page }) => {
    const timeline = page.locator('.timeline-container');
    await timeline.scrollIntoViewIfNeeded();
    await timeline.getByRole('button', { name: 'Messages', exact: true }).click();
    await timeline.getByRole('button', { name: 'Percent', exact: true }).click();
    await expect(timeline.locator('.bar-user:not(.empty)').first()).toBeVisible();
    await expect(timeline.locator('.bar-assistant:not(.empty)').first()).toBeVisible();
    await expect(timeline.locator('.scale-toggle .active')).toHaveText('Percent');
    await snapEl(timeline, 'analytics-message-roles');
  });

  test('top sessions', async ({ page }) => {
    // Scroll down to find top sessions
    const content = page.locator('.analytics-content');
    await content.evaluate(
      (el) => el.scrollTo(0, el.scrollHeight / 3)
    );
    await page.waitForTimeout(500);

    const panels = page.locator('.chart-panel');
    const count = await panels.count();
    for (let i = 0; i < count; i++) {
      const text = await panels.nth(i).textContent();
      if (text && text.includes('Top')) {
        await panels.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(300);
        await snapEl(panels.nth(i), 'top-sessions');
        break;
      }
    }
  });

  test('project breakdown', async ({ page }) => {
    const content = page.locator('.analytics-content');
    await content.evaluate(
      (el) => el.scrollTo(0, el.scrollHeight / 3)
    );
    await page.waitForTimeout(500);

    const panels = page.locator('.chart-panel');
    const count = await panels.count();
    for (let i = 0; i < count; i++) {
      const text = await panels.nth(i).textContent();
      if (text && text.includes('Project')) {
        await panels.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(300);
        await snapEl(panels.nth(i), 'project-breakdown');
        break;
      }
    }
  });

  test('session shape', async ({ page }) => {
    const content = page.locator('.analytics-content');
    await content.evaluate(
      (el) => el.scrollTo(0, el.scrollHeight / 2)
    );
    await page.waitForTimeout(500);

    const panel = page.locator('.chart-panel').filter({
      has: page.locator('.shape-header'),
    });
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(300);
    await snapRange(
      page,
      panel.locator('.shape-header'),
      panel.locator('.shape-footer'),
      'session-shape'
    );
  });

  test('tool usage', async ({ page }) => {
    const content = page.locator('.analytics-content');
    await content.evaluate(
      (el) => el.scrollTo(0, (el.scrollHeight * 2) / 3)
    );
    await page.waitForTimeout(500);

    const panels = page.locator('.chart-panel');
    const count = await panels.count();
    for (let i = 0; i < count; i++) {
      const text = await panels.nth(i).textContent();
      if (text && text.includes('Tool')) {
        await panels.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(300);
        await snapEl(panels.nth(i), 'tool-usage');
        break;
      }
    }
  });

  test('top skills', async ({ page }) => {
    const panel = page.locator('.chart-panel:has(.skills-container)');
    await expect(panel).toBeVisible({ timeout: 10_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'top-skills');
  });

  test('tool rate evidence', async ({ page }) => {
    await page.setViewportSize({ width: FULL.width, height: 1800 });
    const panel = page.locator('.chart-panel:has(.tool-container)');
    const rate = panel.getByRole('button', { name: /(?:Empty|Repeat|Recovery) rate:/ }).first();
    await rate.scrollIntoViewIfNeeded();
    await rate.click();
    const evidence = panel.locator('.evidence-row');
    await expect(evidence.first()).toBeVisible();
    const lastExample = evidence.nth(Math.min(2, await evidence.count() - 1));
    await panel.scrollIntoViewIfNeeded();
    await page.mouse.move(0, 0);
    await snapRange(page, panel, lastExample, 'tool-rate-evidence');
  });

  test('skill usage over time', async ({ page }) => {
    const panel = page.locator('.chart-panel:has(.trend-container)');
    await expect(panel).toBeVisible({ timeout: 10_000 });
    await panel.scrollIntoViewIfNeeded();
    await expect(
      panel.getByRole('heading', { name: 'Skill Usage Over Time' })
    ).toBeVisible();
    await expect(panel.locator('.chart-svg')).toBeVisible();
    await page.waitForTimeout(500);
    await snapEl(panel, 'skill-trends');
  });

  test('velocity metrics', async ({ page }) => {
    const content = page.locator('.analytics-content');
    await content.evaluate(
      (el) => el.scrollTo(0, (el.scrollHeight * 3) / 4)
    );
    await page.waitForTimeout(500);

    const panels = page.locator('.chart-panel');
    const count = await panels.count();
    for (let i = 0; i < count; i++) {
      const text = await panels.nth(i).textContent();
      if (text && text.includes('Velocity')) {
        await panels.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(300);
        await snapEl(panels.nth(i), 'velocity');
        break;
      }
    }
  });

  test('agent comparison', async ({ page }) => {
    const content = page.locator('.analytics-content');
    await content.evaluate(
      (el) => el.scrollTo(0, el.scrollHeight)
    );
    await page.waitForTimeout(500);

    const panel = page.locator('.chart-panel').filter({
      hasText: 'Agent comparison',
    });
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(300);
    await snapEl(panel, 'agent-comparison');
  });

  test('dashboard model filter', async ({ page }) => {
    // The dashboard toolbar Model dropdown reuses the shared
    // FilterDropdown (label "Model") in include mode. Open it and
    // include a Claude model so the screenshot shows the open
    // panel, the resulting "Model: <name>" trigger label, and the
    // active-filter chip the ActiveFilters row renders beneath it.
    const modelDropdown = page.locator(
      '.analytics-toolbar .kit-filter-dropdown',
      { hasText: 'Model' }
    );
    const trigger = modelDropdown.locator('.kit-filter-dropdown__btn');
    await expect(trigger).toBeVisible({ timeout: 5_000 });
    await trigger.click();
    await modelDropdown.locator('.kit-filter-dropdown__panel').waitFor(
      { state: 'visible', timeout: 5_000 }
    );

    // Totals count subagent sessions but the other panels show root
    // sessions only, so a model that only subagents use leaves them empty.
    // claude-opus-4-6 runs root sessions throughout the corpus window.
    const rows = modelDropdown.locator('.kit-filter-dropdown__item');
    await rows.filter({ hasText: 'claude-opus-4-6' }).click();
    await expect(page.locator('.analytics-content')).toHaveAttribute('aria-busy', 'false', {
      timeout: 15_000,
    });
    await snap(page, 'analytics-model-filter');

    // Clean up: clicking the "All models" row clears the filter.
    if (await rows.count() > 0) {
      await rows.first().click();
    }
    await page.keyboard.press('Escape');
  });
});

// ── Activity dashboard ───────────────────────────────────

test.describe('Activity dashboard', () => {
  async function navigateToActivity(page: Page, path = '/activity') {
    // Use the completed previous week. The current week's report is clamped
    // to the server's wall clock, independently of the browser's fixed clock.
    const date = new Intl.DateTimeFormat('en-CA', {
      timeZone: CORPUS.timezone,
    }).format(new Date(CAPTURE_NOW.getTime() - 7 * 86_400_000));
    await page.goto(`${path}${path.includes('?') ? '&' : '?'}date=${date}`);
    await page.waitForSelector('.activity-page', { timeout: 10_000 });
    await expect(
      page.locator('.activity-page .summary-cards .card').first()
    ).toBeVisible({ timeout: 15_000 });
    await expect(
      page.locator('.activity-page .timeline-svg')
    ).toBeVisible({ timeout: 15_000 });
    await settle(page);
  }

  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('daily activity page', async ({ page }) => {
    await navigateToActivity(page);
    await snap(page, 'activity-page');
  });

  test('weekly activity page', async ({ page }) => {
    await navigateToActivity(page, '/activity?preset=week');
    await snap(page, 'activity-week');
  });

  test('activity concurrency chart', async ({ page }) => {
    await navigateToActivity(page, '/activity?preset=week');
    const panel = page.locator('.activity-page .chart-panel:has(.timeline)');
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'activity-concurrency');
  });

  test('activity message frequency', async ({ page }) => {
    await navigateToActivity(page, '/activity?preset=week');
    const panel = page.locator('.activity-page .chart-panel:has(.timeline)');
    await panel.scrollIntoViewIfNeeded();
    await panel.getByRole('radio', { name: 'User messages', exact: true }).click();
    await expect(panel.locator('.concurrency-seg.user_messages').first()).toBeVisible();
    await panel.getByRole('radio', { name: 'Assistant messages', exact: true }).click();
    await expect(panel.locator('.concurrency-seg.assistant_messages').first()).toBeVisible();
    await expect(panel.getByRole('radio', { name: 'Assistant messages', exact: true })).toBeChecked();
    await snapEl(panel, 'activity-message-frequency');
  });

  test('activity sessions table', async ({ page }) => {
    await navigateToActivity(page, '/activity?preset=week');
    const panel = page.locator(
      '.activity-page .chart-panel:has(.sessions-table)'
    );
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'activity-sessions');
  });

  test('activity breakdowns', async ({ page }) => {
    await navigateToActivity(page, '/activity?preset=week');
    const panel = page.locator('.activity-page .chart-panel:has(.breakdowns)');
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'activity-breakdowns');
  });

  test('activity insight', async ({ page }) => {
    // Use a fixed example instead of invoking an external agent CLI.
    await page.route('**/api/v1/insights?*', async (route) => {
      const params = new URL(route.request().url()).searchParams;
      await route.fulfill({ json: { insights: [{
        id: 1, type: 'daily_activity', project: null,
        date_from: params.get('date_from'),
        date_to: params.get('date_to'),
        agent: 'claude', model: 'claude-opus-4-1',
        content: '## Activity summary\n\nWork focused on AgentsView documentation and the roborev review engine.\n\n### What changed\n\n- Clarified setup instructions and refreshed the documentation screenshots.\n- Improved how review findings are grouped before they reach the reader.\n\n### Follow up\n\nReview the updated guides alongside the release notes before publishing.',
      }] } });
    });
    await navigateToActivity(page, '/activity?preset=week');
    const panel = page.locator(
      '.activity-page .chart-panel:has(.activity-insight)'
    );
    await expect(panel).toBeVisible({ timeout: 10_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await expect(panel.locator('.markdown-body')).toBeVisible();
    await snapEl(panel, 'activity-insight');
  });
});

// ── Data workspace ───────────────────────────────────────

test.describe('Data workspace', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await page.goto('/data');
    await expect(page.locator('.data-page')).toBeVisible({
      timeout: 10_000,
    });
    await expect(page.locator('.project-row').first()).toBeVisible({
      timeout: 10_000,
    });
  });

  test('project inventory', async ({ page }) => {
    await expect(page.locator('.summary-strip')).toContainText(
      'projects'
    );
    await snap(page, 'data-inventory');
  });

  test('selected project workspace', async ({ page }) => {
    // Match preview paths to the example folders shown by the mapping fixture.
    await page.route('**/api/v1/data/projects/*/sessions?*', async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      await route.fulfill({
        response,
        json: {
          ...body,
          sessions: body.sessions.map((session: { cwd: string }) => ({
            ...session,
            cwd: '/workspace/agentsview/main',
          })),
        },
      });
    });
    await page.route(
      '**/api/v1/data/project-reclassification/candidates?*',
      async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            candidates: [
              {
                id: 'agentsview-main',
                machine: 'dev-laptop',
                suggested_prefix: '/workspace/agentsview/main',
                evidence_kind: 'worktree_root',
                evidence_root: '/workspace/agentsview/main',
                contributing_sessions: 126,
                distinct_cwds: 4,
                available: true,
                examples: [
                  {
                    session_id: 'data-session-1',
                    cwd: '/workspace/agentsview/main',
                  },
                ],
              },
              {
                id: 'agentsview-release-docs',
                machine: 'dev-laptop',
                suggested_prefix: '/workspace/agentsview/release-docs',
                evidence_kind: 'worktree_root',
                evidence_root: '/workspace/agentsview/release-docs',
                contributing_sessions: 38,
                distinct_cwds: 2,
                available: true,
                examples: [
                  {
                    session_id: 'data-session-2',
                    cwd: '/workspace/agentsview/release-docs',
                  },
                ],
              },
              {
                id: 'agentsview-recall-browser',
                machine: 'dev-laptop',
                suggested_prefix: '/workspace/agentsview/recall-browser',
                evidence_kind: 'worktree_root',
                evidence_root: '/workspace/agentsview/recall-browser',
                contributing_sessions: 17,
                distinct_cwds: 1,
                available: true,
                examples: [
                  {
                    session_id: 'data-session-3',
                    cwd: '/workspace/agentsview/recall-browser',
                  },
                ],
              },
            ],
          }),
        });
      }
    );
    const agentsviewRow = page.locator('.project-row', {
      hasText: 'agentsview',
    }).first();
    await expect(agentsviewRow).toBeVisible();
    await agentsviewRow.click();
    await expect(page.locator('.pane-detail')).toBeVisible({
      timeout: 10_000,
    });
    await expect(
      page.getByText('Finding session folders…', { exact: true })
    ).toBeHidden({ timeout: 10_000 });
    await expect(page.locator('.project-session-previews .session-folder code')).toHaveText('/workspace/agentsview/main');
    await snap(page, 'data-workspace');
    await page.getByRole('radio', { name: 'All folders', exact: true }).click();
    await expect(
      page.getByRole('button', { name: 'Save 3 corrections' })
    ).toBeVisible();
    await snap(page, 'project-mapping-bulk');
  });
});

// ── Recall corpus browser ───────────────────────────────────

test.describe('Recall corpus browser', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    // Fixed corpus examples keep review states independent of local extraction jobs.
    await page.route('**/api/v1/recall/entries?*', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          entries: [
            {
              id: 'recall-docs-1',
              type: 'procedure',
              scope: 'project',
              status: 'accepted',
              review_state: 'human_reviewed',
              title: 'Verify docs against source behavior',
              body: 'Trace user-facing claims to implementation and tests before publishing release documentation.',
              trigger: 'When documenting a release.',
              uncertainty: 'Screenshots still require visual review.',
              project: 'agentsview',
              agent: 'claude',
              source_session_id: 'docs-session-1',
              source_run_id: 'release-docs-2026-08',
              extractor_method: 'reviewed_import',
              model: 'local-review-model',
              transferable: true,
              provenance_ok: true,
              created_at: '2026-08-01T16:00:00Z',
              updated_at: '2026-08-01T16:00:00Z',
              evidence: [
                {
                  id: 1,
                  entry_id: 'recall-docs-1',
                  session_id: 'docs-session-1',
                  message_start_ordinal: 12,
                  message_end_ordinal: 18,
                },
              ],
            },
            {
              id: 'recall-docs-2',
              type: 'warning',
              scope: 'global',
              status: 'accepted',
              review_state: 'unreviewed_auto',
              title: 'Keep artifact transport limits visible',
              body: 'Describe folder transport as an early workflow.',
              source_session_id: 'docs-session-2',
              transferable: false,
              provenance_ok: true,
              created_at: '2026-08-01T15:00:00Z',
              updated_at: '2026-08-01T15:00:00Z',
            },
          ],
          trusted_only: false,
          next_cursor: '',
        }),
      });
    });
    await page.route(
      '**/api/v1/recall/extraction/status',
      async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            configured: true,
            fingerprint: 'release-docs-2026-08',
            generations: [
              {
                fingerprint: 'release-docs-2026-08',
                state: 'active',
                model: 'local-review-model',
                segmenter: 'conversation-v1',
                created_at: '2026-08-01T14:00:00Z',
                updated_at: '2026-08-01T16:00:00Z',
              },
            ],
            source_runs: ['release-docs-2026-08'],
            stats: {
              pending: 3,
              partial: 1,
              done: 42,
              failed: 0,
              units_done: 128,
              units_total: 132,
              entries: 57,
            },
            eligible_backlog: 4,
          }),
        });
      }
    );

    await page.goto('/recall');
    await expect(page.locator('.recall-page')).toContainText('42 done');
  });

  test('corpus entries and extraction coverage', async ({ page }) => {
    const pageRoot = page.locator('.recall-page');
    await expect(pageRoot).toBeVisible({ timeout: 10_000 });
    await expect(pageRoot).toContainText(
      'Verify docs against source behavior'
    );
    await expect(pageRoot).toContainText('42 done');

    await page.getByRole('button', {
      name: 'Expand Verify docs against source behavior',
    }).click();
    await expect(pageRoot).toContainText(
      'Trace user-facing claims to implementation and tests'
    );
    await snap(page, 'recall-corpus');
  });

  test('recall pending and approved entries', async ({ page }) => {
    const pageRoot = page.locator('.recall-page');
    await page.getByRole('button', {
      name: 'Expand Keep artifact transport limits visible',
    }).click();
    await expect(pageRoot.getByRole('cell', { name: 'Human approved', exact: true })).toBeVisible();
    await expect(pageRoot.getByRole('cell', { name: 'Unreviewed automatic', exact: true })).toBeVisible();
    await expect(pageRoot.getByRole('button', { name: 'Approve', exact: true })).toBeEnabled();
    await expect(pageRoot.getByRole('button', { name: 'Archive', exact: true })).toBeEnabled();
    await snap(page, 'recall-review');
  });
});

// ── Session browser ─────────────────────────────────────────

test.describe('Session browser', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('session list', async ({ page }) => {
    const sidebar = page.locator('.sidebar');
    if (await sidebar.count() > 0) {
      await snapEl(sidebar, 'session-list');
    }
  });

  test('project filter', async ({ page }) => {
    // The project filter is a typeahead in the header. Open it and pick the
    // first real project (index 0 is the "All Projects" option).
    const trigger = page.locator(
      '.project-picker .kit-typeahead__trigger'
    ).first();
    await trigger.click();
    await page.waitForSelector(
      '.project-picker .kit-typeahead__option',
      { timeout: 5_000 }
    );
    const options = page.locator(
      '.project-picker .kit-typeahead__option'
    );
    if (await options.count() > 1) {
      await options.nth(1).click();
      await page.waitForTimeout(1000);
      await snap(page, 'session-filtered');
    }
  });

  test('session filter dropdown', async ({ page }) => {
    const filterBtn = page.locator('button.filter-btn');
    if (await filterBtn.count() > 0) {
      await filterBtn.click();
      await page.waitForTimeout(300);
      await page.getByRole('button', { name: '10', exact: true })
        .scrollIntoViewIfNeeded();
      await snap(page, 'session-filters');
    }
  });

  test('session filters active', async ({ page }) => {
    const filterBtn = page.locator('button.filter-btn');
    if (await filterBtn.count() > 0) {
      await filterBtn.click();
      await page.waitForTimeout(300);

      // Select "Min Prompts 10" filter
      const minPrompts = page.getByRole('button', {
        name: '10',
        exact: true,
      });
      if (await minPrompts.count() > 0) {
        await minPrompts.click();
        await page.waitForTimeout(300);
      }

      // Select an agent filter
      const agentBtn = page.locator(
        'button.agent-filter-btn'
      ).first();
      if (await agentBtn.count() > 0) {
        await agentBtn.click();
        await page.waitForTimeout(300);
      }

      await snap(page, 'session-filters-active');

      // Clean up
      const clear = page.locator('button.clear-filters-btn');
      if (await clear.count() > 0) await clear.click();
    }
  });

  test('label and pull request filters', async ({ page }) => {
    await page.locator('button.filter-btn').click();
    const label = page.getByRole('textbox', { name: 'Filter by label', exact: true });
    const pullRequest = page.getByRole('textbox', { name: 'Filter by pull request', exact: true });
    await label.fill('ticket=example');
    await pullRequest.fill('kenn-io/agentsview#2124');
    await pullRequest.scrollIntoViewIfNeeded();
    await expect(label).toBeVisible();
    await snap(page, 'session-label-filters');
  });

  // Starring writes to the server, so it runs after every parallel capture.
  test('starred session', { tag: '@serial' }, async ({ page }) => {
    // Star the first session using 's' key
    await selectFirstSession(page);
    await page.keyboard.press('s');
    await page.waitForTimeout(500);

    const sidebar = page.locator('.sidebar');
    if (await sidebar.count() > 0) {
      await snapEl(sidebar, 'starred-session');
    }

    // Unstar to clean up
    await page.keyboard.press('s');
  });

  test('group by agent', async ({ page }) => {
    // Find and click the group-by-agent toggle
    const groupBtn = page.locator(
      'button[title*="group"], button[title*="Group"]'
    );
    if (await groupBtn.count() > 0) {
      await groupBtn.click();
      await page.waitForTimeout(500);

      // Expand the first group
      const groupHeader = page.locator(
        '.agent-group-header'
      ).first();
      if (await groupHeader.count() > 0) {
        await groupHeader.click();
        await page.waitForTimeout(300);
      }

      const sidebar = page.locator('.sidebar');
      await snapEl(sidebar, 'group-by-agent');

      // Toggle off to clean up
      await groupBtn.click();
    }
  });
});

// ── Message viewer ──────────────────────────────────────

test.describe('Message viewer', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  async function findVisibleToolBlock(page: Page): Promise<Locator> {
    let tool = page.locator('.tool-block').first();
    if (await tool.count() > 0 && await tool.isVisible()) {
      return tool;
    }

    const rows = page.locator('.message, .virtual-row');
    const count = await rows.count();
    for (let i = 0; i < Math.min(count, 60); i++) {
      await rows.nth(i).scrollIntoViewIfNeeded();
      await page.waitForTimeout(150);
      tool = page.locator('.tool-block').first();
      if (await tool.count() > 0 && await tool.isVisible()) {
        return tool;
      }
    }

    throw new Error('no visible .tool-block found in selected session');
  }

  async function findVisibleToolBlockWithOutput(
    scope: Page | Locator
  ): Promise<Locator> {
    const tools = scope.locator('.tool-block');
    const toolCount = await tools.count();
    for (let i = 0; i < toolCount; i++) {
      const tool = tools.nth(i);
      if (!(await tool.isVisible())) continue;

      const header = tool.locator('.tool-header');
      const isExpanded =
        (await tool.locator('.tool-chevron.open').count()) > 0;
      if (!isExpanded && (await header.count()) > 0) {
        await header.click();
        await tool.page().waitForTimeout(100);
      }
      if (
        await tool.locator('.output-header').isVisible().catch(() => false)
      ) {
        return tool;
      }
    }

    throw new Error(
      'no visible .tool-block with output found in selected session'
    );
  }

  test('full message view', async ({ page }) => {
    await selectRichSession(page);
    await snap(page, 'message-viewer');
  });

  test('Codex desktop resume menu', async ({ page }) => {
    const response = await page.request.get('/api/v1/sessions?agent=codex&limit=200');
    const session = (await response.json()).sessions.find(
      (session: { id: string }) => !session.id.includes('~')
    );
    expect(session, 'fixture needs a local Codex session').toBeDefined();
    await openSessionView(page, session.id);

    const resumeButton = page.locator('.resume-btn');
    await expect(resumeButton).toBeVisible({ timeout: 5_000 });
    await resumeButton.click();

    const menu = page.locator('.open-menu');
    const desktopLink = menu.getByTestId('codex-desktop-link');
    await expect(menu).toBeVisible();
    await expect(desktopLink).toHaveAttribute(
      'href',
      /^codex:\/\/threads\//
    );
    await snapEl(menu, 'session-resume-menu');
  });

  test('remote session resume command', async ({ page }) => {
    const response = await page.request.get('/api/v1/sessions?agent=claude&limit=1');
    const source = (await response.json()).sessions[0];
    expect(source, 'remote resume screenshot requires a Claude session in the source archive').toBeDefined();
    const remote = { ...source, id: `work-desktop~${source.id.split('~').pop()}`, machine: 'work-desktop' };
    const remotePath = `/api/v1/sessions/${encodeURIComponent(remote.id)}`;
    await page.route(`**${remotePath}**`, async (route) => {
      const url = new URL(route.request().url());
      if (url.pathname === remotePath) return route.fulfill({ json: remote });
      if (url.pathname.endsWith('/directory')) return route.fulfill({ json: { path: '' } });
      await route.continue({
        url: url.href.replace(encodeURIComponent(remote.id), encodeURIComponent(source.id)),
      });
    });
    await openSessionView(page, remote.id);
    await expect(page.locator('.cost-badge')).toBeVisible();
    await page.locator('.resume-btn').click();
    const menu = page.locator('.open-menu');
    await expect(menu.getByRole('button', { name: 'Copy command', exact: true })).toBeVisible();
    await expect(menu.getByRole('button')).toHaveCount(1);
    await snap(page, 'remote-resume-command');
  });

  test('thinking blocks', async ({ page }) => {
    await openSessionView(page, CORPUS.targets.thinking.session_id);

    // Surface a thinking block, scrolling the virtualized transcript if needed.
    let thinking = page.locator('.thinking-block').first();
    if (await thinking.count() === 0) {
      const rows = page.locator('.message, .virtual-row');
      const rowCount = await rows.count();
      for (let i = 0; i < Math.min(rowCount, 60); i++) {
        await rows.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(100);
        if (await page.locator('.thinking-block').count() > 0) break;
      }
      thinking = page.locator('.thinking-block').first();
    }

    if (await thinking.count() > 0) {
      // Thinking blocks are collapsed by default; expand so the snap shows
      // the reasoning text and not just the header strip.
      const header = thinking.locator('.thinking-header');
      if (await header.count() > 0) {
        await header.click();
        await page.waitForTimeout(300);
      }
      await thinking.scrollIntoViewIfNeeded();
      await page.waitForTimeout(200);
      await snapEl(thinking, 'thinking-blocks');
    }
  });

  test('tool blocks', async ({ page }) => {
    await selectRichSession(page);

    const tool = page.locator('.tool-block').first();
    if (await tool.isVisible()) {
      // Expand it
      const header = tool.locator('.tool-header');
      if (await header.count() > 0) {
        await header.click();
        await page.waitForTimeout(300);
      }
      await snapEl(tool, 'tool-blocks');
    } else {
      // Scroll to find one
      const messages = page.locator('.message');
      const count = await messages.count();
      for (let i = 0; i < Math.min(count, 20); i++) {
        await messages.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(200);
        const tb = page.locator('.tool-block').first();
        if (await tb.isVisible()) {
          const hdr = tb.locator('.tool-header');
          if (await hdr.count() > 0) await hdr.click();
          await page.waitForTimeout(300);
          await snapEl(tb, 'tool-blocks');
          break;
        }
      }
    }
  });

  test('formatted tool output', async ({ page }) => {
    const target = CORPUS.targets.tool_output;
    await openSessionView(page, target.session_id, {
      query: `msg=${target.message_ordinal}`,
    });
    const toolScope = page.locator('.virtual-row.selected');
    await expect(toolScope).toBeVisible({ timeout: 15_000 });

    const tool = await findVisibleToolBlockWithOutput(toolScope);

    const outputHeader = tool.locator('.output-header');
    await expect(outputHeader).toBeVisible({ timeout: 5_000 });
    if (!(await tool.locator('.output-mode').isVisible().catch(() => false))) {
      await outputHeader.click();
      await page.waitForTimeout(300);
    }

    const formatted = tool.getByRole('radio', {
      name: 'Formatted',
      exact: true,
    });
    await expect(formatted).toBeVisible({ timeout: 5_000 });
    await formatted.click();
    await expect(tool.locator('.formatted-output')).toBeVisible({
      timeout: 5_000,
    });
    await page.waitForTimeout(500);
    await snapRange(
      page,
      tool.locator('.output-header-row'),
      tool.locator('.formatted-output'),
      'tool-output-formatted'
    );
  });

  test('copy buttons on tool block', async ({ page }) => {
    await selectRichSession(page);

    const tool = await findVisibleToolBlock(page);
    const header = tool.locator('.tool-header');
    const isExpanded = (await tool.locator('.tool-chevron.open').count()) > 0;
    if (!isExpanded && (await header.count()) > 0) {
      await header.click();
      await page.waitForTimeout(300);
    }

    if ((await tool.locator('.tool-copy').count()) === 0) {
      throw new Error('visible .tool-block has no copy buttons');
    }
    await tool.hover();
    await page.waitForTimeout(600);
    await snapEl(tool, 'tool-block-copy-btn');
  });

  test('tool call groups', async ({ page }) => {
    await page.setViewportSize({ width: FULL.width, height: 1800 });
    await selectRichSession(page);

    const group = page.locator('.tool-group').first();
    if (await group.isVisible()) {
      await snapEl(group, 'tool-groups');
    } else {
      const messages = page.locator('.virtual-row');
      const count = await messages.count();
      for (let i = 0; i < Math.min(count, 30); i++) {
        await messages.nth(i).scrollIntoViewIfNeeded();
        await page.waitForTimeout(150);
        const tg = page.locator('.tool-group').first();
        if (await tg.isVisible()) {
          await snapEl(tg, 'tool-groups');
          break;
        }
      }
    }
  });

  test('compact layout', async ({ page }) => {
    await selectRichSession(page);

    // Press 'l' to cycle to compact layout
    await page.keyboard.press('l');
    await page.waitForTimeout(500);

    // Verify we're in compact layout
    const list = page.locator('.layout-compact');
    if (await list.count() > 0) {
      await snap(page, 'layout-compact');
    }

    // Cycle back to default
    await page.keyboard.press('l');
    await page.keyboard.press('l');
  });

  test('stream layout', async ({ page }) => {
    await selectRichSession(page);

    // Press 'l' twice to reach stream layout
    await page.keyboard.press('l');
    await page.keyboard.press('l');
    await page.waitForTimeout(500);

    const list = page.locator('.layout-stream');
    if (await list.count() > 0) {
      await snap(page, 'layout-stream');
    }

    // Cycle back to default
    await page.keyboard.press('l');
  });

  test('block-type filter dropdown', async ({ page }) => {
    await selectRichSession(page);

    // Block visibility lives in the Transcript view menu.
    await page.getByRole('button', { name: /^Transcript view:/ }).click();
    const menu = page.getByRole('menu');
    await expect(menu.getByText('Block Visibility', { exact: true })).toBeVisible();
    await page.waitForTimeout(300);
    await snapEl(menu, 'block-filter');
    await page.keyboard.press('Escape');
  });

  test('copy button on message', async ({ page }) => {
    await selectRichSession(page);

    // Hover over a message to reveal the copy button
    const message = page.locator('.message').first();
    await expect(message).toBeVisible({ timeout: 5_000 });
    await message.hover();
    await page.waitForTimeout(300);

    const copyBtn = message.locator('.message-header .kit-copy-btn').first();
    await expect(copyBtn).toBeVisible({ timeout: 5_000 });
    await snapEl(message, 'message-copy-btn');
  });

  test('copy button on code block', async ({ page }) => {
    await openSessionView(page, CORPUS.targets.code_block.session_id);
    await page.waitForSelector('.code-block', { timeout: 15_000 });

    // Capture just the top of a code block where the copy
    // button lives (CopyButton is absolutely positioned at
    // top:6px, right:6px inside .code-block). We clip the
    // page screenshot to a small region around that corner
    // so multi-page diffs don't produce a 4000px tall image.
    const codeBlock = page.locator('.code-block').first();
    await codeBlock.evaluate((el) => {
      el.scrollIntoView({ block: 'start' });
    });
    await page.waitForTimeout(200);
    await codeBlock.hover();
    // Hover transition: .code-copy fades to opacity:1; give
    // the transition time to settle before capturing.
    await page.waitForTimeout(600);

    const box = await codeBlock.boundingBox();
    if (!box) {
      throw new Error('code-block has no bounding box');
    }
    await snapClip(page, 'code-block-copy-btn', {
      x: Math.max(0, box.x),
      y: Math.max(0, box.y),
      width: Math.min(box.width, 1440 - box.x),
      height: Math.min(box.height, 140),
    });
  });
});

// ── Command palette & search ────────────────────────────

test.describe('Command palette', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('recent sessions', async ({ page }) => {
    await page.keyboard.press('Control+k');
    await page.waitForSelector('.palette-overlay', {
      timeout: 5_000,
    });
    await page.waitForTimeout(500);
    await snap(page, 'command-palette');
  });

  test('search results', async ({ page }) => {
    await page.keyboard.press('Control+k');
    await page.waitForSelector('.palette-overlay', {
      timeout: 5_000,
    });

    const input = page.locator('.palette-input');
    await input.fill('implement');
    await expect(page.locator('.palette-results .palette-item').first()).toBeVisible({
      timeout: 10_000,
    });
    await snap(page, 'search-results');
  });

  test('semantic search setup', async ({ page }) => {
    await page.keyboard.press('Control+k');
    const palette = page.locator('.palette-overlay');
    await expect(palette).toBeVisible({ timeout: 5_000 });

    await palette.getByRole('radio', { name: 'Semantic' }).click();
    await palette.locator('.palette-input').fill(
      'database connection pooling'
    );

    const setup = palette.locator('.semantic-setup');
    await expect(setup).toContainText('Search by meaning', {
      timeout: 10_000,
    });
    await expect(setup.getByRole('button', { name: 'Turn on' })).toBeVisible();
    await snapEl(palette.locator('.palette'), 'semantic-search-setup');
  });

  test('project and date search filters', async ({ page }) => {
    await page.keyboard.press('Control+k');
    const palette = page.locator('.palette-overlay');
    await palette.locator('.palette-input').fill('implement');
    await palette.getByTitle('Select project', { exact: true }).click();
    await page.getByRole('option', { name: /^agentsview \S+$/ }).first().click();
    await expect(palette.locator('.palette-item').first()).toBeVisible();
    await palette.getByRole('button', { name: 'All time', exact: true }).click();
    await expect(page.getByRole('radio', { name: 'Calendar', exact: true })).toBeVisible();
    await snap(page, 'search-filters');
  });

  test('open session by ID', async ({ page }) => {
    await page.keyboard.press('Control+g');
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByRole('textbox', { name: 'Session ID or UUID' })).toBeVisible();
    await expect(dialog.getByRole('button', { name: 'Open session', exact: true })).toBeVisible();
    await snap(page, 'open-session');
  });
});

// ── Modals ──────────────────────────────────────────────

test.describe('Modals', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('shortcuts modal', async ({ page }) => {
    await page.locator(
      'button[aria-label="Keyboard shortcuts"]'
    ).click();
    const dialog = page.getByRole('dialog', {
      name: 'Keyboard Shortcuts',
    });
    await expect(dialog).toBeVisible({ timeout: 5_000 });
    await page.waitForTimeout(300);
    await snapEl(dialog, 'shortcuts-modal');
  });

  test('resync modal', async ({ page }) => {
    // Resync now lives in Settings: open it, then trigger the modal.
    await page.goto('/settings');
    await page.waitForSelector('.settings-page', { timeout: 5_000 });
    await page.getByRole('button', {
      name: 'Full Resync',
      exact: true,
    }).click();
    const dialog = page.getByRole('dialog', { name: 'Full Resync' });
    await expect(dialog).toBeVisible({ timeout: 5_000 });
    await page.waitForTimeout(300);
    await snapEl(dialog, 'resync-modal');
    await page.keyboard.press('Escape');
  });

  test('publish modal', async ({ page }) => {
    await selectFirstSession(page);
    await page.getByRole('button', { name: 'More actions', exact: true }).click();
    await page.getByRole('menuitem', { name: /Publish public Gist/ }).click();
    const dialog = page.getByRole('dialog', {
      name: 'Publish to public GitHub Gist',
    });
    await expect(dialog).toBeVisible({ timeout: 5_000 });
    // With no token, the modal settles on the setup view (token input); wait
    // for it so the snap is the stable setup state, not the initial spinner.
    await page
      .locator('.token-input')
      .waitFor({ state: 'visible', timeout: 6_000 })
      .catch(() => {});
    await snapEl(dialog, 'publish-modal');
    await page.keyboard.press('Escape');
  });
});

// ── Recall and Quality ──────────────────────────────────

test.describe('Recall and Quality', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  async function navigateToGeneratedInsights(page: Page) {
    await page.goto('/recall?tab=generated');
    await page.waitForSelector('.generated-insights-panel', {
      timeout: 10_000,
    });
    await page.waitForTimeout(1000);
  }

  test('quality page', async ({ page }) => {
    await page.goto('/quality');
    await page.waitForSelector('.quality-page', { timeout: 10_000 });
    await page.waitForTimeout(1000);
    await snap(page, 'quality');
  });

  test('generated insights', async ({ page }) => {
    await navigateToGeneratedInsights(page);

    const insight = page.locator('.generated-list button', { hasText: 'agentsview' });
    await insight.waitFor({ state: 'visible', timeout: 10_000 });
    await insight.click();
    await page.waitForSelector('.generated-detail .markdown-body', {
      timeout: 10_000,
    });
    await expect(page.locator('.generated-detail')).toContainText('Frontend Improvements');
    await page.waitForTimeout(400);
    await snapEl(
      page.locator('.recall-page'),
      'recall-generated-insights'
    );
  });

  test('session insight action in header', async ({ page }) => {
    await selectFirstSession(page);

    const breadcrumb = page.locator('.session-breadcrumb').first();
    await expect(breadcrumb).toBeVisible({ timeout: 5_000 });
    const insightButton = breadcrumb.locator(
      'button.insight-btn[aria-label="Agent Analysis"]'
    );
    await expect(insightButton).toBeVisible({ timeout: 5_000 });
    await insightButton.hover();
    await page.waitForTimeout(300);

    await snapEl(breadcrumb, 'session-insight-action');
  });

  test('tool effectiveness action and report', async ({ page }) => {
    const response = await page.request.get('/api/v1/sessions?limit=100');
    expect(response.ok()).toBeTruthy();
    const sessions: { id: string; project: string; agent: string }[] =
      (await response.json()).sessions;
    for (const session of sessions.filter((entry) => entry.project === 'agentsview')) {
      const response = await page.request.get(
        `/api/v1/sessions/${encodeURIComponent(session.id)}/tool-sequences`
      );
      if (!response.ok()) continue;
      const facts = await response.json();
      const sequence = facts.sequences.find(
        (entry: { ending: string; calls: unknown[] }) =>
          entry.ending === 'recovered' && entry.calls.length >= 2
      );
      if (!sequence) continue;
      const first = sequence.calls[0];
      const last = sequence.calls[sequence.calls.length - 1];
      // Illustrative saved assessment over real, privacy-filtered calls.
      // Capturing documentation must never invoke an insight model.
      const report = {
        id: 460,
        type: 'tool_effectiveness',
        date_from: '2026-10-22', date_to: '2026-10-22',
        project: session.project, agent: session.agent,
        model: 'claude-sonnet-4-6', prompt: null,
        content: 'Tool effectiveness assessment',
        schema_version: 'tool_effectiveness.v1',
        created_at: '2026-10-22T12:00:00Z',
        structured_json: JSON.stringify({
          session_id: session.id,
          transcript_revision: facts.transcript_revision,
          call_count: facts.total_tool_calls,
          conclusions: [
            {
              assessment: 'did_not_help',
              text: 'The first call did not return useful content. Its result explains why another attempt was needed.',
              ordinals: [first.ordinal],
              calls: [{ ordinal: first.ordinal, call_index: first.call_index }],
            },
            {
              assessment: 'helped',
              text: 'A later call returned content and ended this recovery sequence. Follow the citation to inspect the result.',
              ordinals: [last.ordinal],
              calls: [{ ordinal: last.ordinal, call_index: last.call_index }],
            },
          ],
          omissions: [],
          cited_calls: [first, last].map((call) => ({
            ...call,
            result_bytes: call.result_bytes ?? undefined,
            message_calls: sequence.calls.filter(
              (other: { ordinal: number }) => other.ordinal === call.ordinal
            ).length,
          })),
        }),
      };
      // The header adds the step count and cost after the page's own usage
      // request returns. Waiting for both keeps the capture passes identical.
      // The page can cancel and repeat that request, so ask the server for
      // the same usage instead of reading the browser's response.
      const usage = await (
        await page.request.get(
          `/api/v1/sessions/${encodeURIComponent(session.id)}/usage?rollup=true`
        )
      ).json();
      await openSessionView(page, session.id);
      if ((usage.breakdown_count ?? 0) > 0) {
        await expect(page.locator('.usage-breakdown')).toBeVisible();
      }
      const rollup = usage.rollup_subagent_count > 0 && usage.has_rollup_cost === true;
      if (rollup ? usage.rollup_cost != null : usage.has_cost) {
        await expect(page.locator('.cost-badge')).toBeVisible();
      }
      await page.getByRole('button', { name: 'Session actions', exact: true }).click();
      await expect(page.getByRole('button', { name: 'Analyze tool effectiveness', exact: true })).toBeVisible();
      await snap(page, 'tool-effectiveness-action');
      await page.route('**/api/v1/insights', (route) =>
        route.fulfill({ json: { insights: [report] } })
      );
      await page.goto('/recall?tab=generated&insight=460');
      const detail = page.locator('.generated-detail');
      await expect(detail.getByRole('heading', { name: 'Model assessment' })).toBeVisible();
      await expect(detail.locator('.report-title')).toBeVisible();
      const sequencesPanel = detail.locator('.tool-sequences-panel');
      await expect(sequencesPanel).toBeVisible();
      await expect(sequencesPanel).toHaveAttribute('aria-busy', 'false');
      await settle(page);
      const citation = detail.locator('.conclusion').last().locator('.citation');
      await citation.click();
      await expect(detail.locator('.conclusion.open .call')).toBeVisible();
      await citation.blur();
      await page.mouse.move(0, 0);
      // Set an explicit scroll offset so framing does not depend on click auto-scroll.
      await detail.evaluate((el) => {
        const scroller = el.closest('.page-scroll');
        if (!scroller) return;
        const offset = el.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
        scroller.scrollTop = Math.max(0, Math.round(scroller.scrollTop + offset - 16));
      });
      await snap(page, 'tool-effectiveness-report');
      return;
    }
    throw new Error('fixture needs a recovered tool sequence for the report');
  });
});

// ── Themes ──────────────────────────────────────────────

test.describe('Themes', () => {
  test('dark theme session view', async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await selectRichSession(page);

    // Ensure dark mode
    const isDark = await page.evaluate(
      () => document.documentElement.classList.contains('dark')
    );
    if (!isDark) {
      // Find and click theme toggle
      const btns = page.locator('.header-btn');
      const count = await btns.count();
      for (let i = 0; i < count; i++) {
        const title = await btns.nth(i).getAttribute('title');
        const aria = await btns.nth(i).getAttribute('aria-label');
        const text = (title || '') + (aria || '');
        if (text.toLowerCase().includes('theme')) {
          await btns.nth(i).click();
          await page.waitForTimeout(500);
          break;
        }
      }
    }
    await snap(page, 'theme-dark');
  });

  test('light theme session view', async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await selectRichSession(page);

    // Switch to light mode
    const isDark = await page.evaluate(
      () => document.documentElement.classList.contains('dark')
    );
    if (isDark) {
      const btns = page.locator('.header-btn');
      const count = await btns.count();
      for (let i = 0; i < count; i++) {
        const title = await btns.nth(i).getAttribute('title');
        const aria = await btns.nth(i).getAttribute('aria-label');
        const text = (title || '') + (aria || '');
        if (text.toLowerCase().includes('theme')) {
          await btns.nth(i).click();
          await page.waitForTimeout(500);
          break;
        }
      }
    }
    await snap(page, 'theme-light');
  });
});

// ── Settings page ────────────────────────────────────────

test.describe('Settings', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  async function openSettings(page: Page) {
    const settingsBtn = page.locator(
      'button[title*="Settings"], button[title*="settings"], ' +
      'a[href*="settings"], .nav-btn:has-text("Settings")'
    );
    await expect(settingsBtn.first()).toBeVisible({
      timeout: 5_000,
    });
    await settingsBtn.first().click();
    const settingsPage = page.locator(
      '.settings-page, .settings-container'
    );
    await expect(settingsPage).toBeVisible({ timeout: 5_000 });
    await page.waitForTimeout(500);
  }

  async function openSettingsPanel(
    page: Page,
    navigationLabel: string,
    headingLabel: string = navigationLabel
  ) {
    const navigation = page.getByRole('navigation', {
      name: 'Settings',
    });
    await navigation.getByRole('button', {
      name: navigationLabel,
    }).click();

    const heading = page.getByRole('heading', {
      level: 3,
      name: headingLabel,
      exact: true,
    });
    const section = page.locator('section').filter({ has: heading });
    await expect(section).toBeVisible({ timeout: 5_000 });
    return section;
  }

  test('settings page', async ({ page }) => {
    await openSettings(page);
    await snap(page, 'settings');
  });

  test('settings in Spanish', async ({ page }) => {
    await openSettings(page);
    await openSettingsPanel(page, 'General');
    await page.locator('button[title="Interface language"]').click();
    await page.getByRole('option', { name: 'Español', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Configuración', exact: true }).first()).toBeVisible();
    await page.getByRole('navigation', { name: 'Configuración' })
      .getByRole('button', { name: /^General\b/ }).click();
    await expect(page.locator('button[title="Idioma de la interfaz"]'))
      .toHaveAccessibleName('Idioma de la interfaz: Español');
    await snap(page, 'settings-spanish');
  });

  test('settings archive image retention', async ({ page }) => {
    // Save only in this browser's response fixture; other captures keep their
    // policy. A real save reports that the new policy waits for a restart.
    await page.route('**/api/v1/settings', async (route) => {
      if (route.request().method() !== 'PUT') return route.continue();
      const current = await (await page.request.get('/api/v1/settings')).json();
      await route.fulfill({ json: { ...current, ...route.request().postDataJSON(), restart_required: true } });
    });
    await openSettings(page);
    // The ingest policy heads the Tool-result images section; capture just
    // its row so the image cleanup below stays out of this shot.
    const section = await openSettingsPanel(page, 'Privacy & storage');
    const policy = section.locator('.archive-content-settings');
    const offload = policy.getByRole('radio', { name: 'Offload', exact: true });
    await offload.click();
    await expect(offload).toHaveAttribute('aria-checked', 'true');
    await expect(section.getByRole('status')).toContainText('Saved changes apply after AgentsView restarts.');
    await snapEl(policy, 'settings-archive-content');
  });

  test('settings alternate agent homes', async ({ page }) => {
    await page.route('**/api/v1/settings', async (route) => {
      const response = await route.fetch();
      const settings = await response.json();
      for (const provider of settings.session_providers) {
        if (provider.id !== 'codex') continue;
        provider.scan_dirs = ['~/.codex/sessions', '~/.codex/archived_sessions'];
        provider.dirs = ['~/.codex/sessions', '~/.codex-work/sessions'];
        provider.homes = ['~/.codex-work'];
      }
      await route.fulfill({ response, json: settings });
    });
    await openSettings(page);
    const section = await openSettingsPanel(page, 'Session providers');
    const card = section.locator('.provider-row').filter({
      has: page.locator('.provider-name', { hasText: /^Codex$/ }),
    });
    await expect(card.getByRole('textbox', { name: 'New Codex home directory' })).toBeVisible();
    await expect(card.locator('.provider-homes .provider-home')).toContainText('~/.codex-work');
    await snapEl(card, 'settings-agent-homes');
  });

  test('settings image cleanup preview', async ({ page }) => {
    await page.route('**/api/v1/data/strip-images/preview', (route) => route.fulfill({
      json: {
        sessions: 3, changed: 3, payloads: 5, stored_bytes: 8192, decoded_bytes: 4096,
        projects: [
          { project: 'agentsview', sessions: 2, changed: 2, payloads: 4, stored_bytes: 6144, decoded_bytes: 3072 },
          { project: 'roborev', sessions: 1, changed: 1, payloads: 1, stored_bytes: 2048, decoded_bytes: 1024 },
        ],
      },
    }));
    await openSettings(page);
    const section = await openSettingsPanel(page, 'Privacy & storage');
    await section.getByRole('button', { name: 'Preview', exact: true }).click();
    await expect(section).toContainText('5 image payloads');
    await expect(section.getByRole('button', { name: 'Remove image payloads' })).toBeVisible();
    await snapEl(section, 'settings-image-cleanup');
  });

  test('settings remote access section', async ({ page }) => {
    await openSettings(page);
    const remoteSection = await openSettingsPanel(
      page,
      'Remote access'
    );
    await remoteSection.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);

    await snapEl(remoteSection, 'settings-remote');
  });

  test('settings chart color palette', async ({ page }) => {
    await openSettings(page);
    const appearanceSection = await openSettingsPanel(
      page,
      'Appearance'
    );
    await appearanceSection.scrollIntoViewIfNeeded();
    await expect(
      appearanceSection.getByText('Chart colors', { exact: true })
    ).toBeVisible();
    await expect(
      appearanceSection.getByRole('radio', {
        name: 'Matplotlib',
      })
    ).toBeVisible();
    await snapEl(appearanceSection, 'settings-chart-colors');
  });

  test('settings embedding build progress', async ({ page }) => {
    const startedAt = new Date(CAPTURE_NOW.getTime() - 65_000).toISOString();

    await page.route('**/api/v1/embeddings/status', async (route) => {
      const done = 360;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          build_id: 38,
          dimension: 256,
          done,
          estimate_ready: true,
          eta_milliseconds: 40_000,
          model: 'qwen3-embedding:0.6b',
          phase: 'embedding',
          rate_per_second: 10,
          running: true,
          setup: {
            action: '',
            busy: false,
            downloaded_bytes: 0,
            enabled: true,
            installing: false,
            missing_bytes: 0,
            provider: 'built-in',
            total_bytes: 0,
          },
          started_at: startedAt,
          total: 1000,
        }),
      });
    });
    await page.route(
      '**/api/v1/embeddings/generations?*',
      async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            generations: [
              {
                dimension: 256,
                embedded: 360,
                fingerprint: 'docs-screenshot-generation',
                id: 38,
                missing: 640,
                model: 'qwen3-embedding:0.6b',
                state: 'building',
              },
            ],
          }),
        });
      }
    );

    await openSettings(page);
    const embeddingsSection = await openSettingsPanel(
      page,
      'Search by meaning'
    );
    await embeddingsSection.scrollIntoViewIfNeeded();
    await expect(
      embeddingsSection.getByRole('progressbar', {
        name: 'Search by meaning setup',
      })
    ).toBeVisible();
    await expect(embeddingsSection.getByText(/^Indexing 360 of 1,000 text sections · .* left/)).toBeVisible({
      timeout: 5_000,
    });

    await snapEl(embeddingsSection, 'settings-embeddings');
  });

  test('worktree project mappings section', async ({ page }) => {
    // Mapping rules moved from Settings to the Data page's Rules view.
    await page.goto('/data?view=rules');

    const rulesView = page.locator('section.rules-view');
    await expect(rulesView).toBeVisible({ timeout: 5_000 });
    await rulesView.scrollIntoViewIfNeeded();
    const mappingPath = rulesView.getByRole('textbox', {
      name: 'Path prefix',
    });
    await mappingPath.fill('~/code/project.worktrees');
    await expect(mappingPath).toHaveValue('~/code/project.worktrees');
    await page.waitForTimeout(500);

    await snapEl(rulesView, 'worktree-mappings');
  });
});

// ── About dialog ─────────────────────────────────────────

test.describe('About', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('about dialog', async ({ page }) => {
    const versionEl = page.locator('button.version');
    await expect(versionEl.first()).toBeVisible({
      timeout: 5_000,
    });
    await versionEl.first().click();

    const dialog = page.getByRole('dialog', { name: 'AgentsView' });
    await expect(dialog).toBeVisible({ timeout: 5_000 });
    await snapEl(dialog, 'about-dialog');
    await page.keyboard.press('Escape');
  });
});

// ── In-session search ────────────────────────────────────

test.describe('In-session search', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await selectRichSession(page);
  });

  test('search bar with matches', async ({ page }) => {
    await page.locator('.find-btn').click();
    await page.waitForSelector('.kit-find-bar', { timeout: 5_000 });
    await page.waitForTimeout(300);

    // Search for text present in the selected transcript, in any language.
    const text = await page.locator('.message .text-content:visible')
      .filter({ hasText: /\S/ }).first().innerText();
    const query = text.match(/[\p{L}\p{N}]{3,24}/u)?.[0]
      ?? text.trim().split(/\s+/)[0];
    const input = page.locator('.kit-find-bar__input');
    await input.fill(query);
    await expect(page.locator('.kit-find-bar__counter')).toContainText(/\d+/, {
      timeout: 10_000,
    });

    await snap(page, 'in-session-search');

    await page.getByRole('button', { name: 'Show search results' }).click();
    await expect(page.getByRole('region', { name: 'Search results' })).toBeVisible();
    await expect(page.locator('.find-overview-rail')).toBeVisible();
    await expect(page.locator('.find-result-button').first()).toBeVisible();
    await snap(page, 'in-session-search-results');

    // Close search
    await page.keyboard.press('Escape');
  });
});

// ── Token usage ──────────────────────────────────────────

test.describe('Token usage', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('token usage in session header', async ({ page }) => {
    // The archive may have no Codex assistant/model messages or recorded tokens.
    const session = {
      id: 'screenshot-token-usage', agent: 'codex', project: 'agentsview', machine: 'local',
      first_message: 'Review the changes.',
      started_at: '2026-09-01T15:00:00Z', ended_at: '2026-09-01T15:02:00Z',
      created_at: '2026-09-01T15:00:00Z', message_count: 2, user_message_count: 1,
      peak_context_tokens: 32000, total_output_tokens: 1200,
      has_peak_context_tokens: true, has_total_output_tokens: true, is_automated: false,
    };
    const messages = [
      {
        id: 1, session_id: session.id, ordinal: 0, role: 'user',
        content: session.first_message, content_length: session.first_message.length,
        timestamp: session.started_at, model: '', thinking_text: '',
        has_thinking: false, has_tool_use: false, is_system: false,
        context_tokens: 0, output_tokens: 0, has_context_tokens: false, has_output_tokens: false,
      },
      {
        id: 2, session_id: session.id, ordinal: 1, role: 'assistant',
        content: 'The changes are ready.', content_length: 22,
        timestamp: session.ended_at, model: 'gpt-5.4', reasoning_effort: 'high', thinking_text: '',
        has_thinking: false, has_tool_use: false, is_system: false,
        context_tokens: 32000, output_tokens: 1200, has_context_tokens: true, has_output_tokens: true,
      },
    ];
    const sessionPath = `/api/v1/sessions/${session.id}`;
    await page.route(`**${sessionPath}`, (route) => route.fulfill({ json: session }));
    await page.route(`**${sessionPath}/messages*`, (route) => route.fulfill({
      json: { messages, count: messages.length },
    }));
    await page.goto(`/sessions/${session.id}`);
    await expect(page.locator('.model-badge__model')).toHaveText('gpt-5.4');
    await expect(page.locator('.model-badge .model-badge__effort')).toHaveText('high');
    await expect(page.getByRole('button', { name: 'Copy link to session', exact: true })).toBeVisible();
    await page.waitForTimeout(500);

    // Token badge lives in SessionBreadcrumb
    const badge = page.locator('.token-badge');
    await expect(badge.first()).toBeVisible({
      timeout: 5_000,
    });

    // Capture the parent breadcrumb row for context
    const breadcrumb = page.locator(
      '.session-breadcrumb, .breadcrumb'
    );
    if (await breadcrumb.count() > 0) {
      await snapEl(breadcrumb.first(), 'token-usage');
    } else {
      await snapEl(badge.first(), 'token-usage');
    }
  });
});

// ── Sub-agent tree ───────────────────────────────────────

test.describe('Sub-agent tree', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('collapsible sub-agent tree', async ({ page }) => {
    // The sidebar uses virtual scrolling, so only the visible
    // window of sessions is in the DOM. The first session with
    // a subagent chain may not be in the initial viewport, so
    // scroll the list until a `.tree-toggle` button appears.
    const treeToggle = page.locator('.tree-toggle');
    const scrollContainer = page.locator('.session-list-scroll');

    let found = false;
    for (let i = 0; i < 30; i++) {
      await waitForSidebarReady(page);
      if (await treeToggle.first().isVisible().catch(() => false)) {
        found = true;
        break;
      }
      await scrollContainer.evaluate(
        (el) => { el.scrollTop += 400; }
      );
      await settle(page);
    }
    expect(found).toBe(true);

    await treeToggle.first().click();
    await page.mouse.move(0, 0);
    await waitForSidebarReady(page);

    const sidebar = page.locator('.sidebar');
    await snapEl(sidebar, 'subagent-tree');
  });
});

// ── Focused transcript mode ─────────────────────────────

test.describe('Follow latest', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await selectRichSession(page);
  });

  test('follow latest toggle active', async ({ page }) => {
    const toggle = page.locator(
      'button[aria-label="Follow latest messages"]'
    );
    await expect(toggle).toBeVisible({ timeout: 5_000 });
    await toggle.click();
    // The button toggles its `class:active` and `aria-pressed`;
    // wait for the state to be reflected in the rendered DOM.
    await expect(toggle).toHaveAttribute('aria-pressed', 'true');
    await page.waitForTimeout(500);

    // The toggle is a 14×14 icon inside .header-btn — snapping the
    // whole 1440px header bar drowns it visually. Crop to a tight
    // ~240×56 box centered on the button so the active state and
    // its immediate neighbors (sort/layout) are both visible.
    const box = await toggle.boundingBox();
    if (!box) {
      throw new Error('follow-latest toggle has no bounding box');
    }
    const padX = 100;
    const padY = 14;
    await snapClip(page, 'follow-latest-toggle', {
      x: Math.max(0, box.x - padX),
      y: Math.max(0, box.y - padY),
      width: box.width + padX * 2,
      height: box.height + padY * 2,
    });

    // Reset state
    await toggle.click();
  });
});

test.describe('Focused transcript mode', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await selectRichSession(page);
  });

  test('focused transcript view', async ({ page }) => {
    // Content mode lives in the Transcript view menu.
    const viewMenu = page.getByRole('button', { name: /^Transcript view:/ });
    await viewMenu.click();
    await page.getByRole('menuitemradio', {
      name: /Only your prompts and final answers/,
    }).click();
    await page.keyboard.press('Escape');
    await expect(page.getByRole('menu')).toBeHidden();
    await expect(viewMenu).toHaveAccessibleName(/prompts and answers/);
    await viewMenu.blur();
    await page.waitForTimeout(1000);
    await snap(page, 'focused-transcript');
  });
});

// ── Machine labels (pg sync) ────────────────────────────

test.describe('Machine labels', () => {
  test('machine labels on session items', async ({ page }) => {
    expect(PG_BASE_URL, 'PG_BASE_URL is required').not.toBe('');
    // PostgreSQL is filled while the other captures run; wait until it
    // serves, and stop at once if its setup failed.
    test.setTimeout(15 * 60_000);
    const failed = process.env.PG_SETUP_FAILED || '';
    const deadline = Date.now() + 14 * 60_000;
    for (;;) {
      if (failed && existsSync(failed)) {
        throw new Error('PostgreSQL setup failed; see the capture log');
      }
      const ready = await page.request.get(`${PG_BASE_URL}/api/v1/stats`).then(
        (response) => response.ok(),
        () => false,
      );
      if (ready) break;
      if (Date.now() > deadline) throw new Error('PostgreSQL did not start');
      await page.waitForTimeout(1_000);
    }

    await page.setViewportSize(FULL);
    await page.goto(PG_BASE_URL);
    await page.waitForSelector('.session-item', {
      timeout: 15_000,
    });
    await waitForSidebarReady(page);

    const machineTag = page.locator(
      '.machine-tag, .machine-label'
    );
    await expect(machineTag.first()).toBeVisible({
      timeout: 5_000,
    });

    const sidebar = page.locator('.sidebar');
    await snapEl(sidebar, 'machine-labels');
  });
});

// ── Search grouping and sort ────────────────────────────

test.describe('Search grouping', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('grouped search results with sort toggle', async ({ page }) => {
    await page.keyboard.press('Control+k');
    await page.waitForSelector('.palette-overlay', {
      timeout: 5_000,
    });

    const input = page.locator('.palette-input');
    await input.fill('implement');
    await page.waitForTimeout(1500);

    // Assert grouped results rendered (each result shows a
    // session name via .item-name, indicating per-session grouping)
    const results = page.locator('.palette-results .palette-item');
    await expect(results.first()).toBeVisible({
      timeout: 5_000,
    });
    const sessionName = results.first().locator('.item-name');
    await expect(sessionName).toBeVisible();
    const sortBtns = page.locator('.sort-btn');
    await expect(sortBtns.first()).toBeVisible({
      timeout: 5_000,
    });

    // Verify relevance is the default active sort
    const relevanceBtn = page.locator('.sort-btn.active');
    await expect(relevanceBtn).toHaveText('Relevance');

    // Toggle to recency and verify it becomes active
    const recencyBtn = page.locator('.sort-btn', {
      hasText: 'Recency',
    });
    await recencyBtn.click();
    await page.waitForTimeout(500);
    await expect(recencyBtn).toHaveClass(/active/);

    await snap(page, 'search-grouped');
  });
});

// ── Model info in session header ────────────────────────

test.describe('Model info', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('model badge is visible in session header', async ({ page }) => {
    await selectRichSession(page);
    await page.waitForTimeout(500);

    // Assert the model badge renders — no separate screenshot
    // since it shares the breadcrumb with the token-usage shot.
    const modelBadge = page.locator('.model-badge');
    await expect(modelBadge.first()).toBeVisible({
      timeout: 5_000,
    });
  });
});

// ── Import conversations ────────────────────────────────

test.describe('Import conversations', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  // Import lives in the header's More actions menu.
  async function openImportMenu(page: Page) {
    await page.getByRole('button', { name: 'More actions', exact: true }).click();
    const item = page.getByRole('menuitem', { name: 'Import conversations' });
    await expect(item).toBeVisible({ timeout: 5_000 });
    return item;
  }

  async function openImportModal(page: Page) {
    await (await openImportMenu(page)).click();
    const modal = page.getByRole('dialog');
    await expect(modal).toBeVisible({ timeout: 5_000 });
    return modal;
  }

  test('import button in header', async ({ page }) => {
    await openImportMenu(page);
    await page.waitForTimeout(300);
    // The open menu with the header buttons it drops from.
    await snapRange(
      page,
      page.getByRole('button', { name: 'Keyboard shortcuts', exact: true }),
      page.getByRole('menu'),
      'import-button'
    );
  });

  test('import modal claude-ai', async ({ page }) => {
    const modal = await openImportModal(page);
    await page.waitForTimeout(300);

    // Claude.ai is the default provider
    await snapEl(modal, 'import-modal-claude');

    await page.keyboard.press('Escape');
  });

  test('import modal chatgpt', async ({ page }) => {
    const modal = await openImportModal(page);
    await page.waitForTimeout(300);

    // Select ChatGPT provider via its label
    await modal.getByText('ChatGPT').click();
    await page.waitForTimeout(300);

    await snapEl(modal, 'import-modal-chatgpt');

    await page.keyboard.press('Escape');
  });

  test('claude chrome sync connected', async ({ page }) => {
    await page.route('**/api/v1/import/claude-ai/chrome', (route) =>
      route.fulfill({ json: { connected: true } })
    );
    const modal = await openImportModal(page);
    await expect(modal.getByText('Connected', { exact: true })).toBeVisible();
    await expect(modal.getByRole('button', { name: 'Sync', exact: true })).toBeEnabled();
    await snapEl(modal, 'import-claude-sync');
  });
});

// ── Session Vital Signs ─────────────────────────────────

test.describe('Session Vital Signs', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  // Walk the sidebar until we find a session whose vitals panel
  // actually has content (a populated `Calls` list). Sessions
  // without tool calls render an empty-ish panel that makes a dull
  // screenshot, so we prefer one that exercises the layout.
  async function selectSessionWithCalls(page: Page) {
    const items = page.locator('.session-item');
    const total = await items.count();
    const limit = Math.min(total, 25);
    const vitalsBtn = page.locator(
      'button[aria-label="Show session analysis"], button[aria-label="Hide session analysis"]',
    );
    for (let i = 0; i < limit; i++) {
      if (!(await openSessionWithMessages(items.nth(i)))) continue;
      if (!(await vitalsBtn.count()) || !(await vitalsBtn.isVisible())) {
        continue;
      }
      const aside = page.locator('aside.vitals');
      const isOpen = (await aside.count()) > 0;
      if (!isOpen) {
        await vitalsBtn.click();
        await expect(aside).toBeVisible({ timeout: 5_000 });
        await settle(page);
      }
      const callRows = page.locator('aside.vitals .call');
      if ((await callRows.count()) >= 3) {
        return;
      }
      // Close before trying the next session.
      if (!isOpen) {
        await vitalsBtn.click();
        await expect(aside).toBeHidden({ timeout: 5_000 });
      }
    }
    throw new Error(
      `no session with a populated vitals panel found in first ${limit} items`,
    );
  }

  test('session with vital signs', async ({ page }) => {
    await selectSessionWithCalls(page);
    const aside = page.locator('aside.vitals');
    await expect(aside).toBeVisible({ timeout: 5_000 });
    await snap(page, 'session-vital-signs');
  });

  test('vital signs panel detail', async ({ page }) => {
    await selectSessionWithCalls(page);
    const aside = page.locator('aside.vitals');
    await expect(aside).toBeVisible({ timeout: 5_000 });
    await snapEl(aside, 'vital-signs-panel');
  });
});

// ── Session intelligence ────────────────────────────────

test.describe('Session intelligence', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  // Walks through the sidebar until it finds a session whose
  // header renders a `.grade-badge`. Sessions without scored
  // signals don't render the badge at all, so we can't rely on
  // `selectRichSession` here.
  async function selectGradedSession(page: Page) {
    const items = page.locator('.session-item');
    const total = await items.count();
    const limit = Math.min(total, 25);
    for (let i = 0; i < limit; i++) {
      if (!(await openSessionWithMessages(items.nth(i)))) continue;
      const badge = page.locator('.grade-badge');
      if (
        (await badge.count()) > 0 &&
        (await badge.first().isVisible())
      ) {
        return;
      }
    }
    throw new Error(
      `no session with a .grade-badge found in first ${limit} items`,
    );
  }

  // Same as `selectGradedSession` but requires the opened signal
  // panel to render `.penalty` chips. Panels with no penalties are
  // valid but make a duller screenshot, so we prefer a session
  // whose panel actually exercises the penalty-chip layout. Falls
  // back to any graded session if no session in the scan window
  // has penalties.
  async function openSignalPanelWithPenalties(page: Page) {
    const items = page.locator('.session-item');
    const total = await items.count();
    const limit = Math.min(total, 30);
    let firstGradedIdx = -1;
    for (let i = 0; i < limit; i++) {
      if (!(await openSessionWithMessages(items.nth(i)))) continue;
      const badge = page.locator('.grade-badge').first();
      if (!(await badge.count()) || !(await badge.isVisible())) {
        continue;
      }
      if (firstGradedIdx < 0) firstGradedIdx = i;
      await badge.click();
      const panel = page.locator('.signal-panel');
      await expect(panel).toBeVisible({ timeout: 3_000 });
      await settle(page);
      if ((await panel.locator('.penalty').count()) > 0) {
        return;
      }
      await badge.click(); // close and move on
      await expect(panel).toBeHidden({ timeout: 3_000 });
    }
    if (firstGradedIdx < 0) {
      throw new Error('no graded session found in scan window');
    }
    // Fall back to the first graded session we saw.
    await openSessionWithMessages(items.nth(firstGradedIdx));
    await page.locator('.grade-badge').first().click();
    await expect(page.locator('.signal-panel')).toBeVisible({
      timeout: 3_000,
    });
    await settle(page);
  }

  test('grade badge in session header', async ({ page }) => {
    await selectGradedSession(page);
    // Capture the breadcrumb row so the badge is shown in context
    // alongside the session title and action buttons.
    const breadcrumb = page.locator('.session-breadcrumb').first();
    await snapEl(breadcrumb, 'grade-badge');
  });

  test('signal panel dropdown', async ({ page }) => {
    await openSignalPanelWithPenalties(page);

    const panel = page.locator('.signal-panel');
    await snapEl(panel, 'signal-panel');

    // Toggle off to leave the UI clean for later tests.
    await page.locator('.grade-badge').first().click();
  });

  test('observed tool sequences', async ({ page }) => {
    const response = await page.request.get('/api/v1/sessions?limit=100');
    expect(response.ok()).toBeTruthy();
    const sessions: { id: string }[] = (await response.json()).sessions;
    let sessionId = '';
    for (const session of sessions) {
      const sequences = await page.request.get(
        `/api/v1/sessions/${encodeURIComponent(session.id)}/tool-sequences`
      );
      if (!sequences.ok()) continue;
      const data = await sequences.json();
      if (data.sequences[0]?.calls.length >= 2) {
        sessionId = session.id;
        break;
      }
    }
    expect(sessionId, 'fixture needs a session with observed tool sequences').not.toBe('');
    await openSessionView(page, sessionId);
    await page.getByTitle('Session health and tool sequences', { exact: true }).click();
    const panel = page.locator('.tool-sequences-panel');
    await expect(panel.locator('.sequence-row').first()).toBeVisible();
    await panel.locator('.sequence-row').first().click();
    await expect(panel.locator('.call-line').nth(1)).toBeVisible();
    await snapEl(panel, 'tool-sequences');
  });
});

// ── Dashboard session health section ────────────────────

test.describe('Dashboard session health', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await setDateRange1Y(page);
  });

  test('session health section', async ({ page }) => {
    const section = page.locator('.health-section');
    await expect(section).toBeVisible({ timeout: 10_000 });
    await section.scrollIntoViewIfNeeded();
    await page.waitForTimeout(800);
    await snapEl(section, 'session-health');
  });
});

// ── Usage dashboard (token usage & cost) ────────────────

test.describe('Usage dashboard', () => {
  async function navigateToUsage(page: Page) {
    // The newest session can be a prompt without usage. Include the corpus's
    // earlier sessions so the cost charts have recorded tokens to show.
    await page.goto('/usage?window_days=90');
    await page.waitForSelector('.usage-page', { timeout: 10_000 });
    // Wait for summary + charts to finish loading
    await expect(
      page.locator('.usage-page .summary-cards .card').first()
    ).toBeVisible({ timeout: 10_000 });
    await expect(page.locator('.usage-content')).toHaveAttribute('aria-busy', 'false');
    await settle(page);
  }

  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
    await navigateToUsage(page);
  });

  test('full usage page', async ({ page }) => {
    await snap(page, 'usage-page');
  });

  test('usage summary cards', async ({ page }) => {
    const cards = page.locator('.usage-page .summary-cards');
    await snapEl(cards, 'usage-summary-cards');
  });

  test('usage toolbar with filters', async ({ page }) => {
    const toolbar = page.locator('.usage-toolbar');
    await snapEl(toolbar, 'usage-toolbar');
  });

  test('cost over time chart', async ({ page }) => {
    const panel = page.locator(
      '.usage-page .chart-panel:has(.chart-title:text("Cost Over Time"))'
    );
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'usage-cost-trend');
  });

  test('cost chart in bars view', async ({ page }) => {
    const panel = page.locator(
      '.usage-page .chart-panel:has(.chart-title:text("Cost Over Time"))'
    );
    await panel.scrollIntoViewIfNeeded();
    const bars = panel.getByRole('radio', { name: 'Bars', exact: true });
    await bars.click();
    await expect(bars).toBeChecked();
    await expect(panel.locator('.cost-seg').first()).toBeVisible();
    await snapEl(panel, 'cost-chart-bars');
  });

  test('attribution treemap', async ({ page }) => {
    const panel = page.locator('.attribution-panel');
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    // Treemap is the default view
    await snapEl(panel, 'usage-attribution');
  });

  test('selected cost attribution', async ({ page }) => {
    const panel = page.locator('.attribution-panel');
    const tile = panel.locator('.tile').first();
    await expect(tile).toBeVisible();
    await tile.click();
    await expect(tile).toHaveAttribute('aria-pressed', 'true');
    await expect(panel.getByRole('button', { name: 'Clear selection', exact: true })).toBeVisible();
    await expect(page.locator('.usage-content')).toHaveAttribute('aria-busy', 'false');
    await snapEl(panel, 'usage-attribution-selected');
  });

  test('top sessions by cost', async ({ page }) => {
    const panel = page.locator(
      '.chart-panel:has(.top-sessions-container)'
    );
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'usage-top-sessions');
  });

  test('cache efficiency panel', async ({ page }) => {
    const panel = page.locator('.chart-panel:has(.cache-panel)');
    await expect(panel).toBeVisible({ timeout: 5_000 });
    await panel.scrollIntoViewIfNeeded();
    await page.waitForTimeout(500);
    await snapEl(panel, 'usage-cache-efficiency');
  });

  test('model filter dropdown open', async ({ page }) => {
    // Click the Model filter trigger in the toolbar
    const modelDropdown = page.locator(
      '.usage-toolbar .kit-filter-dropdown',
      { hasText: 'Model' }
    );
    const trigger = modelDropdown.locator('.kit-filter-dropdown__btn');
    await expect(trigger).toBeVisible({ timeout: 5_000 });
    await trigger.click();
    await modelDropdown.locator('.kit-filter-dropdown__panel').waitFor(
      { state: 'visible', timeout: 5_000 }
    );
    await page.waitForTimeout(300);
    await snap(page, 'usage-filter-dropdown');
    await page.keyboard.press('Escape');
  });
});

// ── Recent Edits ────────────────────────────────────────

test.describe('Recent Edits', () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize(FULL);
    await waitForApp(page);
  });

  test('recent edits feed', async ({ page }) => {
    // Recent Edits is a top-level route reached from the More menu.
    // Navigate directly, then expand the first file row so the
    // screenshot shows both the grouped feed and a file's edits.
    await page.goto('/recent-edits');
    await page.waitForSelector('.recent-edits-page', {
      timeout: 10_000,
    });
    await page.waitForSelector('.re-file-row', { timeout: 10_000 });

    const firstRow = page.locator('.re-file-row').first();
    await firstRow.click();
    await page.waitForSelector('.re-edits', { timeout: 5_000 });
    await page.waitForTimeout(500);

    await snap(page, 'recent-edits');
  });
});

// ── Friction Log ────────────────────────────────────────

test.describe('Friction Log', () => {
  const DATE = new Date(CAPTURE_NOW.getTime() - 86_400_000)
    .toISOString()
    .slice(0, 10);
  const PREVIOUS = new Date(CAPTURE_NOW.getTime() - 2 * 86_400_000)
    .toISOString()
    .slice(0, 10);
  const FIRST = 'fl1:' + 'a'.repeat(64);
  const SECOND = 'fl1:' + 'b'.repeat(64);

  function finding(overrides: Record<string, unknown>) {
    return {
      kind: 'correction',
      detector: 'correction.coding',
      subject_id: 'session-a',
      subject_kind: 'session',
      title: '',
      fingerprint: 'fl1:' + 'c'.repeat(64),
      text: '',
      tool_name: '',
      label: '',
      evidence: '',
      message_ordinal: 3,
      call_index: null,
      occurred_at: null,
      seat: '',
      agent: 'claude',
      machine: '',
      persona: '',
      channel: '',
      session_url: '',
      ...overrides,
    };
  }

  const signals = [
    finding({
      kind: 'error',
      detector: 'error',
      subject_id: 'session-b',
      tool_name: 'Bash',
      title: 'make test exited 2: missing fixture',
      text: 'make test exited 2: missing fixture',
      fingerprint: FIRST,
      message_ordinal: 14,
    }),
    finding({
      kind: 'workaround',
      detector: 'workaround',
      title: 'Skipped the failing migration test',
      text: 'Skipped the failing migration test for now',
      fingerprint: SECOND,
      message_ordinal: 21,
    }),
    finding({
      title: 'Use the existing retry helper',
      text: 'No, use the existing retry helper',
      message_ordinal: 7,
    }),
    finding({
      kind: 'interruption',
      detector: 'interruption',
      subject_id: 'session-b',
      fingerprint: 'fl1:' + 'd'.repeat(64),
      message_ordinal: 9,
    }),
  ];

  const pattern = {
    kind: 'error',
    last_ordinal: 14,
    last_seen_date: DATE,
    last_subject_id: 'session-b',
  };

  const digest = {
    date: DATE,
    timezone: CORPUS.timezone || 'UTC',
    rules_version: 'friction-v1',
    built_at: DATE + 'T23:59:00Z',
    revision: 1,
    sessions_scanned: 18,
    markdown_sha256: '0'.repeat(64),
    summary: {
      date: DATE,
      schema_version: 1,
      sessions_scanned: 18,
      corrections: 1,
      errors: 1,
      workarounds: 1,
      deferrals: 0,
      patterns: 0,
      frustrations: 0,
      interruptions: 1,
      p0_alerts: { Bash: ['session-a', 'session-b', 'session-c'] },
    },
    signals,
    p0_alerts: [
      { tool: 'Bash', subject_ids: ['session-a', 'session-b', 'session-c'] },
    ],
    patterns: [
      {
        ...pattern,
        fingerprint: FIRST,
        title: 'make test exited 2: missing fixture',
        first_seen_date: '2026-03-24',
        occurrence_count: 9,
        session_count: 5,
        issue: {
          issue_uid: 'issue-1',
          linked_at: DATE + 'T12:00:00Z',
          qualified_id: 'project-a#42',
          source: 'filed',
        },
      },
      {
        ...pattern,
        kind: 'workaround',
        fingerprint: SECOND,
        title: 'Skipped the failing migration test',
        first_seen_date: DATE,
        last_ordinal: 21,
        last_subject_id: 'session-a',
        occurrence_count: 2,
        session_count: 2,
      },
    ],
    sessions: {
      'session-a': { agent: 'claude', project: 'project-a', display_name: 'Add retry handling' },
      'session-b': { agent: 'codex', project: 'project-a', display_name: 'Fix fixture loading' },
      'session-c': { agent: 'claude', project: 'project-b', display_name: 'Update build scripts' },
    },
  };

  test('daily digest', async ({ page }) => {
    await page.route('**/api/v1/version', async (route) => {
      const response = await route.fetch();
      await route.fulfill({
        response,
        json: {
          ...(await response.json()),
          friction_available: true,
          friction_build_allowed: true,
          friction_readable: true,
        },
      });
    });
    await page.route('**/api/v1/kata/status', (route) =>
      route.fulfill({ json: { project: 'project-a', state: 'ready' } })
    );
    await page.route('**/api/v1/friction/**', async (route) => {
      const path = new URL(route.request().url()).pathname.replace(/\/+$/, '');
      const item = (date: string) => ({
        date,
        timezone: digest.timezone,
        rules_version: digest.rules_version,
        built_at: date + 'T23:59:00Z',
        revision: 1,
        sessions_scanned: 18,
      });
      if (path.endsWith('/friction/digests')) {
        await route.fulfill({ json: { digests: [item(DATE), item(PREVIOUS)] } });
      } else if (path.endsWith('/friction/digests/' + DATE)) {
        await route.fulfill({ json: digest });
      } else if (path.endsWith('/friction/digests/' + DATE + '/md')) {
        await route.fulfill({ contentType: 'text/markdown', body: '# Friction Log\n' });
      } else {
        await route.fulfill({ status: 404, json: { detail: 'unmocked ' + path } });
      }
    });

    await page.setViewportSize(FULL);
    await page.goto('/friction?date=' + DATE);
    const friction = page.locator('.friction-page');
    await expect(friction.getByRole('heading', { level: 1 })).toContainText(DATE, {
      timeout: 15_000,
    });
    await expect(friction).toContainText('make test exited 2');
    await page.waitForTimeout(500);
    await snap(page, 'friction-log');
  });
});
