<script lang="ts">
  import { Button, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { FolderIcon } from "../../icons.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { settings } from "../../stores/settings.svelte.js";
  import { isRemoteConnection } from "../../api/runtime.js";
  import { ui } from "../../stores/ui.svelte.js";
  import SidebarToggleButton from "../layout/SidebarToggleButton.svelte";

  const showAgentNote = $derived(!sync.readOnly && !sync.archiveOnly && settings.loaded && !settings.error && !settings.disabledAgents.includes("claude") && !settings.disabledAgents.includes("codex"));
</script>

<div class="empty-archive-panel" {@attach overlayScrollbars({ axis: "y" })}>
  {#if !ui.isMobileViewport && !ui.sidebarOpen}
    <div class="empty-archive-toolbar" data-sidebar-focus-region="content">
      <SidebarToggleButton placement="content" />
    </div>
  {/if}
  <EmptyState title={m.empty_archive_title()} description={showAgentNote ? m.empty_archive_desc() : undefined}>
    {#snippet icon()}
      <FolderIcon size="40" strokeWidth="1.6" aria-hidden="true" />
    {/snippet}
    {#if !sync.readOnly && !sync.archiveOnly}
      <div class="empty-archive-actions">
        <Button onclick={() => ui.openImport("chatgpt")}>{m.empty_archive_import_chatgpt()}</Button>
        <Button onclick={() => ui.openImport("claude-ai")}>{m.empty_archive_import_claude()}</Button>
        <Button onclick={() => ui.openImport()}>{m.empty_archive_sync_browser()}</Button>
      </div>
      {#if isRemoteConnection()}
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
