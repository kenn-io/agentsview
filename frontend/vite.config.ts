import { execSync } from "node:child_process";
import { cpSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vite-plus";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import { paraglideVitePlugin } from "@inlang/paraglide-js";
import { themeFirstPaint } from "@kenn-io/kit-ui/vite";

function gitCommit(): string {
  try {
    return execSync("git rev-parse --short HEAD", {
      encoding: "utf-8",
    }).trim();
  } catch {
    return "unknown";
  }
}

// Inlined verbatim: the Go server's CSP allows this script by the SHA-256
// of the file's bytes (holdFirstPaintScriptHash in internal/server).
const holdFirstPaint = readFileSync(new URL("./src/hold-first-paint.js", import.meta.url), "utf-8");
const charsetTag = '<meta charset="UTF-8" />';

const apiTarget = process.env.VITE_API_TARGET ?? "http://127.0.0.1:8080";
const apiTargetOrigin = new URL(apiTarget).origin;

function isIPv4LoopbackLiteral(hostname: string): boolean {
  const parts = hostname.split(".");
  if (parts.length !== 4 || parts[0] !== "127") return false;
  return parts.every((part) => {
    if (!/^\d+$/.test(part)) return false;
    const value = Number(part);
    return value >= 0 && value <= 255;
  });
}

function isLoopbackHostname(hostname: string): boolean {
  const lower = hostname.toLowerCase();
  const unbracketed = lower.startsWith("[") && lower.endsWith("]") ? lower.slice(1, -1) : lower;
  return lower === "localhost" || isIPv4LoopbackLiteral(unbracketed) || unbracketed === "::1";
}

function requestOriginMatchesLoopbackDevServer(
  origin: string | undefined,
  host: string | undefined,
): boolean {
  if (!origin || !host) return false;
  try {
    const originURL = new URL(origin);
    const hostURL = new URL(`${originURL.protocol}//${host}`);
    return originURL.host === hostURL.host && isLoopbackHostname(originURL.hostname);
  } catch {
    return false;
  }
}

export default defineConfig(({ command }) => {
  // Builds and checks also compile translations. Keep their generated output
  // separate from the runtime watched by an open development page.
  const testing = Boolean(process.env.VITEST);
  const liveDevelopment = command === "serve" && !testing;
  const separateTranslations =
    liveDevelopment || testing
      ? fileURLToPath(new URL(`./.paraglide/${testing ? "test" : "dev"}/`, import.meta.url))
      : undefined;
  return {
    fmt: {
      ignorePatterns: [
        // The repository's mdformat hook owns Markdown; oxfmt's list
        // indentation disagrees with it.
        "**/*.md",
        // Tests assert this captured payload's exact bytes.
        "src/lib/utils/__fixtures__/retained-tool-image-1735.json",
        // Copied verbatim from kenn-io/actions; the CSP pins its hash.
        "src/hold-first-paint.js",
      ],
    },
    lint: {
      // Copied verbatim from kenn-io/actions, and the CSP pins its hash, so
      // findings belong upstream.
      ignorePatterns: ["src/hold-first-paint.js"],
      jsPlugins: [{ name: "vite-plus", specifier: "vite-plus/oxlint-plugin" }],
      rules: {
        "vite-plus/prefer-vite-plus-imports": "error",
        "typescript/no-floating-promises": [
          "warn",
          {
            // Svelte's unmount() returns a promise that only waits when the
            // caller asks for outro transitions; otherwise it resolves at once.
            allowForKnownSafeCalls: [{ from: "package", name: "unmount", package: "svelte" }],
          },
        ],
      },
      overrides: [
        {
          // Tests pass mocked methods to expect() and vi.mocked(), which never
          // call them, so this rule reports only false positives there.
          // typescript-eslint's fix is a Vitest-aware variant that oxlint
          // does not have.
          files: ["**/*.test.ts"],
          rules: { "typescript/unbound-method": "off" },
        },
        {
          // Plain JavaScript has no types, so these rules apply only where
          // TypeScript can say what a value is.
          files: ["**/*.{ts,mts,cts,tsx,svelte}"],
          rules: {
            "typescript/no-explicit-any": "error",
            "typescript/no-unsafe-argument": "error",
            "typescript/no-unsafe-assignment": "error",
            "typescript/no-unsafe-call": "error",
            "typescript/no-unsafe-member-access": "error",
            "typescript/no-unsafe-return": "error",
          },
        },
        {
          // Test files that still rely on `any` when the rules were turned on.
          // This list may only shrink: fix a file and remove it here. New
          // test files are enforced.
          files: [
            "chrome-extension/gemini_fetch.test.ts",
            "chrome-extension/paths.test.ts",
            "chrome-extension/worker.test.ts",
            "e2e/activity-layout.spec.ts",
            "e2e/appearance-a11y.spec.ts",
            "e2e/command-palette.spec.ts",
            "e2e/dashboard-first-load.spec.ts",
            "e2e/data-mode.spec.ts",
            "e2e/friction.spec.ts",
            "e2e/go-to-session.spec.ts",
            "e2e/helpers/visit-server.ts",
            "e2e/navigation.spec.ts",
            "e2e/reasoning-effort.spec.ts",
            "e2e/recent-edits.spec.ts",
            "e2e/session-find-refresh.spec.ts",
            "e2e/session-find-regressions.spec.ts",
            "e2e/session-header.spec.ts",
            "e2e/session-timing.spec.ts",
            "e2e/settings-archive-content.spec.ts",
            "e2e/settings-layout.spec.ts",
            "e2e/settings-restart-real.spec.ts",
            "e2e/text-contrast.spec.ts",
            "e2e/tool-effectiveness.spec.ts",
            "e2e/transcript-view-switch.spec.ts",
            "e2e/visit-back-cache.spec.ts",
            "e2e/visit-ended.spec.ts",
            "src/App.test.ts",
            "src/lib/api/activity-report.test.ts",
            "src/lib/api/client.test.ts",
            "src/lib/api/liveHub.test.ts",
            "src/lib/api/recall.test.ts",
            "src/lib/components/analytics/SkillTrend.test.ts",
            "src/lib/components/analytics/ToolUsage.test.ts",
            "src/lib/components/content/MessageList.test.ts",
            "src/lib/components/content/SessionVitals.test.ts",
            "src/lib/components/content/SubagentInline.test.ts",
            "src/lib/components/content/ToolBlock.test.ts",
            "src/lib/components/data/DataPage.test.ts",
            "src/lib/components/data/ProjectBatchReclassificationEditor.test.ts",
            "src/lib/components/data/ProjectReclassificationEditor.test.ts",
            "src/lib/components/data/ProjectSessionPreviewCarousel.test.ts",
            "src/lib/components/data/ProjectWorkspace.test.ts",
            "src/lib/components/friction/SessionFrictionFindings.test.ts",
            "src/lib/components/import/ImportModal.test.ts",
            "src/lib/components/layout/SessionBreadcrumb.test.ts",
            "src/lib/components/modals/GoToSessionModal.test.ts",
            "src/lib/components/recall/RecallCorpusPanel.test.ts",
            "src/lib/components/recall/ToolEffectivenessReport.svelte.test.ts",
            "src/lib/components/settings/ToolImageCleanup.test.ts",
            "src/lib/components/usage/AttributionPanel.test.ts",
            "src/lib/components/usage/ModelVisibility.test.ts",
            "src/lib/stores/activity.test.ts",
            "src/lib/stores/analytics.test.ts",
            "src/lib/stores/browserSync.test.ts",
            "src/lib/stores/data.test.ts",
            "src/lib/stores/events.test.ts",
            "src/lib/stores/file-references.test.ts",
            "src/lib/stores/friction.test.ts",
            "src/lib/stores/insights.test.ts",
            "src/lib/stores/messages-history.test.ts",
            "src/lib/stores/messages.test.ts",
            "src/lib/stores/read-progress.test.ts",
            "src/lib/stores/search.test.ts",
            "src/lib/stores/sessionTiming.test.ts",
            "src/lib/stores/sessions.test.ts",
            "src/lib/stores/sync.test.ts",
            "src/lib/stores/ui.test.ts",
            "src/lib/stores/usage.test.ts",
            "src/lib/utils/health.test.ts",
            "src/lib/utils/keyboard.test.ts",
            "src/lib/utils/markdown.test.ts",
            "src/lib/utils/poll.test.ts",
            "src/lib/utils/syntax-highlight.test.ts",
            "src/lib/utils/telemetry.test.ts",
            "src/lib/utils/visit-ended.test.ts",
            "src/lib/virtual/createVirtualizer.test.ts",
          ],
          rules: {
            "typescript/no-explicit-any": "off",
            "typescript/no-unsafe-argument": "off",
            "typescript/no-unsafe-assignment": "off",
            "typescript/no-unsafe-call": "off",
            "typescript/no-unsafe-member-access": "off",
            "typescript/no-unsafe-return": "off",
          },
        },
      ],
      options: {
        typeAware: true,
        typeCheck: true,
      },
    },
    base: "/",
    experimental: {
      renderBuiltUrl(filename, { hostType }) {
        // Keep the worker URL relative to its JS chunk under a server base path.
        if (
          hostType === "js" &&
          (filename.includes("syntax-highlight.worker") || filename.includes("live.worker"))
        )
          return { relative: true };
      },
    },
    optimizeDeps: {
      exclude: ["@kenn-io/kit-ui"],
    },
    plugins: [
      themeFirstPaint({ storageKey: "theme" }),
      {
        // Hide the page until its stylesheets and fonts load. The script must
        // run before any stylesheet, and the charset must stay first.
        name: "hold-first-paint",
        transformIndexHtml(html) {
          const at = html.indexOf(charsetTag);
          if (at === -1 || html.indexOf(charsetTag, at + 1) !== -1) {
            throw new Error(`index.html must contain ${charsetTag} exactly once`);
          }
          return html.replace(
            charsetTag,
            () => `${charsetTag}\n    <script>${holdFirstPaint}</script>`,
          );
        },
      },
      {
        name: "chrome-extension",
        apply: "build",
        closeBundle() {
          cpSync(
            fileURLToPath(new URL("./chrome-extension/", import.meta.url)),
            fileURLToPath(new URL("./dist/chrome-extension/", import.meta.url)),
            {
              recursive: true,
              // Tests and their tsconfig stay out of the installed extension.
              filter: (source) => !source.endsWith(".test.ts") && !source.endsWith("tsconfig.json"),
            },
          );
          cpSync(
            fileURLToPath(new URL("../internal/importer/browser_requests/", import.meta.url)),
            fileURLToPath(new URL("./dist/chrome-extension/requests/", import.meta.url)),
            { recursive: true },
          );
        },
      },
      svelte(),
      paraglideVitePlugin({
        project: "./project.inlang",
        outdir: separateTranslations ?? "./src/lib/paraglide",
        // By default every message is its own module, and every test file loads
        // all of them again. One file per language, which Node.js reads without
        // Vite (see server.deps.external below), loads much faster.
        ...(testing && { outputStructure: "locale-modules" as const }),
        emitTsDeclarations: true,
        strategy: ["localStorage", "preferredLanguage", "baseLocale"],
        localStorageKey: "agentsview-locale",
      }),
    ],
    define: {
      "import.meta.env.VITE_BUILD_COMMIT": JSON.stringify(gitCommit()),
    },
    resolve: {
      conditions: ["browser"],
      alias: separateTranslations
        ? [{ find: /^(\.\.\/)+paraglide\//, replacement: separateTranslations }]
        : [],
    },
    server: {
      proxy: {
        "/api": {
          target: apiTarget,
          changeOrigin: true,
          configure(proxy) {
            proxy.on("proxyReq", (proxyReq, req) => {
              const origin = req.headers.origin;
              if (
                requestOriginMatchesLoopbackDevServer(
                  typeof origin === "string" ? origin : undefined,
                  req.headers.host,
                )
              ) {
                proxyReq.setHeader("Origin", apiTargetOrigin);
              }
            });
          },
        },
      },
    },
    build: {
      outDir: "dist",
      emptyOutDir: true,
      // The SPA is served from the local embedded Go binary, so chunk size
      // carries no network cost. Heavy libraries (mermaid, shiki, katex,
      // cytoscape) are already lazy chunks; the main entry sits just above
      // the default 500 kB threshold.
      chunkSizeWarningLimit: 1200,
      // Embed the woff2 faces in the render-blocking stylesheet so text
      // first paints in its final typeface instead of a fallback face.
      assetsInlineLimit: (file: string) => (file.endsWith(".woff2") ? true : undefined),
      rolldownOptions: {
        checks: {
          // Plugin time is dominated by vite-plus's internal vitest-resolver
          // plugin, which we cannot act on from this config.
          pluginTimings: false,
        },
      },
    },
    test: {
      environment: "jsdom",
      // Vite does not load the compiled translations, so watch mode cannot see
      // which tests use a changed message. Run all of them again.
      forceRerunTriggers: ["**/package.json", "**/vite.config.*", "**/messages/**/*.json"],
      exclude: ["e2e/**", "node_modules/**"],
      setupFiles: ["./src/vitest-setup.ts"],
      server: {
        deps: {
          inline: ["svelte"],
          external: [/\/\.paraglide\/test\//],
        },
      },
    },
  };
});
