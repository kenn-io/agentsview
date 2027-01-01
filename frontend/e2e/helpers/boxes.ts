import type { Locator } from "@playwright/test";

export async function boxOf(control: Locator) {
  return (await control.boundingBox())!;
}

export const middle = (box: { y: number; height: number }) => box.y + box.height / 2;
