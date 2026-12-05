<script lang="ts">
  import { Button, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  import { getLocale, m } from "../../i18n/index.js";
  import { FolderIcon } from "../../icons.js";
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
  <EmptyState title={canImport ? m.empty_archive_title() : m.empty_archive_read_only_title()} description={showAgentNote ? m.empty_archive_desc({ agents: agentNames }) : undefined}>
    {#snippet icon()}
      <FolderIcon size="40" strokeWidth="1.6" aria-hidden="true" />
    {/snippet}
    {#if canImport}
      <div class="empty-archive-actions">
        <Button onclick={() => ui.openImport("chatgpt")}>{m.empty_archive_import_chatgpt()}</Button>
        <Button onclick={() => ui.openImport("claude-ai")}>{m.empty_archive_import_claude()}</Button>
        <Button onclick={() => ui.openImport()}>{m.empty_archive_sync_browser()}</Button>
      </div>
      {#if isRemoteConnection() && !ui.importOpen}
        <p class="empty-archive-remote">{m.import_sync_remote_unavailable()}</p>
      {/if}
    {/if}
  </EmptyState>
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

  .empty-archive-actions {
    display: flex;
    flex-wrap: wrap;
    justify-content: center;
    gap: var(--space-2);
    margin-top: var(--space-3);
  }

  .empty-archive-remote {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
</style>
