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
});
