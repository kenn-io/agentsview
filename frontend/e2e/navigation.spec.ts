import { test, expect } from "@playwright/test";
import { SessionsPage } from "./pages/sessions-page";
import { measureRows } from "./helpers/row-fit";

test.describe("Navigation", () => {
  let sp: SessionsPage;

  test.beforeEach(async ({ page }) => {
    sp = new SessionsPage(page);
    await sp.goto();
  });

  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: "wait" });
  });

  test("keyboard ] navigates to next session", async () => {
    await sp.sessionItems.first().click();
    await expect(sp.sessionItems.first()).toHaveClass(/active/);

    await sp.pressNextSessionShortcut();
    await expect(sp.sessionItems.nth(1)).toHaveClass(/active/);
  });

  test("keyboard [ navigates to previous session", async () => {
    await sp.sessionItems.nth(1).click();
    await expect(sp.sessionItems.nth(1)).toHaveClass(/active/);

    await sp.pressPreviousSessionShortcut();
    await expect(sp.sessionItems.first()).toHaveClass(/active/);
  });

  test("analytics page shows when no session selected", async () => {
    await expect(sp.analyticsPage).toBeVisible();
    await expect(sp.analyticsToolbar).toBeVisible();
    await expect(sp.exportBtn).toContainText("Export CSV");
  });

  test("search result for an unlisted session keeps the breadcrumb project (#1190)", async ({
    page,
  }) => {
    // The target stays off the sidebar index page, as with a paginated
    // or filtered index in production. Search still finds it; opening
    // the result hydrates it by ID, and the index reload that entering
    // the sessions route triggers must not drop the hydrated row after
    // the detail fetch lands.
    const sessionId = "test-session-duration-subagent-1";
    await page.goto("/usage");
    await page.route("**/api/v1/sessions/sidebar-index**", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      body.sessions = body.sessions.filter((s: { id: string }) => s.id !== sessionId);
      await new Promise((resolve) => setTimeout(resolve, 500));
      await route.fulfill({ response, json: body });
    });

    await expect(page.locator(".kit-top-bar")).toBeVisible();
    await page.keyboard.press("ControlOrMeta+k");
    const input = page.locator(".palette-input");
    await expect(input).toBeVisible();
    await input.fill("synchronous DB read");

    const result = page
      .locator(".palette-item", {
        hasText: "synchronous DB read",
      })
      .first();
    await expect(result).toBeVisible();
    const indexReloaded = page.waitForResponse("**/api/v1/sessions/sidebar-index**");
    await result.click();

    await expect(page).toHaveURL(new RegExp(`/sessions/${sessionId}`));
    await indexReloaded;
    await expect(page.locator(".breadcrumb-current")).toHaveText(/project-duration/);
  });

  test("subagent cost rollup", async ({ page }, testInfo) => {
    await page.route("**/api/v1/sessions/*/usage**", async (route) => {
      const rollup = new URL(route.request().url()).searchParams.get("rollup");
      const complete = route.request().url().includes("test-session-mixed-content-7");
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          session_id: "test-session-mixed-content-7",
          agent: "claude",
          project: "project",
          total_output_tokens: 0,
          peak_context_tokens: 0,
          has_token_data: false,
          cost: { microdollars: 1_000_000 },
          has_cost: true,
          models: [],
          unpriced_models: [],
          breakdown_count: 0,
          breakdown: [],
          server_running: true,
          ...(rollup === "true"
            ? {
                has_rollup_cost: complete,
                ...(complete ? { rollup_cost: { microdollars: 3_000_000 } } : {}),
                rollup_subagent_count: 1,
              }
            : {}),
        }),
      });
    });

    const selected = page.locator('.session-item[data-session-id="test-session-mixed-content-7"]');
    await selected.click();
    for (const width of [1280, 768, 400]) {
      await page.setViewportSize({ width, height: 800 });
      await expect(page.locator(".cost-badge")).toContainText("Total");
      await expect(page.locator(".cost-badge")).toContainText("$3.00");
      await expect(page.locator(".cost-badge")).toHaveAttribute(
        "title",
        "Total cost including 1 subagent",
      );
      await page.screenshot({
        path: testInfo.outputPath(`subagent-cost-rollup-${width}.png`),
      });
    }

    await page.setViewportSize({ width: 1280, height: 800 });
    const fallback = page
      .locator('.session-item:visible:not([data-session-id="test-session-mixed-content-7"])')
      .first();
    await fallback.click();
    await expect(page.locator(".cost-badge")).toContainText("$1.00");
    await expect(page.locator(".cost-badge")).not.toContainText("Total");
  });

  test("Shift+J and Shift+K navigate visible user prompts", async ({ page }, testInfo) => {
    const sessionId = "test-session-mixed-content-7";
    const session = page.locator(`.session-item[data-session-id="${sessionId}"]`);
    await expect(session).toHaveCount(1);
    await session.click();
    await expect(session).toHaveClass(/active/);
    await expect(sp.scroller).toHaveAttribute("data-messages-session-id", sessionId);
    await expect(sp.messageRows).toHaveCount(6);

    const users = sp.messageRows.filter({
      has: page.locator(".message.is-user"),
    });
    await users.first().click();
    await expect(users.first()).toHaveClass(/selected/);

    const assistants = sp.messageRows.filter({
      has: page.locator(".message:not(.is-user)"),
    });
    await page.keyboard.press("j");
    await expect(assistants.first()).toHaveClass(/selected/);
    await users.first().click();

    await page.keyboard.press("Shift+J");
    await expect(users.nth(1)).toHaveClass(/selected/);
    await page.keyboard.press("Shift+K");
    await expect(users.first()).toHaveClass(/selected/);

    await users.nth(1).click();
    await sp.toggleSortOrder();
    await expect(users.nth(1)).toHaveClass(/selected/);
    await page.keyboard.press("Shift+J");
    await expect(users.nth(2)).toHaveClass(/selected/);
    await users.nth(1).click();
    await page.keyboard.press("Shift+K");
    await expect(users.nth(0)).toHaveClass(/selected/);

    await page.keyboard.press("?");
    await expect(page.getByText("Next user prompt")).toBeVisible();
    await expect(page.getByText("Previous user prompt")).toBeVisible();

    const shortcutsModal = page.getByRole("dialog", {
      name: "Keyboard shortcuts",
    });
    for (const width of [1280, 768, 400]) {
      await page.setViewportSize({ width, height: 800 });
      const box = await shortcutsModal.boundingBox();
      expect(box).not.toBeNull();
      expect(box!.x).toBeGreaterThanOrEqual(0);
      expect(box!.x + box!.width).toBeLessThanOrEqual(width);
      await page.screenshot({
        path: testInfo.outputPath(`shortcuts-${width}.png`),
      });
    }
  });
});

test.describe("Top bar current tab", () => {
  // Wide enough that the ten tabs never collapse into the dropdown.
  test.use({ viewport: { width: 1600, height: 900 } });

  async function tabLooks(page: import("@playwright/test").Page) {
    const tabs = page.locator(".kit-top-bar__tabs .kit-top-bar__tab");
    await expect(tabs.first()).toBeVisible();
    // Park the pointer away from the bar so no tab is hovered.
    await page.mouse.move(800, 600);
    return tabs.evaluateAll((els) =>
      els.map((el) => {
        const s = getComputedStyle(el);
        return {
          label: el.textContent?.trim() ?? "",
          look: `${s.backgroundColor}|${s.boxShadow}|${s.color}`,
        };
      }),
    );
  }

  test("marks the route's tab on a tab page", async ({ page }) => {
    await page.goto("/sessions");
    const tabs = await tabLooks(page);
    const sessions = tabs.find((t) => t.label === "Sessions");
    const others = tabs.filter((t) => t.label !== "Sessions");
    expect(others.every((t) => t.look !== sessions?.look)).toBe(true);
  });

  test("shows no tab as current on Settings", async ({ page }) => {
    await page.goto("/settings");
    const tabs = await tabLooks(page);
    expect(new Set(tabs.map((t) => t.look)).size).toBe(1);
    await expect(page.locator('[aria-current="page"]')).toHaveCount(0);

    // Leaving Settings for the tab the bar would fall back to marks it again.
    await page
      .getByRole("navigation", { name: "Primary navigation" })
      .getByRole("button", { name: "Sessions", exact: true })
      .click();
    await expect(page.locator('[aria-current="page"]')).toHaveText("Sessions");
  });

  test("shows a neutral collapsed menu on Settings", async ({ page }) => {
    // Ten destinations do not fit at this width, so the tabs collapse.
    await page.setViewportSize({ width: 1000, height: 700 });
    await page.goto("/settings");
    const trigger = page.locator(".kit-top-bar__nav-select .kit-select-dropdown__trigger");
    await expect(trigger).toHaveText("—");
    await expect(trigger).toHaveAccessibleName("Primary navigation: —");
    await expect(page.locator('[aria-current="page"]')).toHaveCount(0);

    // The open menu presents no destination as selected: kit-ui holds the
    // selection on a disabled "—" placeholder, so every enabled option has
    // no check, no selected colour or weight, and no aria-selected.
    await page.mouse.move(0, 0);
    await trigger.click();
    const options = page.locator(".kit-top-bar__nav-select [role=option]:enabled");
    await expect(options.first()).toBeVisible();
    await expect(
      page.locator(".kit-top-bar__nav-select [role=option][aria-selected=true]:enabled"),
    ).toHaveCount(0);
    await expect(
      page.locator(
        ".kit-top-bar__nav-select [role=option]:enabled .kit-select-dropdown__check svg:visible",
      ),
    ).toHaveCount(0);
    // Move the highlight off Sessions so it is measured at rest.
    await options.last().hover();
    await expect(options.first()).not.toHaveClass(/highlighted/);
    const looks = await options.evaluateAll((els) =>
      els
        .filter((el) => !el.matches(".highlighted, :disabled"))
        .map((el) => `${getComputedStyle(el).color} ${getComputedStyle(el).fontWeight}`),
    );
    expect(looks.length).toBeGreaterThan(1);
    expect(new Set(looks).size).toBe(1);
  });
});

test.describe("phone top bar", () => {
  test.use({ hasTouch: true, isMobile: true });

  type Page = import("@playwright/test").Page;
  type Locator = import("@playwright/test").Locator;

  const SESSION = "/sessions/test-session-small-5";

  // A trial tap runs Playwright's hit test, so it fails on a covered control.
  async function takesOwnTaps(controls: Locator[]) {
    for (const control of controls) await control.tap({ trial: true });
  }

  async function expectNothingPastScreenEdges(page: Page) {
    // FitStages keeps a hidden probe stage that is allowed to be wider.
    const offscreen = await page.locator(".kit-top-bar, .session-breadcrumb").evaluateAll((bars) =>
      bars
        .flatMap((bar) => Array.from(bar.querySelectorAll("button")))
        .filter((b) => b.getClientRects().length > 0 && getComputedStyle(b).visibility !== "hidden")
        // The details strip scrolls sideways, so its items may sit past the edge.
        .filter((b) => !b.closest(".meta-groups"))
        .filter((b) => {
          const box = b.getBoundingClientRect();
          return box.left < -0.5 || box.right > window.innerWidth + 0.5;
        })
        .map((b) => b.getAttribute("aria-label") ?? b.textContent?.trim()),
    );
    expect(offscreen).toEqual([]);
  }

  async function expectPageNameWhole(page: Page, name: string) {
    const value = page.locator(".kit-top-bar__nav-select .kit-select-dropdown__value");
    await expect(value).toHaveText(name);
    expect(await value.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(0);
  }

  function barButtons(page: Page) {
    const bar = page.locator(".kit-top-bar");
    return [
      bar.getByRole("button", { name: "Search sessions...", exact: true }),
      bar.getByRole("button", { name: "Sync sessions", exact: true }),
      bar.getByRole("button", { name: /^More actions/ }),
    ];
  }

  function sessionControls(page: Page) {
    const header = page.locator(".session-breadcrumb");
    return [
      header.locator(".view-trigger"),
      header.getByRole("button", { name: "Follow latest messages", exact: true }),
      header.getByRole("button", { name: /^Toggle sort order/ }),
    ];
  }

  async function boxOf(control: Locator) {
    return (await control.boundingBox())!;
  }

  const middle = (box: { y: number; height: number }) => box.y + box.height / 2;

  // The two ends of the phone layout.
  for (const width of [360, 640]) {
    test(`a session fits its title, details, and actions in two rows at ${width}px`, async ({
      page,
    }) => {
      await page.setViewportSize({ width, height: 844 });
      await page.goto(SESSION);
      await takesOwnTaps([...barButtons(page), ...sessionControls(page)]);
      await expectPageNameWhole(page, "Sessions");
      await expectNothingPastScreenEdges(page);

      // Menu button, page menu, then the actions flush right on the same row.
      const menu = await boxOf(page.locator(".kit-top-bar .hamburger"));
      const picker = await boxOf(page.locator(".kit-top-bar__nav-select"));
      expect([menu.x, menu.width, menu.height]).toEqual([4, 44, 44]);
      expect(picker.x).toBeCloseTo(menu.x + menu.width, 0);
      let edge: number | undefined;
      for (const control of barButtons(page)) {
        const box = await boxOf(control);
        expect([box.width, box.height]).toEqual([40, 40]);
        expect(middle(box)).toBeCloseTo(middle(menu), 0);
        if (edge !== undefined) expect(box.x).toBeCloseTo(edge, 0);
        edge = box.x + box.width;
      }
      expect(edge).toBeCloseTo(width - 4, 0);
      expect((await boxOf(page.locator(".kit-top-bar"))).height).toBe(44);

      const header = page.locator(".session-breadcrumb");
      const actions = header.getByRole("button", { name: "Session actions", exact: true });
      await takesOwnTaps([actions]);
      const back = await boxOf(header.locator(".breadcrumb-link"));
      const title = await boxOf(header.locator(".breadcrumb-current"));
      for (const control of sessionControls(page)) {
        expect(middle(await boxOf(control))).toBeCloseTo(middle(title), 0);
      }
      // The second row starts under the back link.
      const details = await boxOf(header.locator(".meta-groups"));
      expect(details.x).toBeCloseTo(back.x, 0);
      const meta = await boxOf(header.locator(".breadcrumb-meta"));
      expect(middle(await boxOf(actions))).toBeCloseTo(middle(meta), 0);
      expect((await boxOf(header)).height).toBe(77);
    });
  }

  test("the longest English page name shows whole at 390px", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto("/recent-edits");
    await expectPageNameWhole(page, "Recent Edits");
    await takesOwnTaps(barButtons(page));
  });

  // French has the widest page name among the interface languages.
  test("a page name too long for the row ends in an ellipsis", async ({ page }) => {
    await page.addInitScript(() => localStorage.setItem("agentsview-locale", "fr"));
    await page.setViewportSize({ width: 320, height: 844 });
    await page.goto("/recent-edits");
    const value = page.locator(".kit-top-bar__nav-select .kit-select-dropdown__value");
    await expect(value).toHaveText("Modifications récentes");
    await expect(value).toHaveCSS("text-overflow", "ellipsis");
    // Cut short, but with room for at least five characters.
    const shown = await value.evaluate((el) => ({
      cut: el.scrollWidth > el.clientWidth,
      chars: el.clientWidth / Number.parseFloat(getComputedStyle(el).fontSize),
    }));
    expect(shown.cut).toBe(true);
    expect(shown.chars).toBeGreaterThan(3);
    await expectNothingPastScreenEdges(page);
  });

  for (const width of [641, 760]) {
    test(`the session controls share the title's row at ${width}px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 844 });
      await page.goto(SESSION);
      await takesOwnTaps(sessionControls(page));
      await expectNothingPastScreenEdges(page);

      const title = (await page.locator(".breadcrumb-current").boundingBox())!;
      expect(title.width).toBeGreaterThan(0);
      for (const control of sessionControls(page)) {
        const box = (await control.boundingBox())!;
        const middle = box.y + box.height / 2;
        expect(middle).toBeGreaterThan(title.y);
        expect(middle).toBeLessThan(title.y + title.height);
      }
    });
  }

  test("a session keeps every control inside a 360px screen at 200% zoom", async ({ page }) => {
    await page.addInitScript(() => localStorage.setItem("agentsview-zoom-level", "200"));
    await page.setViewportSize({ width: 360, height: 844 });
    await page.goto(SESSION);
    await expect(page.locator("html")).toHaveCSS("zoom", "2");
    await takesOwnTaps(barButtons(page));
    await expectNothingPastScreenEdges(page);
  });

  const longModel = "us.anthropic.claude-sonnet-4-5-20250929-v1:0";

  async function openBusySession(page: Page, width: number) {
    const id = "test-session-duration-showcase";
    await page.route(`**/api/v1/sessions/${id}`, async (route) => {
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
    await page.route("**/api/v1/sessions/*/messages*", async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      for (const message of body.messages) {
        if (message.role !== "assistant") continue;
        message.model = longModel;
        message.reasoning_effort = "medium";
      }
      await route.fulfill({ response, json: body });
    });
    await page.setViewportSize({ width, height: 844 });
    await page.goto(`/sessions/${id}`);
    const header = page.locator(".session-breadcrumb");
    for (const selector of [
      ".cost-badge",
      ".grade-badge",
      ".malformed-badge",
      ".token-badge--mobile",
      ".open-group",
    ]) {
      await expect(header.locator(selector)).toBeVisible();
    }
    return header;
  }

  test("tapping the model reveals its full name and effort at 320px", async ({ page }) => {
    const header = await openBusySession(page, 320);
    const model = header.locator("button.model-badge");
    const name = model.locator(".model-badge__model");
    await expect(name).toHaveText(longModel);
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
    await model.tap();
    const panel = page.getByRole("dialog", { name: "Model" });
    await expect(panel).toContainText(longModel);
    await expect(panel).toContainText("medium");
    await expect(panel).toBeInViewport({ ratio: 1 });
    await page.keyboard.press("Escape");
    await expect(panel).toBeHidden();
    await expect(header).toBeVisible();
  });

  for (const width of [320, 390]) {
    test(`cost and grade stay in view as details scroll at ${width}px`, async ({ page }) => {
      const header = await openBusySession(page, width);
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

    test(`the header actions stay put while the session loads at ${width}px`, async ({ page }) => {
      const gate = Promise.withResolvers<void>();
      for (const url of ["**/api/v1/sessions/*/messages*", "**/api/v1/sessions/*/usage**"]) {
        await page.route(url, async (route) => {
          await gate.promise;
          await route.continue();
        });
      }
      await page.setViewportSize({ width, height: 844 });
      await page.goto("/sessions/test-session-duration-showcase");
      const find = page.locator(".session-breadcrumb .find-btn");
      await expect(find).toBeVisible();
      await expect(page.locator(".session-breadcrumb .open-group")).toBeVisible();
      const model = page.locator(".session-breadcrumb .model-badge");
      await expect(model).toBeHidden();
      const before = (await boxOf(find)).y;
      gate.resolve();
      await expect(model).toBeVisible();
      await expect(page.locator(".session-breadcrumb .cost-badge")).toBeVisible();
      expect((await boxOf(find)).y).toBe(before);
    });
  }

  test("keyboard focus stays in the top bar across the phone breakpoint", async ({ page }) => {
    const bar = page.locator(".kit-top-bar");
    const search = bar.getByRole("button", { name: /^Search sessions/ }).filter({ visible: true });
    const more = bar.getByRole("button", { name: "More actions" });
    const resize = (width: number) => page.setViewportSize({ width, height: 844 });
    await resize(390);
    await page.goto("/sessions");

    await search.focus();
    // 700px shows the search icon and 1600px the full field.
    for (const width of [700, 1600, 390, 1600]) {
      await resize(width);
      await expect(search).toBeFocused();
    }

    for (const name of [/^Change theme/, "Settings", "Keyboard shortcuts", "AgentsView"]) {
      await resize(700);
      // CSS shows Home before the app sees the new width. Settings renders only
      // once it has; going back to 390px sooner looks like no change at all.
      await expect(bar.getByRole("button", { name: "Settings", exact: true })).toBeVisible();
      await bar.getByRole("button", { name, exact: true }).focus();
      await resize(390);
      await expect(more).toBeFocused();
    }

    await more.press("Enter");
    await page.getByRole("menuitem", { name: "Settings" }).focus();
    await resize(700);
    await expect(page.getByRole("menu")).toBeFocused();
  });

  test("a running browser import shows on More actions at 360px", async ({ page }) => {
    await page.route("**/api/v1/import/claude-ai/chrome", (route) =>
      route.fulfill({ json: { connected: true } }),
    );
    // Never answered, so the browser import stays running.
    await page.route("**/api/v1/import/claude-ai/sync*", () => {});
    await page.setViewportSize({ width: 360, height: 844 });
    await page.goto("/sessions");
    const bar = page.locator(".kit-top-bar");

    await bar.getByRole("button", { name: "More actions" }).tap();
    await page.getByRole("menuitem", { name: "Import conversations" }).tap();
    const dialog = page.getByRole("dialog");
    await dialog.getByRole("button", { name: "Claude.ai" }).tap();
    await dialog.getByRole("button", { name: "Sync", exact: true }).tap();
    await expect(dialog.getByRole("button", { name: "Stop" })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();

    const more = bar.getByRole("button", { name: /^More actions: Claude\.ai Sync is running/ });
    await expect(more.locator(".sync-spinner")).toBeVisible();
    await takesOwnTaps(barButtons(page));
    await expectPageNameWhole(page, "Sessions");
    await expectNothingPastScreenEdges(page);

    await more.tap();
    await page.getByRole("menuitem", { name: "Import conversations" }).tap();
    await expect(dialog.getByRole("button", { name: "Stop" })).toBeVisible();
  });
});

test.describe("Project picker", () => {
  const projects = Array.from({ length: 60 }, (_, i) => ({
    name: `project-${String(i).padStart(2, "0")}`,
    session_count: 10,
  }));

  async function openPicker(page: import("@playwright/test").Page) {
    await page.route("**/api/v1/projects*", (route) => route.fulfill({ json: { projects } }));
    await page.goto("/sessions");
    await page.locator(".project-picker .kit-typeahead__trigger").click();
    // "All Projects" is there before the projects load; wait for the rest
    // so the list is measured at its full length.
    await expect(page.locator(".kit-typeahead__option")).toHaveCount(projects.length + 1);
  }

  test("the open filter field sits above the collapsed navigation and search", async ({ page }) => {
    // Ten destinations do not fit at this width, so the tabs collapse.
    await page.setViewportSize({ width: 1400, height: 700 });
    await openPicker(page);
    await expect(page.locator(".kit-top-bar__nav-select")).toBeVisible();
    const hits = await page.locator(".kit-typeahead__input").evaluate((input) => {
      const r = input.getBoundingClientRect();
      return [0.1, 0.5, 0.9].map((f) => {
        const hit = document.elementFromPoint(r.left + r.width * f, r.top + r.height / 2);
        return !!hit && input.closest(".kit-typeahead")!.contains(hit);
      });
    });
    expect(hits).toEqual([true, true, true]);
  });

  for (const zoom of ["100", "150"]) {
    test(`the list shows only whole rows at ${zoom}% zoom`, async ({ page }) => {
      await page.addInitScript(
        (value) => localStorage.setItem("agentsview-zoom-level", value),
        zoom,
      );
      await page.setViewportSize({ width: 1400, height: 700 });
      await openPicker(page);
      const layout = await page.locator(".kit-typeahead__body").evaluate((body) => {
        const box = body.getBoundingClientRect();
        const rows = [...body.querySelectorAll(".kit-typeahead__option")]
          .map((row) => row.getBoundingClientRect())
          .filter((row) => row.bottom > box.top + 0.5 && row.top < box.bottom - 0.5);
        const panel = body.closest(".kit-typeahead__panel")!.getBoundingClientRect();
        return {
          rows: rows.length,
          lastCut: rows.at(-1)!.bottom - box.bottom,
          bodyInsidePanel: box.bottom <= panel.bottom + 0.5,
        };
      });
      expect(layout.rows).toBeGreaterThan(3);
      expect(layout.lastCut, JSON.stringify(layout)).toBeLessThanOrEqual(0.5);
      expect(layout.bodyInsidePanel).toBe(true);
    });
  }

  async function openWith(
    page: import("@playwright/test").Page,
    list: { name: string; session_count: number }[],
  ) {
    await page.route("**/api/v1/projects*", (route) => route.fulfill({ json: { projects: list } }));
    await page.goto("/sessions");
    const tabs = page.locator(".kit-top-bar__tab");
    await expect(tabs.first()).toBeVisible();
    const tabBoxes = () => tabs.evaluateAll((els) => els.map((el) => el.getBoundingClientRect().x));
    const before = await tabBoxes();
    await page.locator(".project-picker .kit-typeahead__trigger").click();
    const options = page.locator(".kit-typeahead__option");
    await expect(options).toHaveCount(list.length + 1);
    // The field opens over the tabs without moving them.
    expect(await tabBoxes()).toEqual(before);
    const field = (await page.locator(".project-picker .kit-typeahead__input").boundingBox())!;
    const panel = (await page.locator(".kit-typeahead__panel").boundingBox())!;
    expect(Math.abs(panel.width - field.width)).toBeLessThanOrEqual(1);
    expect(Math.abs(panel.x - field.x)).toBeLessThanOrEqual(1);
    const rows = await measureRows(options);
    return { field, rows };
  }

  test("the picker returns to its closed width however it closes", async ({ page }) => {
    const long = "an-unusually-long-project-name-from-a-deeply-nested-monorepo";
    const { field } = await openWith(page, [
      { name: "api", session_count: 3 },
      { name: long, session_count: 12 },
    ]);
    expect(field.width).toBe(340);
    const picker = page.locator(".project-picker .kit-typeahead");
    const trigger = picker.locator(".kit-typeahead__trigger");
    const options = page.locator(".kit-typeahead__option");
    const expectClosed = async (label: string) => {
      await expect(options).toHaveCount(0);
      // The trigger also holds hidden sizers with every option's name.
      await expect(trigger.locator(".kit-typeahead__value-label")).toHaveText(label);
      expect((await picker.boundingBox())!.width).toBe(128);
      expect((await trigger.boundingBox())!.width).toBe(128);
    };
    for (const pick of ["api", long, "All Projects"]) {
      await options.filter({ hasText: pick }).click();
      await expectClosed(pick);
      await trigger.click();
      await expect(options).toHaveCount(3);
    }
    await page.keyboard.press("Escape");
    await expectClosed("All Projects");
  });

  test("the open field fits short project names", async ({ page }) => {
    const { field, rows } = await openWith(page, [
      { name: "api", session_count: 3 },
      { name: "web", session_count: 12 },
    ]);
    expect(rows.filter((row) => row.clipped)).toEqual([]);
    // As wide as the widest row and its padding, not the 340px cap.
    const widest = Math.max(...rows.map((row) => row.width));
    expect(field.width).toBeGreaterThanOrEqual(128);
    expect(field.width).toBeLessThanOrEqual(Math.max(128, widest + 40));
    expect(field.width).toBeLessThan(300);
  });

  test("the open field stops at 340px for a long project name", async ({ page }) => {
    const { field } = await openWith(page, [
      { name: "api", session_count: 3 },
      { name: "an-unusually-long-project-name-from-a-deeply-nested-monorepo", session_count: 12 },
    ]);
    expect(Math.abs(field.width - 340)).toBeLessThanOrEqual(1);
  });
});

for (const width of [320, 375]) {
  test(`search results keep titles readable and stay inside the palette at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 800 });
    await page.goto("/usage");
    await expect(page.locator(".kit-top-bar")).toBeVisible();
    await page.keyboard.press("ControlOrMeta+k");
    const input = page.locator(".palette-input");
    await expect(input).toBeVisible();
    await input.fill("synchronous DB read");
    const items = page.locator(".palette-item", { hasText: "synchronous DB read" });
    await expect(items.first()).toBeVisible();
    const rows = await items.evaluateAll((els) =>
      els.map((row) => {
        const box = row.getBoundingClientRect();
        const body = row.querySelector(".item-body")!.getBoundingClientRect();
        const parts = [...row.children].map((c) => c.getBoundingClientRect());
        return {
          bodyShare: body.width / box.width,
          inside: parts.every((p) => p.left >= box.left - 0.5 && p.right <= box.right + 0.5),
        };
      }),
    );
    for (const row of rows) {
      // The title and snippet keep most of the row.
      expect(row.bodyShare, JSON.stringify(row)).toBeGreaterThanOrEqual(0.6);
      expect(row.inside, JSON.stringify(row)).toBe(true);
    }
  });
}
