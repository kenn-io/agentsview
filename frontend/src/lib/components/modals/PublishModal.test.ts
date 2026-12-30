// @vitest-environment jsdom
import { composingKeydowns } from "../../test/ime.js";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { ui } from "../../stores/ui.svelte.js";
import { m } from "../../i18n/index.js";
// @ts-ignore
import PublishModal from "./PublishModal.svelte";

const services = vi.hoisted(() => {
  type Config = { configured: boolean };
  const state = {
    resolveConfig: (_config: Config) => {},
    configPromise: Promise.resolve({ configured: true }),
    getApiV1ConfigGithub: vi.fn(),
    postApiV1ConfigGithub: vi.fn(),
    postApiV1InsightsByIdPublish: vi.fn(),
    postApiV1SessionsByIdPublish: vi.fn(),
  };

  function deferConfig() {
    state.configPromise = new Promise<Config>((resolve) => {
      state.resolveConfig = resolve;
    });
    state.getApiV1ConfigGithub.mockImplementation(() => state.configPromise);
  }

  return {
    getApiV1ConfigGithub: state.getApiV1ConfigGithub,
    postApiV1ConfigGithub: state.postApiV1ConfigGithub,
    postApiV1InsightsByIdPublish: state.postApiV1InsightsByIdPublish,
    postApiV1SessionsByIdPublish: state.postApiV1SessionsByIdPublish,
    resolveConfig(config: Config) {
      state.resolveConfig(config);
    },
    deferConfig,
  };
});

const reportTelemetry = vi.hoisted(() => vi.fn());
const reportErrorShown = vi.hoisted(() => vi.fn());
vi.mock("../../utils/telemetry.js", () => ({ reportTelemetry, reportErrorShown }));

const sessionState = vi.hoisted(() => ({
  sessions: {
    activeSessionId: "session-123",
  },
}));

vi.mock("../../api/runtime.js", () => ({
  isAbortError: vi.fn(() => false),
}));

vi.mock("../../api/generated/index", () => ({
  ConfigService: {
    getApiV1ConfigGithub: services.getApiV1ConfigGithub,
    postApiV1ConfigGithub: services.postApiV1ConfigGithub,
  },
  InsightsService: {
    postApiV1InsightsByIdPublish: services.postApiV1InsightsByIdPublish,
  },
  SessionsService: {
    postApiV1SessionsByIdPublish: services.postApiV1SessionsByIdPublish,
  },
}));

vi.mock("../../stores/sessions.svelte.js", () => ({
  sessions: sessionState.sessions,
}));

async function flushAsync() {
  await Promise.resolve();
  await Promise.resolve();
  await tick();
}

function clickButton(label: string) {
  const button = [...document.querySelectorAll("button")].find(
    (b) => b.textContent?.trim() === label,
  );
  expect(button).toBeDefined();
  button!.click();
}

describe("PublishModal", () => {
  let component: ReturnType<typeof mount> | undefined;

  beforeEach(() => {
    services.getApiV1ConfigGithub.mockClear();
    services.postApiV1ConfigGithub.mockReset();
    services.postApiV1ConfigGithub.mockResolvedValue({});
    services.postApiV1InsightsByIdPublish.mockReset();
    services.postApiV1InsightsByIdPublish.mockResolvedValue({
      gist_url: "https://gist.github.com/insight",
      view_url: "https://gist.github.com/insight/view",
    });
    services.postApiV1SessionsByIdPublish.mockReset();
    services.postApiV1SessionsByIdPublish.mockResolvedValue({
      gist_url: "https://gist.github.com/session",
      view_url: "https://gist.github.com/session/view",
    });
    services.deferConfig();
    sessionState.sessions.activeSessionId = "session-123";
    ui.activeModal = null;
    ui.clearPublishTarget();
    ui.publishSecret = false;
    document.body.innerHTML = "";
  });

  afterEach(() => {
    if (component) {
      unmount(component);
      component = undefined;
    }
    ui.activeModal = null;
    ui.clearPublishTarget();
    ui.publishSecret = false;
    document.body.innerHTML = "";
  });

  it("counts a displayed publish failure", async () => {
    reportErrorShown.mockClear();
    services.postApiV1SessionsByIdPublish.mockRejectedValueOnce(new Error("Publish failed"));
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();
    clickButton(m.publish_confirm_btn());
    await flushAsync();
    expect(document.querySelector(".modal-error-text")?.textContent).toBe("Publish failed");
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("export");
  });

  it.each([
    [null, "gist"],
    [{ kind: "insight" as const, id: 42 }, "insight_gist"],
  ])("reports export_run when publishing %o", async (target, format) => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { clipboard: { writeText } });
    onTestFinished(() => {
      vi.unstubAllGlobals();
    });
    reportTelemetry.mockClear();
    if (target) ui.setPublishTarget(target);
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();
    if (!target) {
      clickButton(m.publish_confirm_btn());
      await flushAsync();
    }

    expect(reportTelemetry).toHaveBeenCalledExactlyOnceWith("export_run", { format });
    const baseUrl = `https://gist.github.com/${target ? "insight" : "session"}`;
    for (const [label, url] of [
      [m.publish_view_url(), `${baseUrl}/view`],
      [m.publish_gist_url(), baseUrl],
    ] as const) {
      const copy = await vi.waitFor(() => {
        const button = document.querySelector<HTMLElement>(
          `[role="button"][aria-label="${m.publish_copy_url({ label, url })}"]`,
        );
        expect(button).not.toBeNull();
        return button!;
      });
      copy.click();
      await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(url));
    }
  });

  it("does not publish the active session after an insight publish closes during setup", async () => {
    ui.setPublishTarget({ kind: "insight", id: 42 });
    ui.publishSecret = true;
    ui.activeModal = "publish";

    component = mount(PublishModal, { target: document.body });
    await tick();
    expect(services.getApiV1ConfigGithub).toHaveBeenCalledTimes(1);

    ui.activeModal = null;
    await tick();
    unmount(component);
    component = undefined;

    services.resolveConfig({ configured: true });
    await flushAsync();

    expect(services.postApiV1InsightsByIdPublish).not.toHaveBeenCalled();
    expect(services.postApiV1SessionsByIdPublish).not.toHaveBeenCalled();
  });

  it("waits for the word before saving a typed token", async () => {
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: false });
    await flushAsync();
    const input = document.querySelector<HTMLInputElement>(".token-input")!;
    input.value = "example-token";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    for (const event of composingKeydowns("Enter")) input.dispatchEvent(event);
    await flushAsync();
    expect(services.postApiV1ConfigGithub).not.toHaveBeenCalled();
  });

  it.each([true, false])(
    "asks before publishing a session when the token was already set: %s",
    async (configured) => {
      ui.activeModal = "publish";
      component = mount(PublishModal, { target: document.body });
      services.resolveConfig({ configured });
      await flushAsync();
      if (!configured) {
        const input = document.querySelector<HTMLInputElement>(".token-input")!;
        input.value = "example-token";
        input.dispatchEvent(new Event("input", { bubbles: true }));
        await tick();
        clickButton(m.publish_save_and_publish());
        await flushAsync();
      }

      expect(document.body.textContent).toContain(m.publish_confirm_content());
      expect(services.postApiV1SessionsByIdPublish).not.toHaveBeenCalled();

      clickButton(m.publish_cancel_btn());
      expect(ui.activeModal).toBeNull();
      expect(services.postApiV1SessionsByIdPublish).not.toHaveBeenCalled();
    },
  );

  describe("while a publish request runs", () => {
    const pressEscape = () =>
      document.dispatchEvent(
        new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
      );
    const closeButton = () =>
      document.querySelector<HTMLButtonElement>(`button[aria-label="${m.publish_close()}"]`);
    function pressBackdrop() {
      const overlay = document.querySelector(".kit-modal-overlay")!;
      for (const type of ["pointerdown", "pointerup", "click"]) {
        overlay.dispatchEvent(new MouseEvent(type, { bubbles: true, button: 0 }));
      }
    }

    async function startPublish() {
      let settle!: { resolve: (value: unknown) => void; reject: (reason: Error) => void };
      services.postApiV1SessionsByIdPublish.mockReturnValueOnce(
        new Promise((resolve, reject) => (settle = { resolve, reject })),
      );
      ui.activeModal = "publish";
      component = mount(PublishModal, { target: document.body });
      services.resolveConfig({ configured: true });
      await flushAsync();
      clickButton(m.publish_confirm_btn());
      await flushAsync();
      return settle;
    }

    it("stays open until the link arrives, then closes", async () => {
      const request = await startPublish();
      expect(closeButton()).toBeNull();
      expect(ui.publishPending).toBe(true);
      pressEscape();
      pressBackdrop();
      expect(ui.activeModal).toBe("publish");

      request.resolve({ gist_url: "https://example.com/gist", view_url: "https://example.com/v" });
      await flushAsync();
      expect(document.body.textContent).toContain("https://example.com/gist");
      expect(ui.publishPending).toBe(false);
      pressEscape();
      expect(ui.activeModal).toBeNull();
    });

    it("keeps the next publish open when an abandoned one answers", async () => {
      const abandoned = await startPublish();
      await unmount(component!);
      expect(ui.publishPending).toBe(false);
      services.deferConfig();
      await startPublish();
      abandoned.reject(new Error("Publish failed"));
      await flushAsync();
      expect(ui.publishPending).toBe(true);
    });

    it("shows a failure and lets it be dismissed", async () => {
      const request = await startPublish();
      pressEscape();
      expect(ui.activeModal).toBe("publish");
      request.reject(new Error("Publish failed"));
      await flushAsync();
      expect(document.querySelector(".modal-error-text")?.textContent).toBe("Publish failed");
      pressBackdrop();
      expect(ui.activeModal).toBeNull();
    });

    it.each([
      ["Escape", pressEscape],
      ["the backdrop", pressBackdrop],
      ["the close button", () => closeButton()!.click()],
    ])("lets %s close a request that never answers", async (_name, dismiss) => {
      vi.useFakeTimers();
      onTestFinished(() => {
        vi.useRealTimers();
      });
      await startPublish();
      await vi.advanceTimersByTimeAsync(30_000);
      pressEscape();
      expect(ui.activeModal).toBe("publish");

      await vi.advanceTimersByTimeAsync(5_000);
      await tick();
      expect(ui.activeModal).toBe("publish");
      dismiss();
      expect(ui.activeModal).toBeNull();
    });
  });

  it("stays open while a typed token is being saved", async () => {
    services.postApiV1ConfigGithub.mockReturnValueOnce(new Promise(() => {}));
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: false });
    await flushAsync();
    const input = document.querySelector<HTMLInputElement>(".token-input")!;
    input.value = "example-token";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    await tick();
    clickButton(m.publish_save_and_publish());
    await flushAsync();
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", cancelable: true }));
    expect(ui.activeModal).toBe("publish");
  });
});
