import { desktopSettings } from "./browserHost.js";

// Only these UI preferences travel between ports. Never copy the whole origin.
type Key =
  | "theme"
  | "themeName"
  | "highContrast"
  | "sidebarWidth"
  | "groupMode"
  | "messageLayout"
  | "readingWidth"
  | "readProgress";
type Preferences = Partial<Record<Key, string>>;
let values: Preferences | undefined;
let timer: ReturnType<typeof setTimeout> | undefined;
let saving: Promise<void> | undefined;
let dirty = false;

export async function restoreDesktopPreferences(): Promise<void> {
  const host = desktopSettings();
  if (!host) return;
  try {
    values = (await host.invoke<Preferences | null>("read_desktop_preferences")) ?? {};
    window.addEventListener("pagehide", () => void flushDesktopPreferences());
  } catch (error) {
    // Do not overwrite an unreadable file with defaults.
    console.warn("Could not load desktop preferences:", error);
  }
}

export function desktopPreference(key: Key): string | undefined {
  return values?.[key];
}

// Coalesce scrolling and resizing. At most one write and one newer snapshot
// can be pending, even while the disk is slow.
export function rememberPreference(key: Key, value: string): void {
  if (!values || values[key] === value) return;
  values[key] = value;
  dirty = true;
  timer ??= setTimeout(() => void flushDesktopPreferences(), 400);
}

export async function flushDesktopPreferences(): Promise<void> {
  clearTimeout(timer);
  timer = undefined;
  while (saving) await saving;
  if (!dirty || !values) return;
  dirty = false;
  saving = desktopSettings()
    ?.invoke<void>("persist_desktop_preferences", { preferences: { ...values } })
    .catch((error: unknown) => {
      dirty = true;
      console.warn("Could not save desktop preferences:", error);
    })
    .finally(() => {
      saving = undefined;
    });
  await saving;
}
