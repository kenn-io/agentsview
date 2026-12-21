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
    test(`a session keeps one top row and two header rows at ${width}px`, async ({ page }) => {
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
      expect((await boxOf(actions)).y).toBeGreaterThanOrEqual(title.y + title.height);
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

  test("a press on a More actions item after keyboard navigation clicks that item at 200% zoom", async ({
    page,
  }) => {
    await page.addInitScript(() => localStorage.setItem("agentsview-zoom-level", "200"));
    await page.setViewportSize({ width: 360, height: 844 });
    await page.goto(SESSION);
    await page.getByRole("button", { name: /^More actions/ }).click();
    const menu = page.locator(".kit-menu__content");
    await expect(menu.getByRole("menuitem", { name: /visible blocks/ })).toBeVisible();

    // Park the pointer near the menu's bottom, then move focus by keyboard so
    // the menu scrolls an item under the still pointer.
    const box = (await menu.boundingBox())!;
    const x = box.x + box.width / 2;
    const y = box.y + box.height - 25;
    await page.mouse.move(x, y - 3);
    await page.mouse.move(x, y);
    await menu.evaluate((el) => (el.scrollTop = 0));
    await page.keyboard.press("ArrowDown");
    await expect.poll(() => menu.evaluate((el) => el.scrollTop)).toBeGreaterThan(0);

    // Pressing without moving must not scroll the menu away from the item.
    const pressed = await menu.evaluate(
      (el, point) => {
        const item = document.elementFromPoint(point.x, point.y)?.closest(".kit-menu__item");
        const record = {
          scrollTop: el.scrollTop,
          label: item?.textContent?.trim() ?? "",
          clicked: "",
          clickedScrollTop: -1,
        };
        el.addEventListener(
          "click",
          (event) => {
            record.clicked =
              (event.target as HTMLElement).closest(".kit-menu__item")?.textContent?.trim() ?? "";
            record.clickedScrollTop = el.scrollTop;
          },
          { capture: true, once: true },
        );
        (window as unknown as { __menuPress: typeof record }).__menuPress = record;
        return record.label;
      },
      { x, y },
    );
    expect(pressed).not.toBe("");
    await page.mouse.down();
    await page.mouse.up();
    const record = await page.evaluate(
      () =>
        (
          window as unknown as {
            __menuPress: { scrollTop: number; clicked: string; clickedScrollTop: number };
          }
        ).__menuPress,
    );
    expect(record.clicked).toBe(pressed);
    expect(record.clickedScrollTop).toBe(record.scrollTop);
  });

  test("fast keyboard steps keep the focused More actions item clear of the scroll fade at 200% zoom", async ({
    page,
  }) => {
    await page.addInitScript(() => localStorage.setItem("agentsview-zoom-level", "200"));
    await page.setViewportSize({ width: 360, height: 844 });
    await page.goto(SESSION);
    await page.getByRole("button", { name: /^More actions/ }).click();
    const menu = page.locator(".kit-menu__content");
    await expect(menu.getByRole("menuitem", { name: /visible blocks/ })).toBeVisible();

    // To the last item, and wait for the menu's fade to follow.
    await page.keyboard.press("End");
    await expect(menu).toHaveAttribute("data-kit-scroll-fade-top", "");
    await expect(menu).not.toHaveAttribute("data-kit-scroll-fade-bottom", "");

    // Back up and down again before the next frame, so the fade attributes
    // still describe the end of the list.
    const clearance = await menu.evaluate(async (el) => {
      const press = async (key: string) => {
        (document.activeElement ?? el).dispatchEvent(
          new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true }),
        );
        for (let i = 0; i < 3; i++) await Promise.resolve();
      };
      for (let i = 0; i < 9; i++) await press("ArrowUp");
      for (let i = 0; i < 6; i++) await press("ArrowDown");
      const fade = Number.parseFloat(
        getComputedStyle(el).getPropertyValue("--kit-scroll-fade-size"),
      );
      const item = document.activeElement!.getBoundingClientRect();
      const hiddenBelow = el.scrollHeight - el.clientHeight - el.scrollTop;
      return { fade, hiddenBelow, gap: el.getBoundingClientRect().bottom - item.bottom };
    });
    expect(clearance.hiddenBelow).toBeGreaterThan(1);
    expect(clearance.gap).toBeGreaterThanOrEqual(clearance.fade - 0.5);
  });

  test("the session details fit beside the title at 320px", async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 844 });
    await page.goto(SESSION);
    const details = page.locator(".session-breadcrumb .meta-groups");
    const grade = details.locator(".grade-badge");
    await expect(grade).toBeVisible();
    await expect(details.locator(".meta-stats")).toBeVisible();
    // The grade chip's clear side border reaches 1px past its group.
    expect(await details.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
    const box = (await grade.boundingBox())!;
    expect(box.x + box.width).toBeLessThanOrEqual(320 - 11);
  });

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

    for (const name of ["Toggle theme", "Settings", "Keyboard shortcuts", "AgentsView"]) {
      await resize(700);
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
