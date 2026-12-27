// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vite-plus/test";
import { mount, unmount } from "svelte";
// @ts-ignore
import SystemBoundaryCard from "./SystemBoundaryCard.svelte";

afterEach(() => {
  document.body.innerHTML = "";
});

describe("SystemBoundaryCard", () => {
  it("renders a human label for a known subtype", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "continuation",
        content: "This session is being continued from...",
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.body.textContent).toMatch(/Session continuation/);
    unmount(c);
  });

  it("labels a message from another session", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "peer_message",
        content: '<cross-session-message from-name="peer">\nhello\n</cross-session-message>',
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.body.textContent).toMatch(/Message from another session/);
    unmount(c);
  });

  it("falls back to the raw subtype when unknown", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "future_unknown_subtype",
        content: "anything",
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.body.textContent).toMatch(/future_unknown_subtype/);
    unmount(c);
  });

  it("folds T3 Code's instructions above a delivered report", () => {
    const report = "Subagent completed: /root/review";
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "task_report",
        content: `<t3_code_instructions>\nBe brief.\n</t3_code_instructions>\n\n<user_request>\n${report}\n</user_request>`,
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.querySelector(".label")?.textContent).toBe("Task report");
    expect(document.querySelector(".xml-fold-toggle")?.getAttribute("aria-label")).toBe(
      "t3 code instructions",
    );
    expect(document.querySelector(".xml-fold-body")).toBeNull();
    expect(document.querySelector("pre")?.textContent).toBe(report);
    unmount(c);
  });

  it("shows the content preview as collapsed details", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "stop_hook",
        content: "line one\nline two\nline three",
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    // <details> contains the full content; hidden until expanded.
    const details = document.body.querySelector("details");
    expect(details).toBeTruthy();
    expect(details?.querySelector("pre")?.textContent).toBe("line one\nline two\nline three");
    unmount(c);
  });
});
