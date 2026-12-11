import { cleanup, render } from "@testing-library/svelte";
import { tick } from "svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";
import { settings } from "../../stores/settings.svelte.js";
import RestartAction from "./RestartAction.svelte";

beforeEach(() => {
  settings.restartSupported = true;
  settings.restartFailed = false;
  settings.restartCanRetry = false;
  settings.restartError = null;
  settings.restarting = false;
  settings.saving = false;
  settings.requireAuth = false;
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("RestartAction", () => {
  it.each([undefined, false])(
    "shows manual guidance for an unsupported server when recovery steps are %s",
    (recoverySteps) => {
      settings.restartSupported = false;
      const { getByRole, queryByRole } = render(RestartAction, {
        notice: "Example notice",
        recoverySteps,
      });
      expect(queryByRole("button", { name: /Restart/ })).toBeNull();
      expect(Boolean(queryByRole("button", { name: "Check connection" }))).toBe(
        recoverySteps === false,
      );
      expect(getByRole("status").textContent).toContain(
        "Restart AgentsView the way you started it",
      );
    },
  );

  it("mentions signing in again only when auth is on", async () => {
    const { getByRole } = render(RestartAction, { notice: "Example notice" });
    expect(getByRole("status").textContent).not.toContain("sign in again");

    settings.requireAuth = true;
    await tick();
    expect(getByRole("status").textContent).toContain("You may need to sign in again.");
  });

  it.each([
    [false, undefined, undefined],
    [true, undefined, undefined],
    [false, false, undefined],
    [true, false, undefined],
    [false, undefined, "restart failed."],
  ] as const)(
    "shows recovery with retry availability %s, recovery steps %s, and error %s",
    (canRetry, recoverySteps, error) => {
      settings.restartFailed = true;
      settings.restartCanRetry = canRetry;
      settings.restartError = error ?? null;
      const { getByRole, getByText, queryByRole } = render(RestartAction, {
        notice: "Example notice",
        recoverySteps,
      });
      expect(getByText(/If the server stopped or never restarted/i)).toBeTruthy();
      expect(document.body.textContent?.includes("agentsview serve status")).toBe(
        recoverySteps !== false,
      );
      expect(Boolean(queryByRole("button", { name: "Restart now" }))).toBe(canRetry || !!error);
      expect(Boolean(queryByRole("button", { name: "Check connection" }))).toBe(!error);
      if (error) {
        const alert = getByRole("alert");
        expect(alert.textContent).toContain("couldn't restart from this page");
        expect(alert.textContent).toContain("Reason: restart failed.");
        expect(alert.textContent).not.toContain("failed..");
        expect(alert.textContent).toContain(
          "Run agentsview serve status and open the address it prints.",
        );
      } else if (canRetry)
        expect(getByRole("status").textContent).toContain("may not have reached");
      else expect(getByRole("status").textContent).toContain("has not reconnected");
    },
  );

  it("hides file paths in the restart reason", () => {
    settings.restartFailed = true;
    settings.restartError =
      "cannot use secret file /home/user/.agentsview/key-ABC: parent directory is writable.";
    const { getByRole } = render(RestartAction, { notice: "Example notice" });

    const alert = getByRole("alert");
    expect(alert.textContent).toContain(
      "Reason: cannot use secret file …: parent directory is writable",
    );
    expect(alert.textContent).not.toContain("/home/user");
  });
});
