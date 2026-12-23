// @vitest-environment jsdom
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

function findButton(label: string) {
  const button = [...document.querySelectorAll("button")].find(
    (candidate) => candidate.textContent?.trim() === label,
  );
  expect(button).toBeDefined();
  return button!;
}

async function confirmPublish() {
  findButton(m.publish_confirm()).click();
  await flushAsync();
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
    await confirmPublish();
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
    await confirmPublish();

    expect(reportTelemetry).toHaveBeenCalledExactlyOnceWith("export_run", { format });
    const baseUrl = `https://gist.github.com/${target ? "insight" : "session"}`;
    for (const [label, url] of [
      [m.publish_view_url(), `${baseUrl}/view`],
      [m.publish_gist_url(), baseUrl],
    ] as const) {
      const copy = document.querySelector<HTMLElement>(
        `[role="button"][aria-label="${m.publish_copy_url({ label, url })}"]`,
      );
      expect(copy).not.toBeNull();
      copy!.click();
      await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(url));
    }
  });

  it.each([
    [false, m.publish_confirm_public()],
    [true, m.publish_confirm_secret()],
  ])("waits for confirmation before publishing with secret=%s", async (secret, warning) => {
    ui.publishSecret = secret;
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();

    const describedBy = findButton(m.publish_confirm()).getAttribute("aria-describedby");
    expect(document.getElementById(describedBy!)?.textContent?.trim()).toBe(warning);
    expect(services.postApiV1SessionsByIdPublish).not.toHaveBeenCalled();

    await confirmPublish();
    expect(services.postApiV1SessionsByIdPublish).toHaveBeenCalledExactlyOnceWith(
      { id: "session-123" },
      { secret },
    );
  });

  it("closes without publishing when the confirmation is cancelled", async () => {
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();

    findButton(m.publish_cancel()).click();
    await flushAsync();

    expect(ui.activeModal).toBeNull();
    expect(services.postApiV1SessionsByIdPublish).not.toHaveBeenCalled();
    expect(services.postApiV1InsightsByIdPublish).not.toHaveBeenCalled();
  });

  it("keeps focus in the dialog when a view replaces the focused button", async () => {
    services.postApiV1SessionsByIdPublish.mockRejectedValueOnce(new Error("Publish failed"));
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    await tick();
    document.querySelector<HTMLButtonElement>(".kit-modal-close")!.focus();

    services.resolveConfig({ configured: true });
    await flushAsync();
    await tick();
    expect(document.activeElement).toBe(findButton(m.publish_cancel()));

    findButton(m.publish_confirm()).focus();
    await confirmPublish();
    await tick();
    expect(document.activeElement).toBe(findButton(m.publish_retry()));
  });

  it("keeps focus in the dialog during and after an upload", async () => {
    let finishUpload = (_response: { gist_url: string; view_url: string }) => {};
    services.postApiV1SessionsByIdPublish.mockReturnValueOnce(
      new Promise((resolve) => {
        finishUpload = resolve;
      }),
    );
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();

    findButton(m.publish_confirm()).focus();
    await confirmPublish();
    await tick();
    expect(document.activeElement?.textContent?.trim()).toBe(m.publish_creating_public());

    finishUpload({
      gist_url: "https://gist.github.com/a",
      view_url: "https://gist.github.com/a/view",
    });
    await flushAsync();
    await tick();
    expect(document.activeElement).toBe(findButton(m.publish_close_btn()));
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
});
