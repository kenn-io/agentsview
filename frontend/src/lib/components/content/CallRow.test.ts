// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import type { DbCallTiming as CallTiming } from "../../api/generated/index.js";
import CallRow from "./CallRow.svelte";

afterEach(() => {
  document.body.innerHTML = "";
});

describe("CallRow measured timing", () => {
  it.each([
    { duration: 2000, isLive: false, label: "2.0s", width: "40%", liveClass: false },
    { duration: 0, isLive: false, label: "0ms", width: "0%", liveClass: false },
    { duration: null, isLive: false, label: "", width: "0%", liveClass: false },
    { duration: null, isLive: true, label: "running 5.0s+", width: "0%", liveClass: true },
    { duration: 2000, isLive: true, label: "2.0s", width: "40%", liveClass: false },
  ])(
    "renders $label from the call when live=$isLive",
    async ({ duration, isLive, label, width, liveClass }) => {
      const call: CallTiming = {
        call_index: 0,
        tool_use_id: "call-1",
        tool_name: "Bash",
        category: "Bash",
        duration_ms: duration,
        is_parallel: true,
        input_preview: "pwd",
      };
      const component = mount(CallRow, {
        target: document.body,
        props: {
          call,
          barWidthPct: 40,
          isLive,
          liveDurationMs: 5000,
        },
      });
      await tick();

      expect(document.querySelector(".cd")?.textContent?.trim()).toBe(label);
      expect(document.querySelector<HTMLElement>(".cd")?.classList.contains("live")).toBe(
        liveClass,
      );
      expect(document.querySelector<HTMLElement>(".cbar")?.style.width).toBe(width);
      expect(document.querySelector<HTMLElement>(".ca")?.title).toBe("pwd");
      unmount(component);
    },
  );

  it("keeps unknown child navigation and expansion separate", async () => {
    const onClick = vi.fn();
    const onChevronClick = vi.fn();
    const component = mount(CallRow, {
      target: document.body,
      props: {
        call: {
          call_index: 0,
          tool_use_id: "task-1",
          tool_name: "Task",
          category: "Task",
          duration_ms: null,
          subagent_session_id: "child-1",
          is_parallel: false,
          input_preview: "review",
        },
        barWidthPct: 0,
        onClick,
        onChevronClick,
      },
    });
    await tick();

    document.querySelector<HTMLButtonElement>("button.chev")!.click();
    expect(onChevronClick).toHaveBeenCalledOnce();
    expect(onClick).not.toHaveBeenCalled();
    document.querySelector<HTMLElement>(".call .cn")!.click();
    expect(onClick).toHaveBeenCalledOnce();
    expect(document.querySelector(".cd")?.textContent?.trim()).toBe("");
    // The chevron is a sibling of the clickable body, not nested in it.
    const body = document.querySelector<HTMLButtonElement>("button.call-body")!;
    expect(body.querySelector("button")).toBeNull();
    unmount(component);
  });

  it("renders a plain row with no control when it has no click target", async () => {
    const component = mount(CallRow, {
      target: document.body,
      props: {
        call: {
          call_index: 0,
          tool_use_id: "call-1",
          tool_name: "Bash",
          category: "Bash",
          duration_ms: 1000,
          is_parallel: false,
          input_preview: "pwd",
        },
        barWidthPct: 10,
      },
    });
    await tick();

    expect(document.querySelector(".call button")).toBeNull();
    expect(document.querySelector(".call [tabindex]")).toBeNull();
    expect(document.querySelector(".call .cn")?.textContent).toBe("Bash");
    unmount(component);
  });

  it("drops the bar and duration columns when the list has no timing", async () => {
    const component = mount(CallRow, {
      target: document.body,
      props: {
        call: {
          call_index: 0,
          tool_use_id: "call-1",
          tool_name: "Bash",
          category: "Bash",
          duration_ms: null,
          is_parallel: false,
          input_preview: "pwd",
        },
        barWidthPct: 0,
        showTiming: false,
      },
    });
    await tick();

    const row = document.querySelector<HTMLElement>(".call")!;
    expect(row.querySelector(".cbar-wrap")).toBeNull();
    expect(row.querySelector(".cd")).toBeNull();
    expect(row.textContent).not.toContain("unknown");
    expect(
      [...row.querySelectorAll(".chev, .cn, .ca, .cbar-wrap, .cd")].map(
        (el) => el.className.split(" ")[0],
      ),
    ).toEqual(["chev", "cn", "ca"]);
    unmount(component);
  });
});
