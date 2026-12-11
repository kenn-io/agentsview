// Paints the page's backdrop in the saved light or dark mode before the
// stylesheet loads. hold-first-paint keeps the page transparent until then,
// so without this a dark page shows the browser's white backdrop on every
// load, including the reload after a restart. kit-ui's theme store owns the
// mode; this reads the same "theme" key that initTheme in
// src/lib/stores/ui.svelte.ts passes it. The stylesheet sets :root to light
// and only :root.dark to dark, so this also adds the dark class kit-ui adds
// once the app starts; without it the page turns white in between.
(() => {
  let mode = null;
  try {
    mode = localStorage.getItem("theme");
  } catch {
    // Storage blocked: fall back to the device setting, as kit-ui does.
  }
  const dark =
    mode === "dark" || (mode !== "light" && matchMedia("(prefers-color-scheme: dark)").matches);
  const meta = document.createElement("meta");
  meta.name = "color-scheme";
  meta.content = dark ? "dark" : "light";
  document.head.append(meta);
  if (dark) document.documentElement.classList.add("dark");
})();
