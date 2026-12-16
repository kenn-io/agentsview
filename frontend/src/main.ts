import { mount, unmount } from "svelte";
import "./fonts.css";
import "@kenn-io/kit-ui/theme.css";
// kit-ui's named themes. Inert until <html> carries data-kit-theme, which
// kit-ui's theme store sets only when a theme name is selected.
import "@kenn-io/kit-ui/themes.css";
import "@kenn-io/kit-ui/mermaid.css";
import "./app.css";
import { initI18n } from "./lib/i18n/index.js";
import { installPerfFetchInstrumentation } from "./lib/stores/perf.svelte.js";
// Applies saved message colors before the first render.
import "./lib/stores/messageColors.svelte.js";
import { restoreDesktopRemoteSelection } from "./lib/api/runtime.js";
import { restoreDesktopPreferences } from "./lib/api/desktopPreferences.js";

const target = document.getElementById("app");

if (!target) {
  throw new Error("Root element 'app' not found. Cannot mount application.");
}

async function chooseArchive(target: HTMLElement): Promise<void> {
  try {
    await restoreDesktopRemoteSelection();
  } catch {
    const { default: Recovery } = await import("./RemoteRecovery.svelte");
    await new Promise<void>((resolve) => {
      const recovery = mount(Recovery, {
        target,
        props: {
          onready: () => {
            void unmount(recovery);
            resolve();
          },
        },
      });
    });
  }
}

// Some stores capture their initial server when the module loads. Don't even
// import them until the saved choice is known or the user chooses local.
initI18n();
await Promise.all([chooseArchive(target), restoreDesktopPreferences()]);
const { default: App } = await import("./App.svelte");

installPerfFetchInstrumentation();

const hostThemeChoice = (
  globalThis as typeof globalThis & {
    __KIT_UI_HOST_THEME_CHOICE__?: { subscribe?: unknown };
  }
).__KIT_UI_HOST_THEME_CHOICE__;
if (typeof hostThemeChoice?.subscribe === "function") {
  document.documentElement.setAttribute("data-kit-host", "");
}

mount(App, { target });
