// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, unmount } from "svelte";
import ToolResultImages from "./ToolResultImages.svelte";

describe("ToolResultImages", () => {
  let component: ReturnType<typeof mount> | undefined;

  afterEach(async () => {
    if (component) await unmount(component);
    component = undefined;
    document.body.innerHTML = "";
    vi.unstubAllGlobals();
  });

  it("shows the unavailable text instead of a button for a deleted image", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("", { status: 404 })));

    component = mount(ToolResultImages, {
      target: document.body,
      props: { sources: ["asset://gone.png"] },
    });

    await vi.waitFor(() => expect(document.body.textContent).toContain("[image unavailable]"));
    expect(document.querySelector("button")).toBeNull();
    expect(document.querySelector("img")).toBeNull();
  });
});
