import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from "vite-plus/test";

import RecallSettings from "./RecallSettings.svelte";
import { ConfigService } from "../../api/generated/index";
import { ApiError } from "../../api/runtime.js";
import { settings, type RecallExtractSettings } from "../../stores/settings.svelte.js";

vi.mock("../../api/generated/index", async (importOriginal) => {
  const orig = await importOriginal<typeof import("../../api/generated/index")>();
  return { ...orig, ConfigService: { postApiV1ConfigRecallTest: vi.fn() } };
});

const testRoute = ConfigService.postApiV1ConfigRecallTest as unknown as ReturnType<typeof vi.fn>;

function saved(over: Partial<RecallExtractSettings> = {}): RecallExtractSettings {
  return {
    enabled: false,
    endpoint: "",
    model: "",
    api_key_source: "none",
    available: true,
    ...over,
  } as RecallExtractSettings;
}

const serverInput = () => screen.getByLabelText("Model server") as HTMLInputElement;
const toggle = () => screen.getByRole("switch", { name: "Recall" }) as HTMLInputElement;
const testButton = () => screen.getByRole("button", { name: "Test" });

async function listModels(models: string[]): Promise<void> {
  testRoute.mockResolvedValueOnce({ models });
  await fireEvent.click(testButton());
  await screen.findByText(`Found ${models.length} ${models.length === 1 ? "model" : "models"}`);
}

async function checkModel(): Promise<void> {
  testRoute.mockResolvedValueOnce({});
  await fireEvent.click(testButton());
  await screen.findByText("Model works");
}

async function pick(name: string): Promise<void> {
  await fireEvent.click(screen.getByTitle("Model"));
  await fireEvent.mouseDown(await screen.findByRole("option", { name }));
}

function apiError(message: string): ApiError {
  return new ApiError(400, message);
}

describe("RecallSettings", () => {
  let save: MockInstance<typeof settings.save>;

  beforeEach(() => {
    vi.clearAllMocks();
    settings.recallExtract = saved();
    settings.readOnly = false;
    settings.restartSupported = true;
    settings.restartRequired = false;
    settings.restarting = false;
    settings.saveError = null;
    vi.spyOn(settings, "restartDaemon").mockResolvedValue();
    save = vi.spyOn(settings, "save");
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("lists models from the default server, then checks the chosen one", async () => {
    render(RecallSettings);
    expect(serverInput().value).toBe("http://localhost:11434/v1");

    await listModels(["llama3.2", "qwen3:8b"]);
    expect(testRoute).toHaveBeenLastCalledWith({ endpoint: "http://localhost:11434/v1" });

    await pick("qwen3:8b");
    await checkModel();
    expect(testRoute).toHaveBeenLastCalledWith({
      endpoint: "http://localhost:11434/v1",
      model: "qwen3:8b",
    });
  });

  it("shows the server's reason when Test fails", async () => {
    render(RecallSettings);
    testRoute.mockRejectedValueOnce(apiError("This model can't finish an answer. Pick another."));
    await fireEvent.click(testButton());

    expect(
      await screen.findByText("This model can't finish an answer. Pick another."),
    ).toBeTruthy();
  });

  it("clears the Test result when a field changes", async () => {
    render(RecallSettings);
    await listModels(["qwen3:8b"]);

    await fireEvent.input(serverInput(), { target: { value: "http://127.0.0.1:8080/v1" } });

    expect(screen.queryByText("Found 1 model")).toBeNull();
    expect(screen.getAllByText("Click Test to load models").length).toBeGreaterThan(0);
  });

  it("turns on only after Test says the chosen model works, or with the saved setup", async () => {
    const { unmount } = render(RecallSettings);
    expect(toggle().disabled).toBe(true);

    await listModels(["nomic-embed-text", "qwen3:8b"]);
    await pick("nomic-embed-text");
    expect(toggle().disabled).toBe(true);

    testRoute.mockRejectedValueOnce(
      apiError("nomic-embed-text can't write Recall entries. Pick another model."),
    );
    await fireEvent.click(testButton());
    await screen.findByText("nomic-embed-text can't write Recall entries. Pick another model.");
    expect(toggle().disabled).toBe(true);

    await pick("qwen3:8b");
    expect(toggle().disabled).toBe(true);
    await checkModel();
    expect(toggle().disabled).toBe(false);

    await pick("nomic-embed-text");
    expect(toggle().disabled).toBe(true);
    unmount();

    settings.recallExtract = saved({ endpoint: "http://localhost:11434/…", model: "qwen3:8b" });
    render(RecallSettings);
    expect(toggle().disabled).toBe(false);
  });

  it("keeps Recall off after Test fails on the saved setup", async () => {
    settings.recallExtract = saved({ endpoint: "http://localhost:11434/…", model: "qwen3:8b" });
    render(RecallSettings);
    expect(toggle().disabled).toBe(false);

    await listModels(["qwen3:8b"]);
    expect(toggle().disabled).toBe(false);

    testRoute.mockRejectedValueOnce(apiError("qwen3:8b can't write Recall entries."));
    await fireEvent.click(testButton());
    await screen.findByText("qwen3:8b can't write Recall entries.");
    expect(toggle().disabled).toBe(true);

    await checkModel();
    expect(toggle().disabled).toBe(false);
  });

  it("labels the switch with its state", () => {
    settings.recallExtract = saved({ enabled: true, model: "qwen3:8b" });
    const { unmount } = render(RecallSettings);
    expect(toggle().closest("label")?.textContent?.trim()).toBe("On");
    unmount();

    settings.recallExtract = saved({ model: "qwen3:8b" });
    render(RecallSettings);
    expect(toggle().closest("label")?.textContent?.trim()).toBe("Off");
  });

  it("shows one hint under a saved server", () => {
    settings.recallExtract = saved({ endpoint: "http://localhost:11434/v1", model: "qwen3:8b" });
    render(RecallSettings);

    expect(
      screen.getByText(
        "Session text is sent to this server. Leave empty to keep the saved server.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText("Session text is sent to this server.")).toBeNull();
  });

  it("saves then restarts when Recall turns on", async () => {
    save.mockImplementation(async () => {
      settings.recallExtract = saved({
        enabled: true,
        endpoint: "http://localhost:11434/…",
        model: "qwen3:8b",
      });
      settings.restartRequired = true;
      return true;
    });
    render(RecallSettings);
    await listModels(["qwen3:8b"]);
    await checkModel();
    await fireEvent.click(toggle());

    await waitFor(() => expect(settings.restartDaemon).toHaveBeenCalledWith(null));
    expect(save).toHaveBeenCalledWith({
      recall_extract: { enabled: true, model: "qwen3:8b", endpoint: "http://localhost:11434/v1" },
    });
    expect(serverInput().value).toBe("");
    expect(serverInput().placeholder).toBe("http://localhost:11434/…");
  });

  it.each([
    {
      name: "on",
      enabled: false,
      error: "model server address must use https",
      saves: { enabled: true, model: "qwen3:8b", endpoint: "http://localhost:11434/v1" },
    },
    {
      name: "off",
      enabled: true,
      error: "config.toml is not writable",
      saves: { enabled: false },
    },
  ])(
    "leaves the switch as it was with the error when turning $name fails",
    async ({ enabled, error, saves }) => {
      settings.recallExtract = saved(
        enabled ? { enabled, endpoint: "http://localhost:11434/…", model: "qwen3:8b" } : {},
      );
      save.mockImplementation(async () => {
        settings.saveError = error;
        return false;
      });
      render(RecallSettings);
      if (!enabled) {
        await listModels(["qwen3:8b"]);
        await checkModel();
      }
      await fireEvent.click(toggle());

      expect(await screen.findByRole("alert")).toHaveProperty("textContent", error);
      expect(toggle().checked).toBe(enabled);
      expect(save).toHaveBeenCalledWith({ recall_extract: saves });
      expect(settings.restartDaemon).not.toHaveBeenCalled();
    },
  );

  it("offers Save for an edit while Recall is on, keeping the saved key", async () => {
    settings.recallExtract = saved({
      enabled: true,
      endpoint: "http://localhost:11434/…",
      model: "qwen3:8b",
      api_key_source: "saved",
    });
    save.mockResolvedValue(true);
    render(RecallSettings);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();

    await listModels(["llama3.2", "qwen3:8b"]);
    await pick("llama3.2");
    const saveButton = screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
    expect(saveButton.disabled).toBe(true);
    await checkModel();
    await fireEvent.click(saveButton);

    expect(save).toHaveBeenCalledWith({ recall_extract: { enabled: true, model: "llama3.2" } });
  });

  it.each([
    { name: "Save", enabled: true, hint: "Click Test, then Save to remove the saved key." },
    {
      name: "the switch",
      enabled: false,
      hint: "Click Test, then turn Recall on to remove the saved key.",
    },
  ])("removes the saved key with one Test, then $name", async ({ enabled, hint }) => {
    settings.recallExtract = saved({
      enabled,
      endpoint: "https://api.example.test/…",
      model: "qwen3:8b",
      api_key_source: "saved",
    });
    save.mockResolvedValue(true);
    render(RecallSettings);

    await fireEvent.click(screen.getByRole("button", { name: "Remove saved key" }));
    expect(screen.getByText(hint)).toBeTruthy();
    if (!enabled) expect(toggle().disabled).toBe(true);
    await checkModel();
    expect(testRoute).toHaveBeenLastCalledWith({ api_key: "", model: "qwen3:8b" });
    await fireEvent.click(enabled ? screen.getByRole("button", { name: "Save" }) : toggle());

    expect(save).toHaveBeenCalledWith({
      recall_extract: { enabled: true, model: "qwen3:8b", api_key: "" },
    });
  });

  it("drops the saved key hint once a new key or server is typed", async () => {
    settings.recallExtract = saved({
      enabled: true,
      endpoint: "https://api.example.test/…",
      model: "qwen3:8b",
      api_key_source: "saved",
    });
    render(RecallSettings);
    const keyInput = screen.getByLabelText("API key") as HTMLInputElement;

    await fireEvent.input(keyInput, { target: { value: "sk-new" } });
    expect(screen.queryByText("Saved key")).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove saved key" })).toBeNull();

    await fireEvent.input(keyInput, { target: { value: "" } });
    expect(screen.getByText("Saved key")).toBeTruthy();

    await fireEvent.input(serverInput(), { target: { value: "https://other.example.test/v1" } });
    expect(screen.queryByText("Saved key")).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove saved key" })).toBeNull();
  });

  it.each(["first pick", "single model", "new key", "key removal"])(
    "shows one Test hint for %s",
    async (scenario) => {
      const savedSetup = scenario === "new key" || scenario === "key removal";
      if (savedSetup) {
        settings.recallExtract = saved({
          enabled: true,
          endpoint: "https://api.example.test/…",
          model: "qwen3:8b",
          api_key_source: "saved",
        });
      }
      render(RecallSettings);
      expect(screen.queryByText("Click Test to check this model.")).toBeNull();

      if (scenario === "first pick") {
        await listModels(["nomic-embed-text", "qwen3:8b"]);
        expect(screen.queryByText("Click Test to check this model.")).toBeNull();
        await pick("qwen3:8b");
      } else if (scenario === "single model") {
        await listModels(["qwen3:8b"]);
      } else if (scenario === "new key") {
        await fireEvent.input(screen.getByLabelText("API key"), { target: { value: "sk-new" } });
      } else {
        await fireEvent.click(screen.getByRole("button", { name: "Remove saved key" }));
      }

      const control = savedSetup
        ? (screen.getByRole("button", { name: "Save" }) as HTMLButtonElement)
        : toggle();
      expect(control.disabled).toBe(true);
      expect(screen.getAllByText(/Click Test/)).toHaveLength(1);
      if (scenario === "new key") {
        await listModels(["qwen3:8b"]);
        expect(screen.getAllByText(/Click Test/)).toHaveLength(1);
      }
      if (scenario !== "key removal") {
        await checkModel();
        expect(control.disabled).toBe(false);
        expect(screen.queryByText(/Click Test/)).toBeNull();
      }
    },
  );

  it("hides file paths in a Test error", async () => {
    render(RecallSettings);
    testRoute.mockRejectedValueOnce(
      apiError(
        "cannot use secret file /home/user/.agentsview/recall-api-key-ABC: parent directory is writable.",
      ),
    );
    await fireEvent.click(testButton());

    expect(
      await screen.findByText("cannot use secret file …: parent directory is writable."),
    ).toBeTruthy();
  });

  it("takes a typed model name when the server can't list its models", async () => {
    save.mockResolvedValue(true);
    render(RecallSettings);
    await fireEvent.input(serverInput(), { target: { value: "https://models.example.test/v1" } });
    testRoute.mockRejectedValueOnce(
      apiError("This address doesn't list models. Check it; most end in /v1."),
    );
    await fireEvent.click(testButton());
    await screen.findByText("This address doesn't list models. Check it; most end in /v1.");

    const modelInput = screen.getByLabelText("Model") as HTMLInputElement;
    await fireEvent.input(modelInput, { target: { value: "deployed-model" } });
    expect(toggle().disabled).toBe(true);
    await checkModel();
    expect(testRoute).toHaveBeenLastCalledWith({
      endpoint: "https://models.example.test/v1",
      model: "deployed-model",
    });

    await fireEvent.click(toggle());
    await waitFor(() =>
      expect(save).toHaveBeenCalledWith({
        recall_extract: {
          enabled: true,
          model: "deployed-model",
          endpoint: "https://models.example.test/v1",
        },
      }),
    );
  });

  it("warns and asks for a typed model when the server lists none", async () => {
    render(RecallSettings);
    testRoute.mockResolvedValueOnce({ models: [] });
    await fireEvent.click(testButton());

    const note = await screen.findByText("The server listed no models.");
    expect(note.classList.contains("test-ok")).toBe(false);
    expect(screen.queryByText("Found 0 models")).toBeNull();
    expect(screen.getByLabelText("Model")).toBeTruthy();
    expect(screen.getByText("Type the model's name, then Test it.")).toBeTruthy();
  });

  it("disables the panel on a server that can't change Recall", async () => {
    settings.recallExtract = saved({ available: false });
    render(RecallSettings);

    expect(screen.getByText("Recall can't be changed on this server.")).toBeTruthy();
    expect(serverInput().disabled).toBe(true);
    expect((testButton() as HTMLButtonElement).disabled).toBe(true);
  });
});
