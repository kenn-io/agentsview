// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { sync } from "../../stores/sync.svelte.js";
// @ts-ignore
import UpdateModal from "./UpdateModal.svelte";

describe("UpdateModal", () => {
  let component: ReturnType<typeof mount> | undefined;

  afterEach(() => {
    if (component) unmount(component);
    component = undefined;
    sync.updateAvailable = false;
    sync.latestVersion = null;
    document.body.innerHTML = "";
  });

  it("tells people to update through their install source without a command", async () => {
    sync.updateAvailable = true;
    sync.latestVersion = "9.9.9";
    component = mount(UpdateModal, { target: document.body });
    await tick();

    const text = document.body.textContent ?? "";
    expect(text).toContain("9.9.9");
    expect(text).toContain("use the same source you used to install AgentsView");
    expect(text).not.toContain("agentsview update");
    expect(text).not.toMatch(/command line/i);
  });
});
