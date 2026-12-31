// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vite-plus/test";
import { flushSync, mount, unmount } from "svelte";
import DesktopBetaNotice from "./DesktopBetaNotice.svelte";
import * as telemetry from "../../utils/telemetry.js";

const reportTelemetry = vi.spyOn(telemetry, "reportTelemetry").mockImplementation(() => {});

let component: ReturnType<typeof mount> | undefined;

async function render(respond: () => Promise<Response>) {
  const fetchMock = vi.fn(respond);
  vi.stubGlobal("fetch", fetchMock);
  component = mount(DesktopBetaNotice, { target: document.body });
  await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
  // Let the component settle on the response before asserting that it is empty.
  await new Promise((resolve) => setTimeout(resolve, 0));
  flushSync();
}

afterEach(async () => {
  if (component) await unmount(component);
  component = undefined;
  vi.unstubAllGlobals();
  reportTelemetry.mockClear();
});

it("shows the claimed notice until it is dismissed", async () => {
  await render(async () =>
    Response.json({
      text: "Join the beta:",
      url: "https://example.com/?utm_source=app#beta",
    }),
  );
  expect(document.body.textContent).toContain("Join the beta:");
  expect(document.querySelector("a")?.href).toBe("https://example.com/?utm_source=app#beta");
  expect(document.querySelector("a")?.textContent?.trim()).toBe("https://example.com/#beta");

  expect(reportTelemetry.mock.calls).toEqual([["beta_notice_shown"]]);

  document.querySelector("a")!.click();
  expect(reportTelemetry.mock.calls).toEqual([["beta_notice_shown"], ["beta_notice_clicked"]]);

  document.querySelector("button")!.click();
  flushSync();
  expect(document.querySelector(".desktop-beta-notice")).toBeNull();
});

it.each([
  ["the notice was already seen", async () => new Response(null, { status: 204 })],
  ["the server has no such route", async () => new Response("not found", { status: 404 })],
  ["the reply has no link", async () => Response.json({ text: "Join the beta:" })],
  ["the request fails", () => Promise.reject(new TypeError("offline"))],
])("shows nothing when %s", async (_name, respond) => {
  await render(respond);
  expect(document.querySelector(".desktop-beta-notice")).toBeNull();
  expect(reportTelemetry).not.toHaveBeenCalled();
});

it.each([
  ["a middle click", 1, [["beta_notice_shown"], ["beta_notice_clicked"]]],
  ["a right click", 2, [["beta_notice_shown"]]],
])("reports %s correctly", async (_name, button, expected) => {
  await render(async () =>
    Response.json({ text: "Join the beta:", url: "https://example.com/beta" }),
  );
  document.querySelector("a")!.dispatchEvent(new MouseEvent("auxclick", { button, bubbles: true }));
  expect(reportTelemetry.mock.calls).toEqual(expected);
});

it("waits for a background tab to become visible", async () => {
  const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
  const fetchMock = vi.fn(async () =>
    Response.json({ text: "Join the beta:", url: "https://example.com/beta" }),
  );
  vi.stubGlobal("fetch", fetchMock);
  component = mount(DesktopBetaNotice, { target: document.body });
  flushSync();
  expect(fetchMock).not.toHaveBeenCalled();

  visibility.mockReturnValue("visible");
  document.dispatchEvent(new Event("visibilitychange"));
  document.dispatchEvent(new Event("visibilitychange"));
  await vi.waitFor(() => expect(document.querySelector("a")).not.toBeNull());
  expect(fetchMock).toHaveBeenCalledOnce();
  visibility.mockRestore();
});
