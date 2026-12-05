<script lang="ts">
  import { Button, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { FolderIcon } from "../../icons.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { ui } from "../../stores/ui.svelte.js";
  import SidebarToggleButton from "../layout/SidebarToggleButton.svelte";

  function openImport(provider: "chatgpt" | "claude-ai" | null) {
    ui.importProvider = provider;
    ui.importOpen = true;
  }
</script>

<div class="empty-archive-panel" {@attach overlayScrollbars({ axis: "y" })}>
  {#if !ui.isMobileViewport && !ui.sidebarOpen}
    <div class="empty-archive-toolbar" data-sidebar-focus-region="content">
      <SidebarToggleButton placement="content" />
    </div>
  {/if}
  <EmptyState title={m.empty_archive_title()} description={m.empty_archive_desc()}>
    {#snippet icon()}
      <FolderIcon size="40" strokeWidth="1.6" aria-hidden="true" />
    {/snippet}
    {#if !sync.readOnly && !sync.archiveOnly}
      <div class="empty-archive-actions">
        <Button onclick={() => openImport("chatgpt")}>{m.empty_archive_import_chatgpt()}</Button>
        <Button onclick={() => openImport("claude-ai")}>{m.empty_archive_import_claude()}</Button>
        <Button onclick={() => openImport(null)}>{m.empty_archive_sync_browser()}</Button>
      </div>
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
</style>
