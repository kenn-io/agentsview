import "./fonts.css";
import "@kenn-io/kit-ui/theme.css";
// kit-ui's named themes. Inert until <html> carries data-kit-theme, which
// kit-ui's theme store sets only when a theme name is selected.
import "@kenn-io/kit-ui/themes.css";
import "@kenn-io/kit-ui/mermaid.css";
import "./app.css";
import { restoreDesktopRemoteSelection } from "./lib/api/desktopRemote.js";

const target = document.getElementById("app");

if (!target) {
  throw new Error("Root element 'app' not found. Cannot mount application.");
}

// The desktop's remote-server choice must be in localStorage before any store
// reads it, so the rest of the app loads only after it is restored.
await restoreDesktopRemoteSelection();
const { startApp } = await import("./start.js");
startApp(target);
