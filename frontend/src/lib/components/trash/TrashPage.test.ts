// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { mount, unmount } from "svelte";
import { dismissFlash, getFlashMessage } from "@kenn-io/kit-ui";
import { setLocale } from "../../i18n/index.js";

const mocks = vi.hoisted(() => ({
  getApiV1Trash: vi.fn(),
  deleteApiV1Trash: vi.fn(),
  restoreSession: vi.fn(),
  clearRecentlyDeleted: vi.fn(),
  invalidateFilterCaches: vi.fn(),
}));

vi.mock("../../api/generated/index", () => ({
  SessionsService: {
    getApiV1Trash: mocks.getApiV1Trash,
    deleteApiV1SessionsByIdPermanent: vi.fn(),
    deleteApiV1Trash: mocks.deleteApiV1Trash,
  },
}));

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: {
    restoreSession: mocks.restoreSession,
    clearRecentlyDeleted: mocks.clearRecentlyDeleted,
    invalidateFilterCaches: mocks.invalidateFilterCaches,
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

const unseen = { ...trashed, id: "s2", display_name: "Design notes for the billing migration" };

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
    expect(document.body.textContent).toContain("9 msgs");
    document.querySelector<HTMLButtonElement>(".restore-btn")!.click();

    await vi.waitFor(() => expect(getFlashMessage()).toBe("session is locked"));
    expect(document.body.textContent).toContain("Fix the sync watcher");
  });

  it("refreshes instead of emptying when unseen trashed sessions exist, then empties on the next press", async () => {
    mocks.getApiV1Trash
      .mockResolvedValueOnce({ sessions: [trashed] })
      .mockResolvedValueOnce({ sessions: [trashed, unseen] })
      .mockResolvedValueOnce({ sessions: [trashed, unseen] });
    mocks.deleteApiV1Trash.mockResolvedValueOnce({ deleted: 2 });

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());

    const emptyButton = document.querySelector<HTMLButtonElement>(".empty-all-btn")!;
    emptyButton.click();

    await vi.waitFor(() =>
      expect(document.body.textContent).toContain("Design notes for the billing migration"),
    );
    expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
    expect(document.body.textContent).toContain("Fix the sync watcher");
    expect(document.querySelector(".trash-count")?.textContent).toBe("2");
    await vi.waitFor(() => expect(emptyButton.disabled).toBe(false));

    emptyButton.click();

    await vi.waitFor(() => expect(document.body.textContent).toContain("Trash is empty"));
    expect(mocks.deleteApiV1Trash).toHaveBeenCalledTimes(1);
    expect(mocks.clearRecentlyDeleted).toHaveBeenCalledTimes(1);
    expect(mocks.invalidateFilterCaches).toHaveBeenCalledTimes(1);
  });

  it("compares against the list shown at the press, not one reloaded during the read", async () => {
    const read = Promise.withResolvers<{ sessions: (typeof trashed)[] }>();
    mocks.getApiV1Trash
      .mockResolvedValueOnce({ sessions: [trashed] })
      .mockReturnValueOnce(read.promise)
      .mockResolvedValue({ sessions: [unseen] });
    mocks.restoreSession.mockResolvedValueOnce(undefined);

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();
    document.querySelector<HTMLButtonElement>(".restore-btn")!.click();
    await vi.waitFor(() =>
      expect(document.body.textContent).toContain("Design notes for the billing migration"),
    );

    read.resolve({ sessions: [unseen] });

    await vi.waitFor(() =>
      expect(document.querySelector<HTMLButtonElement>(".empty-all-btn")!.disabled).toBe(false),
    );
    expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
    expect(document.body.textContent).toContain("Design notes for the billing migration");

    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("Trash is empty"));
    expect(mocks.deleteApiV1Trash).toHaveBeenCalledTimes(1);
  });

  it("drops a read that a restore's reload has overtaken", async () => {
    const read = Promise.withResolvers<{ sessions: (typeof trashed)[] }>();
    mocks.getApiV1Trash
      .mockResolvedValueOnce({ sessions: [trashed] })
      .mockReturnValueOnce(read.promise)
      .mockResolvedValueOnce({ sessions: [unseen] });
    mocks.restoreSession.mockResolvedValueOnce(undefined);

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();
    document.querySelector<HTMLButtonElement>(".restore-btn")!.click();
    await vi.waitFor(() =>
      expect(document.body.textContent).toContain("Design notes for the billing migration"),
    );

    read.resolve({ sessions: [unseen, trashed] });
    await new Promise((resolve) => setTimeout(resolve));

    expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
    expect(document.body.textContent).not.toContain("Fix the sync watcher");
    expect(document.querySelector(".trash-count")?.textContent).toBe("1");
  });

  it("deletes nothing when a reload empties the list before the read answers", async () => {
    const read = Promise.withResolvers<{ sessions: (typeof trashed)[] }>();
    mocks.getApiV1Trash
      .mockResolvedValueOnce({ sessions: [trashed] })
      .mockReturnValueOnce(read.promise)
      .mockResolvedValueOnce({ sessions: [] });

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();
    document.querySelector<HTMLButtonElement>(".perm-delete-btn")!.click();
    await vi.waitFor(() => expect(document.body.textContent).toContain("Trash is empty"));

    read.resolve({ sessions: [trashed] });
    await new Promise((resolve) => setTimeout(resolve));

    expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
    expect(document.body.textContent).toContain("Trash is empty");
  });

  it.each(["succeeds", "fails"])(
    "does nothing when the page closes before a read that %s",
    async (outcome) => {
      const read = Promise.withResolvers<{ sessions: (typeof trashed)[] }>();
      mocks.getApiV1Trash
        .mockResolvedValueOnce({ sessions: [trashed] })
        .mockReturnValueOnce(read.promise);

      component = mount(TrashPage, { target: document.body });
      await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());
      document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();
      await unmount(component);
      component = undefined;

      if (outcome === "succeeds") read.resolve({ sessions: [trashed] });
      else read.reject(new Error("database locked"));
      await new Promise((resolve) => setTimeout(resolve));

      expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
      expect(getFlashMessage()).toBeFalsy();
    },
  );

  it("ignores the repeat click of a double-click", async () => {
    mocks.getApiV1Trash.mockResolvedValue({ sessions: [trashed] });

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());

    document
      .querySelector(".empty-all-btn")!
      .dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 2 }));

    expect(mocks.getApiV1Trash).toHaveBeenCalledTimes(1);
    expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
  });

  it.each([
    { outcome: "refreshes the list", latest: [trashed, { ...trashed, id: "s2" }] },
    { outcome: "empties the trash", latest: [trashed] },
  ])("clears a stale load failure when Empty Trash $outcome", async ({ latest }) => {
    mocks.getApiV1Trash
      .mockResolvedValueOnce({ sessions: [trashed] })
      .mockRejectedValueOnce(new Error("archive is busy"))
      .mockResolvedValueOnce({ sessions: latest });
    mocks.restoreSession.mockResolvedValueOnce(undefined);

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".restore-btn")).not.toBeNull());
    document.querySelector<HTMLButtonElement>(".restore-btn")!.click();
    await alert();
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());

    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();

    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).toBeNull());
  });

  it("reports a failed refresh before emptying and deletes nothing", async () => {
    mocks.getApiV1Trash
      .mockResolvedValueOnce({ sessions: [trashed] })
      .mockRejectedValueOnce(new Error("database locked"));

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());

    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();

    await vi.waitFor(() => expect(getFlashMessage()).toBe("database locked"));
    expect(mocks.deleteApiV1Trash).not.toHaveBeenCalled();
    expect(document.body.textContent).toContain("Fix the sync watcher");
  });

  it("reports a failed delete and keeps the session listed", async () => {
    mocks.getApiV1Trash.mockResolvedValue({ sessions: [trashed] });
    mocks.deleteApiV1Trash.mockRejectedValueOnce(new Error("archive is read-only"));

    component = mount(TrashPage, { target: document.body });
    await vi.waitFor(() => expect(document.querySelector(".empty-all-btn")).not.toBeNull());

    document.querySelector<HTMLButtonElement>(".empty-all-btn")!.click();

    await vi.waitFor(() => expect(getFlashMessage()).toBe("archive is read-only"));
    expect(document.body.textContent).toContain("Fix the sync watcher");
  });
});
