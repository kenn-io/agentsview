<script lang="ts">
  import { Button, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  import { getLocale, m } from "../../i18n/index.js";
  import { ArchiveIcon, GlobeIcon, TerminalIcon } from "../../icons.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { settings } from "../../stores/settings.svelte.js";
  import { isRemoteConnection } from "../../api/runtime.js";
  import { ui } from "../../stores/ui.svelte.js";
  import SidebarToggleButton from "../layout/SidebarToggleButton.svelte";

  const canImport = $derived(sync.serverVersion !== null && !sync.readOnly && !sync.archiveOnly);
  const providers = $derived(settings.sessionProviders.filter((provider) => ["claude", "codex"].includes(provider.id) && !settings.disabledAgents.includes(provider.id) && provider.dirs.length > 0));
  const showAgentNote = $derived(canImport && sync.collectionOff === false && settings.loaded && !settings.error && providers.length > 0);
  const agentNames = $derived(new Intl.ListFormat(getLocale(), { type: "conjunction" }).format(providers.map((provider) => provider.display_name)));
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
      <p class="empty-archive-subtitle">{m.empty_archive_subtitle()}</p>
      <div class="empty-archive-actions">
        <div class="empty-archive-row">
          <ArchiveIcon size="16" aria-hidden="true" />
          <div class="empty-archive-copy"><div>{m.empty_archive_import_chatgpt()}</div><p>{m.empty_archive_chatgpt_desc()}</p></div>
          <Button size="sm" surface="outline" ariaLabel={m.empty_archive_import_chatgpt()} onclick={() => ui.openImport("chatgpt")}>{m.empty_archive_choose_file()}</Button>
        </div>
        <div class="empty-archive-row">
          <ArchiveIcon size="16" aria-hidden="true" />
          <div class="empty-archive-copy"><div>{m.empty_archive_import_claude()}</div><p>{m.empty_archive_claude_desc()}</p></div>
          <Button size="sm" surface="outline" ariaLabel={m.empty_archive_import_claude()} onclick={() => ui.openImport("claude-ai")}>{m.empty_archive_choose_file()}</Button>
        </div>
        <div class="empty-archive-row">
          <GlobeIcon size="16" aria-hidden="true" />
          <div class="empty-archive-copy"><div>{m.empty_archive_sync_browser()}</div><p>{m.empty_archive_browser_desc()}</p></div>
          <Button size="sm" surface="outline" ariaLabel={m.empty_archive_sync_browser()} onclick={() => ui.openImport()}>{m.empty_archive_set_up()}</Button>
        </div>
      </div>
      {#if showAgentNote}
        <p class="empty-archive-note"><TerminalIcon size="16" aria-hidden="true" />{m.empty_archive_desc({ agents: agentNames })}</p>
      {/if}
      {#if isRemoteConnection() && !ui.importOpen}
        <p class="empty-archive-remote">{m.import_sync_remote_unavailable()}</p>
      {/if}
    </section>
  {:else}
    <EmptyState title={m.empty_archive_read_only_title()} />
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
    width: min(640px, calc(100% - 48px));
    margin: auto;
    padding: var(--space-6) 0;
    color: var(--text-primary);
  }

  h2 { margin: 0; font-size: var(--font-size-lg); font-weight: 600; }
  .empty-archive-subtitle, .empty-archive-note, .empty-archive-remote {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .empty-archive-subtitle { margin: var(--space-2) 0 var(--space-4); }
  .empty-archive-actions { border: 1px solid var(--border-muted); border-radius: 8px; overflow: hidden; background: var(--bg-surface); }
  .empty-archive-row { display: flex; align-items: center; gap: var(--space-3); padding: var(--space-3); }
  .empty-archive-row + .empty-archive-row { border-top: 1px solid var(--border-muted); }
  .empty-archive-row > :global(svg) { flex: none; color: var(--text-muted); }
  .empty-archive-copy { flex: 1; min-width: 0; font-size: var(--font-size-sm); font-weight: 600; }
  .empty-archive-copy p { margin: var(--space-1) 0 0; color: var(--text-muted); font-weight: 400; }
  .empty-archive-note { display: flex; align-items: flex-start; gap: var(--space-3); margin: var(--space-4) 0 0; }
  .empty-archive-note :global(svg) { flex: none; }
</style>
