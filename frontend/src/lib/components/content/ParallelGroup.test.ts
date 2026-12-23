// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import type { DbToolCall as ToolCall } from "../../api/generated/index.js";
import type { DbCallTiming as CallTiming } from "../../api/generated/index.js";
import { setLocale } from "../../i18n/index.js";
// @ts-ignore
import ParallelGroup from "./ParallelGroup.svelte";

function makeToolCall(id: string): ToolCall {
  return {
    call_index: 0,
    tool_use_id: id,
    tool_name: "Read",
    category: "Read",
    input_json: "{}",
    result_content: "",
  };
}

afterEach(() => {
  setLocale("en");
  document.body.innerHTML = "";
});

describe("ParallelGroup", () => {
  it("renders both files of a patch with one tool use ID", async () => {
    const toolCalls = ["a.go", "b.go"].map((file_path, call_index) => ({
      ...makeToolCall("patch"),
      tool_name: "apply_patch",
      category: "Edit",
      file_path,
      call_index,
    }));
    const component = mount(ParallelGroup, { target: document.body, props: { toolCalls } });
    await tick();

    expect(document.querySelectorAll(".pg-members .tool-block")).toHaveLength(2);
    unmount(component);
  });

  it("shows only known timing rows", async () => {
    const callTimingByID = new Map<string, CallTiming>([
      [
        "a",
        {
          call_index: 0,
          tool_use_id: "a",
          tool_name: "Read",
          category: "Read",
          duration_ms: 2000,
          is_parallel: true,
          input_preview: "main.go",
        },
      ],
      [
        "b",
        {
          call_index: 1,
          tool_use_id: "b",
          tool_name: "Task",
          category: "Task",
          duration_ms: null,
          is_parallel: true,
          input_preview: "review",
          subagent_session_id: "child-1",
        },
      ],
    ]);
    const component = mount(ParallelGroup, {
      target: document.body,
      props: {
        toolCalls: [makeToolCall("a"), makeToolCall("b"), makeToolCall("c")],
        callTimingByID,
      },
    });
    await tick();

    // A call with timing but no measured duration shows no status at all.
    expect(
      [...document.querySelectorAll(".tool-duration")].map((el) => el.textContent?.trim()),
    ).toEqual(["2.0s"]);
    expect(document.querySelector(".pg-members")?.textContent).not.toContain("unknown");
    expect(document.querySelector(".pg-header")?.textContent).not.toContain("5.0s");
    expect(document.querySelector(".pg-count")?.textContent?.trim()).toBe("3 calls");
    unmount(component);
  });

  it("renders parallel tool group labels in Simplified Chinese", async () => {
    setLocale("zh-CN");
    const component = mount(ParallelGroup, {
      target: document.body,
      props: {
        toolCalls: [makeToolCall("a"), makeToolCall("b")],
      },
    });
    await tick();

    expect(document.querySelector(".pg-label")?.textContent?.trim()).toBe("并行");
    expect(document.querySelector(".pg-count")?.textContent?.trim()).toBe("2 次调用");
    expect(document.querySelectorAll(".tool-duration")).toHaveLength(0);

    unmount(component);
  });
});
