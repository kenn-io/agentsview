import { expect, test } from "@playwright/test";
import { hoverSettled, isHovered, settle } from "./helpers/settle";

test("hoverSettled stays on a target that a late render moves", async ({ page }) => {
  // The first hover starts a load that pushes the badge 130px to the right
  // 200ms later. The doctype matters: in quirks mode a button never matches
  // a bare :hover.
  await page.setContent(`
    <!doctype html>
    <div style="display: flex">
      <div id="status"></div>
      <button id="badge" style="width: 40px; height: 24px">A</button>
    </div>
    <script>
      const status = document.getElementById("status");
      const badge = document.getElementById("badge");
      badge.addEventListener(
        "pointerenter",
        () => {
          status.setAttribute("aria-busy", "true");
          setTimeout(() => {
            const costs = document.createElement("div");
            costs.id = "costs";
            costs.style.width = "130px";
            badge.before(costs);
            status.removeAttribute("aria-busy");
          }, 200);
        },
        { once: true },
      );
    </script>
  `);
  const badge = page.locator("#badge");
  await hoverSettled(badge);

  await expect(page.locator("#costs")).toBeAttached();
  await settle(page);
  expect(await isHovered(badge)).toBe(true);
});
