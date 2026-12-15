import { mount } from "svelte";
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

// Some stores capture their initial server when the module loads.
await Promise.all([restoreDesktopRemoteSelection(), restoreDesktopPreferences()]);
const { default: App } = await import("./App.svelte");

installPerfFetchInstrumentation();
initI18n();

const hostThemeChoice = (
  globalThis as typeof globalThis & {
    __KIT_UI_HOST_THEME_CHOICE__?: { subscribe?: unknown };
  }
).__KIT_UI_HOST_THEME_CHOICE__;
if (typeof hostThemeChoice?.subscribe === "function") {
  document.documentElement.setAttribute("data-kit-host", "");
}

mount(App, { target });
