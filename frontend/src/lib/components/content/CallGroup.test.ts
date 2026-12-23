// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import type { DbCallTiming as CallTiming } from "../../api/generated/index.js";
import CallGroup from "./CallGroup.svelte";

afterEach(() => {
  document.body.innerHTML = "";
});

describe("CallGroup measured timing", () => {
  it.each([false, true])("keeps parallel durations separate when live=%s", async (isLive) => {
    const calls: CallTiming[] = [
      {
        call_index: 0,
        tool_use_id: "a",
        tool_name: "Bash",
        category: "Bash",
        duration_ms: 2000,
        is_parallel: true,
        input_preview: "pwd",
      },
      {
        call_index: 1,
        tool_use_id: "b",
        tool_name: "Task",
        category: "Task",
        duration_ms: null,
        subagent_session_id: "child-1",
        is_parallel: true,
        input_preview: "review",
      },
    ];
    const onCallClick = vi.fn();
    const onSubagentExpand = vi.fn();
    const component = mount(CallGroup, {
      target: document.body,
      props: {
        calls,
        isLive,
        liveDurationMs: 6000,
        barScalePct: () => 40,
        onCallClick,
        onSubagentExpand,
        expandedSubagentIds: new Set<string>(),
      },
    });
    await tick();

    expect([...document.querySelectorAll(".cd")].map((el) => el.textContent?.trim())).toEqual([
      "2.0s",
      isLive ? "running 6.0s+" : "",
    ]);
    expect(
      [...document.querySelectorAll<HTMLElement>(".cbar")].map((el) => el.style.width),
    ).toEqual(["40%", "0%"]);
    expect(document.querySelector(".cg-header")?.textContent).toContain("2 calls");
    expect(document.querySelector(".cg-header")?.textContent).not.toContain("5.0s");
    document.querySelector<HTMLButtonElement>(".call button.call-body")!.click();
    expect(onCallClick).toHaveBeenCalledWith(calls[0]);
    document.querySelector<HTMLButtonElement>("button.chev")!.click();
    expect(onSubagentExpand).toHaveBeenCalledWith(calls[1]);
    expect(onCallClick).toHaveBeenCalledOnce();
    unmount(component);
  });

  it("keeps a measured final sibling closed when the group is live", async () => {
    const calls: CallTiming[] = [
      {
        call_index: 0,
        tool_use_id: "a",
        tool_name: "Bash",
        category: "Bash",
        duration_ms: 2000,
        is_parallel: true,
        input_preview: "pwd",
      },
      {
        call_index: 1,
        tool_use_id: "b",
        tool_name: "Task",
        category: "Task",
        duration_ms: 3000,
        is_parallel: true,
        input_preview: "review",
      },
    ];
    const component = mount(CallGroup, {
      target: document.body,
      props: {
        calls,
        isLive: true,
        liveDurationMs: 6000,
        barScalePct: () => 40,
        onCallClick: vi.fn(),
        onSubagentExpand: vi.fn(),
        expandedSubagentIds: new Set<string>(),
      },
    });
    await tick();

    const rows = [...document.querySelectorAll<HTMLElement>(".cd")];
    expect(rows.map((row) => row.textContent?.trim())).toEqual(["2.0s", "3.0s"]);
    expect(rows[1]?.classList.contains("live")).toBe(false);

    unmount(component);
  });
});

it("renders both files when a multi-file patch shares a call ID", async () => {
  const calls: CallTiming[] = ["a.ts", "b.ts"].map((input_preview, call_index) => ({
    call_index,
    tool_use_id: "patch",
    tool_name: "apply_patch",
    category: "Edit",
    duration_ms: null,
    is_parallel: true,
    input_preview,
  }));
  const component = mount(CallGroup, {
    target: document.body,
    props: {
      calls,
      barScalePct: () => 0,
      onCallClick: vi.fn(),
      onSubagentExpand: vi.fn(),
      expandedSubagentIds: new Set<string>(),
    },
  });
  await tick();

  const rows = document.querySelectorAll(".call");
  expect(rows).toHaveLength(2);
  expect(rows[0]?.textContent).toContain("a.ts");
  expect(rows[1]?.textContent).toContain("b.ts");
  unmount(component);
});
