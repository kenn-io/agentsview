// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, unmount } from "svelte";
import { dismissFlash, getFlashMessage } from "@kenn-io/kit-ui";
import { setLocale } from "../../i18n/index.js";

const mocks = vi.hoisted(() => ({
  getApiV1Trash: vi.fn(),
  restoreSession: vi.fn(),
}));

vi.mock("../../api/generated/index", () => ({
  SessionsService: {
    getApiV1Trash: mocks.getApiV1Trash,
    deleteApiV1SessionsByIdPermanent: vi.fn(),
    deleteApiV1Trash: vi.fn(),
  },
}));

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: {
    restoreSession: mocks.restoreSession,
    clearRecentlyDeleted: vi.fn(),
    invalidateFilterCaches: vi.fn(),
  },
}));

// @ts-ignore
import TrashPage from "./TrashPage.svelte";

const trashed = {
  id: "s1",
  project: "agentsview",
  agent: "claude",
  display_name: "Fix the sync watcher",
  first_message: null,
  user_message_count: 3,
  message_count: 9,
  deleted_at: "2026-06-24T12:00:00Z",
};

function alert(): Promise<Element> {
  return vi.waitFor(() => {
    const el = document.querySelector('[role="alert"]');
    expect(el).not.toBeNull();
    return el!;
  });
}

describe("TrashPage", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    vi.clearAllMocks();
    setLocale("en");
  });

  afterEach(async () => {
    if (component) await unmount(component);
    component = undefined;
    dismissFlash();
    document.body.innerHTML = "";
  });

  it("counts all messages in the trashed session", async () => {
    mocks.getApiV1Trash.mockResolvedValueOnce({ sessions: [trashed] });
    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.body.textContent).toContain("9 msgs"));
  });

  it("shows a failed load with Retry instead of an empty trash", async () => {
    mocks.getApiV1Trash
      .mockRejectedValueOnce(new Error("archive is busy"))
      .mockResolvedValueOnce({ sessions: [trashed] });

    component = mount(TrashPage, { target: document.body });
    const failure = await alert();

    expect(failure.textContent).toContain("Failed to load");
    expect(failure.textContent).toContain("archive is busy");
    expect(document.body.textContent).not.toContain("Trash is empty");

    failure.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("Fix the sync watcher"));
    expect(document.querySelector('[role="alert"]')).toBeNull();
    expect(mocks.getApiV1Trash).toHaveBeenCalledTimes(2);
  });

  it("blocks duplicate restores and reloads the list at commit", async () => {
    mocks.getApiV1Trash
      .mockResolvedValueOnce({
        sessions: [trashed, { ...trashed, id: "s2", display_name: "Watcher subagent" }],
      })
      .mockResolvedValueOnce({ sessions: [] });
    let committed!: () => void;
    mocks.restoreSession.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        committed = resolve;
      }),
    );

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".restore-btn")).not.toBeNull());
    const button = document.querySelector<HTMLButtonElement>(".restore-btn")!;
    button.click();
    button.click();
    expect(mocks.restoreSession).toHaveBeenCalledTimes(1);
    expect(mocks.restoreSession).toHaveBeenCalledWith(trashed.id);
    await vi.waitFor(() => expect(button.disabled).toBe(true));

    committed();
    await vi.waitFor(() => expect(document.querySelector(".restore-btn")).toBeNull());
  });

  it("reports a failed restore and keeps the session listed", async () => {
    mocks.getApiV1Trash.mockResolvedValueOnce({ sessions: [trashed] });
    mocks.restoreSession.mockRejectedValueOnce(new Error("session is locked"));

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".restore-btn")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".restore-btn")!.click();

    await vi.waitFor(() => expect(getFlashMessage()).toBe("session is locked"));
    expect(document.body.textContent).toContain("Fix the sync watcher");
  });
});
