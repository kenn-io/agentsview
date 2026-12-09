import { mount } from "svelte";
import App from "./App.svelte";
import { initI18n } from "./lib/i18n/index.js";
import { installPerfFetchInstrumentation } from "./lib/stores/perf.svelte.js";
// Applies saved message colors before the first render.
import "./lib/stores/messageColors.svelte.js";

export function startApp(target: HTMLElement): void {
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
}
