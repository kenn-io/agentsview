// @vitest-environment jsdom
import { expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { pins } from "../../stores/pins.svelte.js";
import PinnedPage from "./PinnedPage.svelte";

const mocks = vi.hoisted(() => ({ getApiV1Pins: vi.fn() }));

vi.mock("../../api/generated/index", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../api/generated/index")>();
  return {
    ...actual,
    PinsService: { ...actual.PinsService, getApiV1Pins: mocks.getApiV1Pins },
  };
});

it("shows a failed load with Retry instead of the empty state", async () => {
  mocks.getApiV1Pins
    .mockRejectedValueOnce(new Error("pins table is being rebuilt"))
    .mockResolvedValueOnce({
      pins: [
        {
          id: 2,
          session_id: "session-2",
          message_id: 20,
          ordinal: 3,
          created_at: "2026-01-01T00:00:00Z",
          content: "Pinned after retry",
          role: "assistant",
        },
      ],
    });
  const component = mount(PinnedPage, { target: document.body });
  try {
    const alert = await vi.waitFor(() => {
      const el = document.querySelector('[role="alert"]');
      expect(el).not.toBeNull();
      return el!;
    });
    expect(alert.textContent).toContain("Failed to load");
    expect(alert.textContent).toContain("pins table is being rebuilt");
    expect(document.body.textContent).not.toContain("No pinned messages");

    alert.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("Pinned after retry"));
    expect(document.querySelector('[role="alert"]')).toBeNull();
  } finally {
    await unmount(component);
    pins.pins = [];
    pins.error = null;
    mocks.getApiV1Pins.mockReset();
    document.body.replaceChildren();
  }
});

it("shows an unpin failure for the clicked card", async () => {
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  const unpin = vi
    .spyOn(pins, "unpin")
    .mockRejectedValue(new Error("archive is read-only while it rebuilds"));
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      content: "Retained pin",
      role: "user",
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    const card = document.querySelector(".pin-card")!;
    card.querySelector<HTMLButtonElement>(".unpin-btn")!.click();
    await Promise.resolve();
    await tick();
    expect(card.querySelector('[role="alert"]')?.textContent).toBe(
      "archive is read-only while it rebuilds",
    );
    expect(unpin).toHaveBeenCalledExactlyOnceWith("session-1", 10);
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
});

it("hides attachment lines in previews and lets image-only pins expand", async () => {
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  const image = "![image](data:image/gif;base64,R0lGODlh)";
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      role: "user",
      content: image,
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    const imageOnly = document.querySelector(".pin-card");
    expect(imageOnly?.querySelector(".pin-content-preview")?.textContent).toBe("");
    imageOnly!.querySelector<HTMLButtonElement>(".expand-btn")!.click();
    await tick();
    expect(imageOnly!.querySelector(".pin-content-full img")?.getAttribute("src")).toBe(
      "data:image/gif;base64,R0lGODlh",
    );
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
});

it("shows a file link in an expanded pin as code", async () => {
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      content: `Read [the guide](docs/guide.md). ${"x".repeat(300)}`,
      role: "assistant",
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    document.querySelector<HTMLButtonElement>(".expand-btn")!.click();
    await tick();
    const body = document.querySelector(".pin-content-full")!;
    expect(body.querySelector("a")).toBeNull();
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
});

it("badges pinned attached output as tool output", async () => {
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      role: "tool",
      content: "file body",
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    expect(document.querySelector(".role-badge")?.textContent?.trim()).toBe("T");
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
});

it("keeps the first line's indent in a collapsed pin", async () => {
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      role: "user",
      content: "\n    if path:\n        return path\n",
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    expect(document.querySelector(".pin-content-preview")?.textContent).toBe(
      "    if path:\n        return path",
    );
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
});

/** Mounts the page with one user pin, expands it, and runs the assertions. */
async function withExpandedPin(content: string, check: () => Promise<void> | void) {
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      content,
      role: "user",
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    document.querySelector<HTMLButtonElement>(".expand-btn")!.click();
    await tick();
    await check();
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
}

it("shows an expanded prompt pin as typed, with Formatted on request", async () => {
  const content = `Why __init__.py?\n\n    return path\n# first\n${"x".repeat(300)}`;
  const body = () => document.querySelector(".pin-content-full")!;
  const shown = () => document.querySelector(".pin-prompt-text")!.textContent;
  const pick = async (label: string) => {
    [...document.querySelectorAll<HTMLButtonElement>(".prompt-mode button")]
      .find((button) => button.textContent!.trim() === label)!
      .click();
    await tick();
  };
  await withExpandedPin(content, async () => {
    expect(shown()).toBe(content);
    expect(body().querySelector("h1")).toBeNull();
    await pick("Formatted");
    expect(body().querySelector("h1")?.textContent).toContain("first");
    await pick("Raw");
    expect(shown()).toBe(content);
  });
});

it("offers the switch on a short prompt pin and keeps its markers in the preview", async () => {
  const content = "[tool_use: example]";
  vi.spyOn(pins, "loadAll").mockResolvedValue(undefined);
  pins.pins = [
    {
      id: 1,
      session_id: "session-1",
      message_id: 10,
      ordinal: 0,
      created_at: "2026-01-01T00:00:00Z",
      content,
      role: "user",
    },
  ];
  const component = mount(PinnedPage, { target: document.body });
  try {
    await tick();
    expect(document.querySelector(".pin-content-preview")?.textContent).toBe(content);
    document.querySelector<HTMLButtonElement>(".expand-btn")!.click();
    await tick();
    expect(document.querySelector(".prompt-mode")).not.toBeNull();
    expect(document.querySelector(".pin-prompt-text")?.textContent).toBe(content);
  } finally {
    await unmount(component);
    pins.pins = [];
    vi.restoreAllMocks();
    document.body.replaceChildren();
  }
});

it("renders an expanded skill pin as Markdown with no switch", async () => {
  const content = `[Skill: review]\n# Steps\n\n${"x".repeat(300)}\n[/Skill]`;
  await withExpandedPin(content, () => {
    expect(document.querySelector(".pin-content-full h1")?.textContent).toBe("Steps");
    expect(document.querySelector(".prompt-mode")).toBeNull();
  });
});
