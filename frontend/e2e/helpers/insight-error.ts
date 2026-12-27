import { expect, type Locator, type Page } from "@playwright/test";

const LONG_MESSAGE = [
  "claude CLI failed: exit status 1",
  "Error: not signed in",
  ...Array.from({ length: 20 }, () => "warning: retrying"),
  `cannot read /home/sam/${"config_".repeat(12)}`,
].join("\n");

/** Fails every insight generation with a long, multi-line CLI excerpt, on a phone. */
export async function failGenerationOnPhone(page: Page) {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.route("**/api/v1/insights/generate", (route) =>
    route.fulfill({
      contentType: "text/event-stream",
      body: `event: error\ndata: ${JSON.stringify({ message: LONG_MESSAGE })}\n\n`,
    }),
  );
}

/** The excerpt keeps its lines and takes the width of its container, without overflowing. */
export async function expectReadableError(error: Locator) {
  await expect(error).toContainText("cannot read");
  expect(await error.innerText()).toContain("exit status 1\nError: not signed in");
  const widths = await error.evaluate((element) => {
    const style = getComputedStyle(element.parentElement!);
    return {
      overflow: element.scrollWidth - element.clientWidth,
      unused:
        element.parentElement!.clientWidth -
        parseFloat(style.paddingLeft) -
        parseFloat(style.paddingRight) -
        element.getBoundingClientRect().width,
    };
  });
  expect(widths.overflow).toBeLessThanOrEqual(1);
  expect(widths.unused).toBeLessThanOrEqual(1);
}

/** The picker and Retry sit under the excerpt, on its left edge, at phone and desktop widths. */
export async function expectControlsBelow(page: Page, error: Locator) {
  for (const width of [390, 1280]) {
    await page.setViewportSize({ width, height: 844 });
    const text = (await error.boundingBox())!;
    const controls = (await error.locator("xpath=following-sibling::*[1]").boundingBox())!;
    expect(controls.y).toBeGreaterThanOrEqual(text.y + text.height);
    expect(Math.abs(controls.x - text.x)).toBeLessThanOrEqual(1);
  }
}
