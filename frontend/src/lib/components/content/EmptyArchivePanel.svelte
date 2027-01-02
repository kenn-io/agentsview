<script lang="ts" module>
  // Commands and URLs here must exist in the CLI and on agentsview.io.
  export const AGENT_SETUP_PROMPT =
    "Help me set up AgentsView on the computer running it. Read https://agentsview.io/llms.txt, " +
    "make sure AgentsView finds the session folders of every coding agent I use, " +
    "then run `agentsview agent setup` so Claude Code and Codex can search my past sessions.";
</script>

<script lang="ts">
  import { Button, Disclosure, EmptyState, StatusDot, overlayScrollbars } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { ArchiveIcon, CheckIcon, CopyIcon, GlobeIcon } from "../../icons.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import { router } from "../../stores/router.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { settings } from "../../stores/settings.svelte.js";
  import { isLoopbackHostname, isRemoteConnection } from "../../api/runtime.js";
  import { ui } from "../../stores/ui.svelte.js";
  import SidebarToggleButton from "../layout/SidebarToggleButton.svelte";
  import InlineCode from "../shared/InlineCode.svelte";

  const canImport = $derived(sync.serverVersion !== null && !sync.readOnly && !sync.archiveOnly);
  const enabledProviders = $derived(
    settings.sessionProviders.filter((provider) => !settings.disabledAgents.includes(provider.id)),
  );
  // Servers older than API version 54 send no found_dirs, or no providers at
  // all, so they cannot say whether a folder exists. With every provider
  // turned off there is nothing to detect.
  const showDetection = $derived(
    canImport &&
      sync.collectionOff === false &&
      settings.loaded &&
      !settings.error &&
      enabledProviders.length > 0 &&
      settings.sessionProviders.every((provider) => Array.isArray(provider.found_dirs)),
  );
  const detected = $derived(enabledProviders.filter((provider) => provider.found_dirs.length > 0));
  const checkedFolders = $derived(enabledProviders.filter((provider) => provider.dirs.length > 0));
  // Same-origin non-loopback pages (LAN IP or reverse proxy) have no saved
  // remote URL, so check the page hostname as well as Remote settings. A host
  // app serving its own local server from a private origin sets
  // __KIT_UI_HOST_LOCAL_APP__, and a saved Remote URL still wins.
  const isRemoteServer = $derived(
    isRemoteConnection() ||
      typeof window === "undefined" ||
      !(
        isLoopbackHostname(window.location.hostname) ||
        (globalThis as { __KIT_UI_HOST_LOCAL_APP__?: unknown }).__KIT_UI_HOST_LOCAL_APP__ === true
      ),
  );
  // The prompt is omitted when the page is known to be talking to a remote
  // server (saved Remote URL or non-loopback origin).
  const showPrompt = $derived(!isRemoteServer);
  // Odd segments were inside backticks and render as inline code.
  const promptSegments = AGENT_SETUP_PROMPT.split("`");

  let copyState = $state<"idle" | "copied" | "failed">("idle");
  let copyTimer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  $effect(() => () => {
    disposed = true;
    clearTimeout(copyTimer);
  });

  async function copyPrompt(): Promise<void> {
    const ok = await copyToClipboard(AGENT_SETUP_PROMPT);
    if (disposed) return;
    clearTimeout(copyTimer);
    copyState = ok ? "copied" : "failed";
    if (ok) copyTimer = setTimeout(() => (copyState = "idle"), 1500);
  }

  function syncNow(): void {
    sync.triggerSync(() => void settings.refreshSessionProviders());
  }
</script>

<div class="empty-archive-panel" {@attach overlayScrollbars({ axis: "y" })}>
  {#if !ui.isMobileViewport && !ui.sidebarOpen}
    <div class="empty-archive-toolbar" data-sidebar-focus-region="content">
      <SidebarToggleButton placement="content" />
    </div>
  {/if}
  {#if canImport}
    <section class="empty-archive-content" aria-labelledby="empty-archive-title">
      <h2 id="empty-archive-title">{m.empty_archive_title()}</h2>
      <p class="empty-archive-lead">{m.empty_archive_lead()}</p>

      {#if showDetection}
        <section class="empty-archive-sheet" aria-labelledby="empty-archive-detected">
          <div class="empty-archive-sheet-head">
            <h3 id="empty-archive-detected">
              {isRemoteServer
                ? m.empty_archive_detected_remote_title()
                : m.empty_archive_detected_title()}
            </h3>
            {#if detected.length === 0}
              <span class="empty-archive-status">
                <StatusDot status="stale" label="" />{m.empty_archive_none_found()}
              </span>
            {/if}
          </div>
          <div class="empty-archive-sheet-body">
            {#if detected.length > 0}
              <ul class="empty-archive-detected">
                {#each detected as provider (provider.id)}
                  <li>
                    <StatusDot status="working" label="" />
                    <span class="empty-archive-agent">{provider.display_name}</span>
                    <code>{provider.found_dirs.join(", ")}</code>
                  </li>
                {/each}
              </ul>
            {:else}
              <p class="empty-archive-muted">{m.empty_archive_none_found_desc()}</p>
            {/if}
            <div class="empty-archive-buttons">
              <Button
                size="sm"
                surface="solid"
                tone="info"
                label={m.empty_archive_choose_folders()}
                onclick={() => router.navigate("settings", { panel: "agent-directories" })}
              />
              <Button
                size="sm"
                busy={sync.syncing}
                label={m.empty_archive_sync_now()}
                onclick={syncNow}
              />
            </div>
            {#if checkedFolders.length > 0}
              <Disclosure
                variant="plain"
                title={m.empty_archive_checked_folders()}
                class="empty-archive-checked"
              >
                <ul class="empty-archive-folders">
                  {#each checkedFolders as provider (provider.id)}
                    {#each provider.dirs as dir (dir)}
                      <li>{provider.display_name}: <code>{dir}</code></li>
                    {/each}
                  {/each}
                </ul>
              </Disclosure>
            {/if}
          </div>
        </section>
      {/if}

      <h3 class="empty-archive-section-title">{m.empty_archive_import_title()}</h3>
      <div class="empty-archive-actions">
        <div class="empty-archive-row">
          <ArchiveIcon size="16" aria-hidden="true" />
          <div class="empty-archive-copy">
            <div>{m.empty_archive_import_chatgpt()}</div>
            <p>{m.empty_archive_chatgpt_desc()}</p>
          </div>
          <Button
            size="sm"
            surface="outline"
            ariaLabel={m.empty_archive_import_chatgpt()}
            onclick={() => ui.openImport("chatgpt")}
          >
            {m.empty_archive_choose_file()}
          </Button>
        </div>
        <div class="empty-archive-row">
          <ArchiveIcon size="16" aria-hidden="true" />
          <div class="empty-archive-copy">
            <div>{m.empty_archive_import_claude()}</div>
            <p>{m.empty_archive_claude_desc()}</p>
          </div>
          <Button
            size="sm"
            surface="outline"
            ariaLabel={m.empty_archive_import_claude()}
            onclick={() => ui.openImport("claude-ai")}
          >
            {m.empty_archive_choose_file()}
          </Button>
        </div>
        <div class="empty-archive-row">
          <GlobeIcon size="16" aria-hidden="true" />
          <div class="empty-archive-copy">
            <div>{m.empty_archive_sync_browser()}</div>
            <p>{m.empty_archive_browser_desc()}</p>
          </div>
          <Button
            size="sm"
            surface="outline"
            ariaLabel={m.empty_archive_sync_browser()}
            onclick={() => ui.openImport()}
          >
            {m.empty_archive_set_up()}
          </Button>
        </div>
      </div>
      {#if isRemoteConnection() && !ui.importOpen}
        <p class="empty-archive-muted empty-archive-remote">{m.import_sync_remote_unavailable()}</p>
      {/if}

      {#if showPrompt}
        <section
          class="empty-archive-sheet empty-archive-prompt"
          aria-labelledby="empty-archive-prompt-title"
        >
          <div class="empty-archive-sheet-head">
            <h3 id="empty-archive-prompt-title">{m.empty_archive_agent_prompt_title()}</h3>
          </div>
          <div class="empty-archive-sheet-body">
            <p class="empty-archive-muted">{m.empty_archive_agent_prompt_desc()}</p>
            <p class="empty-archive-prompt-text" lang="en">
              {#each promptSegments as segment, i (i)}
                {#if i % 2 === 1}<InlineCode>{segment}</InlineCode>{:else}{segment}{/if}
              {/each}
            </p>
            <div class="empty-archive-prompt-actions">
              <Button
                size="sm"
                label={
                  copyState === "copied"
                    ? m.empty_archive_prompt_copied()
                    : m.empty_archive_copy_prompt()
                }
                onclick={copyPrompt}
              >
                {#if copyState === "copied"}
                  <CheckIcon size="14" aria-hidden="true" />
                {:else}
                  <CopyIcon size="14" aria-hidden="true" />
                {/if}
              </Button>
              <p
                class="empty-archive-copy-status"
                class:kit-sr-only={copyState !== "failed"}
                role="status"
              >
                {#if copyState === "copied"}
                  {m.empty_archive_prompt_copied_status()}
                {:else if copyState === "failed"}
                  {m.empty_archive_copy_failed()}
                {/if}
              </p>
            </div>
          </div>
        </section>
      {/if}

      <p class="empty-archive-docs">
        <span>{m.empty_archive_docs()}</span>
        <a href="https://agentsview.io/docs/quickstart/" target="_blank" rel="noreferrer">
          {m.empty_archive_docs_quickstart()}
        </a>
        <a
          href="https://agentsview.io/docs/configuration/#session-discovery"
          target="_blank"
          rel="noreferrer"
        >
          {m.empty_archive_docs_discovery()}
        </a>
        <a
          href="https://agentsview.io/docs/mcp/#choose-an-installation-route"
          target="_blank"
          rel="noreferrer"
        >
          {m.empty_archive_docs_agent_setup()}
        </a>
      </p>
    </section>
  {:else}
    <EmptyState title={m.empty_archive_title()} />
  {/if}
</div>

<style>
  .empty-archive-panel {
    display: flex;
    flex-direction: column;
    height: 100%;
    overflow-y: auto;
  }

  .empty-archive-toolbar {
    display: flex;
    align-items: center;
    padding: 8px 16px;
    flex-shrink: 0;
  }

  .empty-archive-content {
    width: min(640px, calc(100% - 32px));
    margin: auto;
    padding: var(--space-6) 0;
    color: var(--text-primary);
    container: empty-archive / inline-size;
  }

  h2 {
    margin: 0;
    font-size: var(--font-size-lg);
    font-weight: 600;
  }
  h3 {
    margin: 0;
    font-size: var(--font-size-sm);
    font-weight: 600;
  }
  .empty-archive-lead,
  .empty-archive-muted {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .empty-archive-lead {
    margin: var(--space-2) 0 var(--space-4);
  }
  .empty-archive-muted {
    margin: 0;
  }
  .empty-archive-remote {
    margin-top: var(--space-2);
  }

  .empty-archive-sheet,
  .empty-archive-actions {
    border: 1px solid var(--border-muted);
    border-radius: 8px;
    overflow: hidden;
    background: var(--bg-surface);
  }
  .empty-archive-sheet-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    padding: var(--space-2) var(--space-3);
    border-bottom: 1px solid var(--border-muted);
  }
  .empty-archive-status {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .empty-archive-sheet-body {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    padding: var(--space-3);
  }
  .empty-archive-detected {
    display: grid;
    gap: var(--space-2);
    margin: 0;
    padding: 0;
    list-style: none;
    font-size: var(--font-size-sm);
  }
  .empty-archive-detected li {
    display: grid;
    grid-template-columns: auto minmax(8rem, max-content) minmax(0, 1fr);
    align-items: baseline;
    gap: var(--space-2);
  }
  /* Centers the dot on the agent name's first line when the path wraps. */
  .empty-archive-detected li > :global(.kit-status-dot) {
    align-self: start;
    margin-top: calc((1lh - 6px) / 2);
  }
  .empty-archive-agent {
    font-weight: 600;
  }
  .empty-archive-detected code,
  .empty-archive-folders code {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  .empty-archive-buttons {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }
  .empty-archive-folders {
    display: grid;
    gap: var(--space-1);
    max-height: 240px;
    overflow-y: auto;
    margin: var(--space-2) 0 0;
    padding: 0;
    list-style: none;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .empty-archive-sheet :global(.empty-archive-checked) {
    font-size: var(--font-size-sm);
  }

  .empty-archive-section-title {
    margin: var(--space-5) 0 var(--space-2);
  }
  .empty-archive-row {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    padding: var(--space-3);
  }
  .empty-archive-row + .empty-archive-row {
    border-top: 1px solid var(--border-muted);
  }
  .empty-archive-row > :global(svg) {
    flex: none;
    color: var(--text-muted);
  }
  .empty-archive-copy {
    flex: 1;
    min-width: 0;
    font-size: var(--font-size-sm);
    font-weight: 600;
  }
  .empty-archive-copy p {
    margin: var(--space-1) 0 0;
    color: var(--text-muted);
    font-weight: 400;
  }

  .empty-archive-sheet + .empty-archive-section-title {
    margin-top: var(--space-5);
  }
  .empty-archive-prompt {
    margin-top: var(--space-5);
  }
  .empty-archive-prompt-text {
    margin: 0;
    font-size: var(--font-size-sm);
    line-height: 1.5;
    overflow-wrap: anywhere;
  }
  .empty-archive-prompt-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2) var(--space-3);
  }
  .empty-archive-copy-status {
    margin: 0;
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }

  .empty-archive-docs {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-1) var(--space-3);
    margin: var(--space-3) 0 0;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .empty-archive-docs a {
    color: var(--accent-blue, var(--text-primary));
  }

  @container empty-archive (max-width: 560px) {
    .empty-archive-detected {
      gap: var(--space-3);
    }
    .empty-archive-detected li {
      grid-template-columns: auto minmax(0, 1fr);
      row-gap: var(--space-1);
    }
    .empty-archive-detected code {
      grid-column: 2;
    }
    .empty-archive-row {
      flex-wrap: wrap;
    }
  }
</style>
