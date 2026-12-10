import { expect, type Locator, type Page, type Response } from "@playwright/test";

// Every loading marker a main route shows before its data arrives.
const LOADING = [
  '[aria-busy="true"]',
  '[class*="skeleton"]',
  ".settings-loading",
  ".re-loading",
  ".loading-state",
  ".workspace-loading",
  ".archive-state",
  ".outcome-loading",
  ".kit-refresh-control__btn.querying",
].join(", ");

/** Waits until nothing reports loading, fonts are ready, and the DOM has
 * stopped changing for half a second. A loading marker can appear during the
 * quiet wait, so check again after it. Data that arrives without a loading
 * marker needs its own assertion first. */
export async function settle(page: Page): Promise<void> {
  const loading = page.locator(LOADING);
  await expect(async () => {
    await expect(loading).toHaveCount(0);
    await page.evaluate(async () => {
      await document.fonts.ready;
    });
    await waitForQuietDom(page);
    await expect(loading).toHaveCount(0, { timeout: 0 });
  }).toPass();
}

async function waitForQuietDom(page: Page): Promise<void> {
  await page.evaluate(
    () =>
      new Promise<void>((resolve) => {
        let timer = setTimeout(done, 500);
        const observer = new MutationObserver(() => {
          clearTimeout(timer);
          timer = setTimeout(done, 500);
        });
        function done() {
          observer.disconnect();
          resolve();
        }
        observer.observe(document.body, {
          subtree: true,
          childList: true,
          attributes: true,
          characterData: true,
        });
      }),
  );
}

/** Hovers once the page has settled, and again if a late render moves the
 * target out from under the pointer. */
export async function hoverSettled(target: Locator): Promise<void> {
  const page = target.page();
  await expect(async () => {
    await settle(page);
    await target.hover();
    await settle(page);
    expect(await isHovered(target)).toBe(true);
  }).toPass();
}

/** Reports `:hover` after a new frame. Headless Chromium keeps the old answer
 * after a layout change until it draws one. */
export async function isHovered(target: Locator): Promise<boolean> {
  return target.evaluate(
    (el) =>
      new Promise<boolean>((resolve) => {
        requestAnimationFrame(() => requestAnimationFrame(() => resolve(el.matches(":hover"))));
      }),
  );
}

/** Runs an action and returns the response it causes, listening before the
 * action so a fast response is not missed. */
export async function actAndWait(
  page: Page,
  matches: (response: Response) => boolean,
  action: () => Promise<unknown>,
): Promise<Response> {
  const [response] = await Promise.all([page.waitForResponse(matches), action()]);
  return response;
}
