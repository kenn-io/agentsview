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
    expect(document.querySelector(".modal-error-text")?.textContent).toBe("Publish failed");
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("export");
  });

  it("reports a failed copy for only the chosen published URL", async () => {
    vi.stubGlobal("navigator", {
      clipboard: { writeText: vi.fn().mockRejectedValue(new Error("denied")) },
    });
    const execDescriptor = Object.getOwnPropertyDescriptor(document, "execCommand");
    Object.defineProperty(document, "execCommand", {
      configurable: true,
      value: vi.fn().mockReturnValue(false),
    });
    onTestFinished(() => {
      vi.unstubAllGlobals();
      if (execDescriptor) Object.defineProperty(document, "execCommand", execDescriptor);
      else Reflect.deleteProperty(document, "execCommand");
    });
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();

    const gistUrl = "https://gist.github.com/session";
    const gistCopy = document.querySelector<HTMLButtonElement>(
      `button[aria-label="${m.publish_copy_url({ label: m.publish_gist_url(), url: gistUrl })}"]`,
    );
    expect(gistCopy).not.toBeNull();
    gistCopy!.click();
    await vi.waitFor(() =>
      expect(gistCopy!.closest(".url-field")!.querySelector('[role="status"]')?.textContent).toBe(
        "Couldn't copy",
      ),
    );
    const viewStatus = document.querySelectorAll(".url-field")[0]!.querySelector('[role="status"]');
    expect(viewStatus?.textContent).toBe("");
  });

  it.each([
    [null, "gist"],
    [{ kind: "insight" as const, id: 42 }, "insight_gist"],
  ])("reports export_run when publishing %o", async (target, format) => {
    reportTelemetry.mockClear();
    if (target) ui.setPublishTarget(target);
    ui.activeModal = "publish";
    component = mount(PublishModal, { target: document.body });
    services.resolveConfig({ configured: true });
    await flushAsync();

    expect(reportTelemetry).toHaveBeenCalledExactlyOnceWith("export_run", { format });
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
