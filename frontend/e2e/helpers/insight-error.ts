import { expect, type Locator, type Page } from "@playwright/test";

const LONG_MESSAGE = [
  "claude CLI failed: exit status 1",
  "Error: not signed in",
  ...Array.from({ length: 20 }, () => "warning: retrying"),
  `cannot read /home/sam/${"config_".repeat(30)}`,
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
