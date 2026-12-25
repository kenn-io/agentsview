// @vitest-environment jsdom
import { mount, unmount, tick } from "svelte";
import { afterEach, describe, expect, it } from "vite-plus/test";
import { setLocale } from "../../i18n/index.js";

// @ts-ignore
import SkillBlock from "./SkillBlock.svelte";

describe("SkillBlock", () => {
  let component: ReturnType<typeof mount> | undefined;

  afterEach(() => {
    if (component) unmount(component);
    component = undefined;
    document.body.innerHTML = "";
    setLocale("en");
  });

  it("localizes the label fallback", async () => {
    setLocale("zh-CN");

    component = mount(SkillBlock, {
      target: document.body,
      props: { content: "Use the project guidance." },
    });
    await tick();

    expect(document.querySelector(".skill-label")?.textContent).toBe("技能：未知");
  });

  it("shows a file link in the skill body as code", async () => {
    component = mount(SkillBlock, {
      target: document.body,
      props: { content: "Read [the guide](docs/guide.md)." },
    });
    document.querySelector<HTMLButtonElement>(".skill-header")!.click();
    await tick();

    const body = document.querySelector(".skill-content")!;
    expect(body.querySelector("a")).toBeNull();
  });

  it("shows a note quote in the skill body as a callout", async () => {
    component = mount(SkillBlock, {
      target: document.body,
      props: { content: "> [!NOTE]\n> Read this." },
    });
    document.querySelector<HTMLButtonElement>(".skill-header")!.click();
    await tick();

    expect(document.querySelector(".skill-content .kit-markdown-alert--note")).not.toBeNull();
  });
});
