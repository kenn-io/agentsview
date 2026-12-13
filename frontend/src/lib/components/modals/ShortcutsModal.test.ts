// @vitest-environment jsdom
import { afterEach, describe, expect, it, onTestFinished } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
// @ts-ignore
import ShortcutsModal from "./ShortcutsModal.svelte";
import { m, setLocale } from "../../i18n/index.js";

let component: ReturnType<typeof mount> | undefined;

afterEach(() => {
  if (component) unmount(component);
  component = undefined;
  document.body.innerHTML = "";
});

async function render(): Promise<void> {
  component = mount(ShortcutsModal, { target: document.body });
  await tick();
}

function groupsByLabel(): Map<string, string[]> {
  const result = new Map<string, string[]>();
  for (const group of document.querySelectorAll<HTMLElement>("section[aria-label]")) {
    const actions = [...group.querySelectorAll(".kit-shortcut-sheet__row > span:first-child")].map(
      (el) => el.textContent?.trim() ?? "",
    );
    result.set(group.getAttribute("aria-label")!, actions);
  }
  return result;
}

describe("ShortcutsModal", () => {
  it("labels each shortcut family", async () => {
    await render();

    const groups = groupsByLabel();
    expect([...groups.keys()]).toEqual(["Navigation", "Messages", "Sessions", "Actions"]);
    expect(groups.get("Navigation")).toContain("Open command palette");
    expect(groups.get("Messages")).toEqual([
      "Next message",
      "Previous message",
      "Next user prompt",
      "Previous user prompt",
      "Jump to a prompt",
    ]);
    expect(groups.get("Sessions")).toEqual(["Next session", "Previous session"]);
    expect(groups.get("Actions")).toContain("Show this modal");
  });

  it("names the search box in the app's language", async () => {
    onTestFinished(() => setLocale("en"));
    setLocale("fr");
    await render();

    expect(document.querySelector("input")?.placeholder).toBe(m.shortcuts_search());
  });
});
