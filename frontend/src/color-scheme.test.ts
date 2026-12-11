import { afterEach, describe, expect, it, vi } from "vite-plus/test";
// public/color-scheme.js runs as a plain script before the stylesheet loads.
import script from "../public/color-scheme.js?raw";

function paint(stored: string | null, deviceDark: boolean): string | undefined {
  if (stored === null) localStorage.removeItem("theme");
  else localStorage.setItem("theme", stored);
  vi.spyOn(window, "matchMedia").mockImplementation(
    (query: string) =>
      ({
        matches: query === "(prefers-color-scheme: dark)" && deviceDark,
        media: query,
      }) as MediaQueryList,
  );
  // Runs the file's text the way the page's <script> tag does.
  // oxlint-disable-next-line no-implied-eval
  const run = new Function(script) as () => void;
  run();
  return document.head.querySelector<HTMLMetaElement>('meta[name="color-scheme"]')?.content;
}

describe("color-scheme.js", () => {
  afterEach(() => {
    document.head.querySelectorAll('meta[name="color-scheme"]').forEach((meta) => meta.remove());
    document.documentElement.classList.remove("dark");
    localStorage.removeItem("theme");
    vi.restoreAllMocks();
  });

  it("paints dark before the stylesheet when dark is saved, whatever the device", () => {
    expect(paint("dark", false)).toBe("dark");
  });

  it("paints light when light is saved on a dark device", () => {
    expect(paint("light", true)).toBe("light");
  });

  it("follows a dark device in Match device mode", () => {
    expect(paint("system", true)).toBe("dark");
  });

  it("follows a light device when no mode was saved", () => {
    expect(paint(null, false)).toBe("light");
  });

  // kit-ui's stylesheet sets :root to light and only :root.dark to dark, so
  // without the class the page turns white once the stylesheet loads and
  // stays white until the app starts.
  it("keeps a dark page dark once the stylesheet loads", () => {
    paint("dark", false);
    expect(document.documentElement.classList.contains("dark")).toBe(true);
  });

  it("leaves a light page light once the stylesheet loads", () => {
    paint("light", true);
    expect(document.documentElement.classList.contains("dark")).toBe(false);
  });
});
