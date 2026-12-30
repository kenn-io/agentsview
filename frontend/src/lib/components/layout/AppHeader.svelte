<script lang="ts">
  import { m } from "../../i18n/index.js";
  import {
    FitStages,
    KbdBadge,
    MEDIA,
    Menu,
    MenuContent,
    MenuItem,
    MenuSeparator,
    MenuTrigger,
    Spinner,
    ThemeToggle,
    TopBar,
    type TopBarTab,
  } from "@kenn-io/kit-ui";
  import { tick } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import {
    FileDownIcon,
    CopyIcon,
    DatabaseBackupIcon,
    DownloadIcon,
    GlobeIcon,
    LinkIcon,
    LockIcon,
    MenuIcon,
    MoonIcon,
    CircleQuestionMarkIcon,
    MonitorIcon,
    MoreHorizontalIcon,
    RefreshCwIcon,
    SearchIcon,
    SettingsIcon,
    SunIcon,
  } from "../../icons.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { router, type Route } from "../../stores/router.svelte.js";
  import { getMarkdownExportUrl } from "../../api/client.js";
  import { exportActiveSession } from "../../utils/session-export.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import { reportTelemetry } from "../../utils/telemetry.js";
  import ProjectTypeahead from "./ProjectTypeahead.svelte";
  import ImportModal from "../import/ImportModal.svelte";
  import { browserSync, browserSyncPlatforms } from "../../stores/browserSync.svelte.js";

  const isMac = navigator.platform.toUpperCase().includes("MAC");
  const modKey = isMac ? "⌘" : "Ctrl";

  const syncingLabel = $derived(
    m.header_actions_import_syncing({
      service: browserSyncPlatforms[browserSync.provider].service,
    }),
  );

  /** True while TopBar has collapsed the nav tabs into its dropdown —
   * side-region snippets read it to drop their labels. */
  let navCollapsed = $state(false);

  /** At phone width the bar keeps one row: menu button, nav dropdown,
   * Search, Sync, and More actions. The logo's Home, Theme, Settings,
   * Keyboard shortcuts, and a running import move into More actions. */
  const phone = new MediaQuery(MEDIA.compact);

  /** The wide search field's FitStages stage. */
  let searchStage = $state(0);

  // Crossing 640px, or the wide field changing stage, replaces or hides
  // header controls. Hand keyboard focus to the control that stands in for
  // the one that had it.
  $effect.pre(() => {
    const narrow = phone.current;
    void searchStage;
    const focused = document.activeElement;
    if (!(focused instanceof HTMLElement)) return;
    let standIn: string;
    if (focused.matches(".search-hint")) standIn = "header .search-hint";
    else if (focused.matches(".header-home, .header-btn, .import-btn")) standIn = ".overflow-btn";
    else if (focused.closest(".kit-menu__content")) standIn = ".kit-menu__content";
    else return;
    void tick().then(() => {
      // CSS hides Home at phone width; the rest leave the DOM.
      if (focused.isConnected && !(narrow && focused.matches(".header-home"))) return;
      document.querySelector<HTMLElement>(standIn)?.focus();
    });
  });

  const moreActionsLabel = $derived(
    phone.current && browserSync.running
      ? m.header_actions_more_actions_status({ status: syncingLabel })
      : m.header_actions_more_actions(),
  );

  const themeLabels = $derived({
    light: m.appearance_light(),
    dark: m.appearance_dark(),
    system: m.appearance_match_device(),
  });

  const frictionNavVisible = $derived(sync.serverVersion?.friction_readable === true);

  const tabs: TopBarTab[] = $derived([
    { id: "sessions", label: m.nav_sessions() },
    { id: "usage", label: m.nav_usage() },
    { id: "activity", label: m.nav_activity() },
    { id: "recall", label: m.nav_recall() },
    { id: "pinned", label: m.nav_pinned() },
    { id: "quality", label: m.nav_quality() },
    ...(frictionNavVisible ? [{ id: "friction", label: m.nav_friction() }] : []),
    { id: "trash", label: m.nav_trash() },
    { id: "recent-edits", label: m.nav_recent_edits() },
    { id: "data", label: m.nav_data() },
  ]);

  // Only a rendered tab can be current: Friction is a route even while its
  // tab is hidden, and then no tab is current.
  const activeTab = $derived(tabs.some((tab) => tab.id === router.route) ? router.route : "");

  async function copyMarkdownLink(visible = false) {
    if (!sessions.activeSessionId) return;
    // A host app sets this only for a daemon running on this computer.
    const hostOrigin = (window as Window & { __EMBED_HOST_LOCAL_ORIGIN__?: unknown })
      .__EMBED_HOST_LOCAL_ORIGIN__;
    const url = new URL(
      visible
        ? getMarkdownExportUrl(sessions.activeSessionId, undefined, ui.hiddenBlocks, true)
        : getMarkdownExportUrl(sessions.activeSessionId),
      typeof hostOrigin === "string" && hostOrigin ? hostOrigin : window.location.origin,
    ).toString();
    const ok = await copyToClipboard(url);
    if (!ok) return;
    reportTelemetry("export_run", { format: "markdown_link" });
  }

  const handleCopyMarkdownExportLink = () => copyMarkdownLink();
  const handleCopyVisibleMarkdownLink = () => copyMarkdownLink(true);

  async function handleCopySourceFilePath() {
    const filePath = sessions.activeSession?.file_path;
    if (!filePath) return;
    const ok = await copyToClipboard(filePath);
    if (!ok) return;
  }

  function openPublish(secret: boolean) {
    const id = sessions.activeSessionId;
    if (!id) return;
    ui.publishSecret = secret;
    ui.setPublishTarget({ kind: "session", id });
    ui.activeModal = "publish";
  }

  function openCommandPalette() {
    ui.activeModal = "commandPalette";
  }

  const hasActiveSession = $derived(sessions.activeSessionId !== null);
  const activeSessionFilePath = $derived(sessions.activeSession?.file_path ?? "");

  // main.ts marks <html> when a host app embeds the page.
  const hosted = document.documentElement.hasAttribute("data-kit-host");
</script>

{#snippet logo(size: number)}
  <svg class="header-logo" width={size} height={size} viewBox="0 0 32 32" aria-hidden="true">
    <rect width="32" height="32" rx="6" fill="var(--accent-blue, #3b82f6)" />
    <rect x="13" y="10" width="6" height="16" rx="2" fill="var(--bg-surface, #fff)" />
    <rect x="11" y="5" width="10" height="7" rx="2" fill="var(--bg-surface, #fff)" />
    <circle cx="18" cy="8.5" r="2" fill="var(--accent-blue, #3b82f6)" />
    <circle cx="18" cy="8.5" r="1" fill="#1d4ed8" />
  </svg>
{/snippet}

{#snippet searchField()}
  <button
    class="search-hint"
    onclick={openCommandPalette}
    title={m.nav_search_sessions_shortcut({ shortcut: `${modKey} K` })}
  >
    <SearchIcon size="12" strokeWidth="2" aria-hidden="true" />
    <span class="search-hint-text">{m.nav_search_sessions()}</span>
    <KbdBadge keys={[modKey, "K"]} joiner="compact" />
  </button>
{/snippet}

{#snippet searchIconOnly()}
  <button
    class="search-hint search-hint--icon"
    onclick={openCommandPalette}
    title={m.nav_search_sessions_shortcut({ shortcut: `${modKey} K` })}
    aria-label={m.nav_search_sessions()}
  >
    <SearchIcon size="12" strokeWidth="2" aria-hidden="true" />
  </button>
{/snippet}

{#snippet searchRegion()}
  <FitStages class="search-fit" stages={[searchField, searchIconOnly]} bind:stage={searchStage} />
{/snippet}

<!-- kit-ui charges the 16px gap before the search field to the collapse
     math, so 284 keeps the tabs collapsing at the same window width as a
     300px field did before that gap was counted. -->
<TopBar
  {tabs}
  active={activeTab}
  compact
  onchange={(id) => router.navigate(id as Route)}
  bind:collapsed={navCollapsed}
  search={phone.current ? undefined : searchRegion}
  searchMinWidth={navCollapsed ? 48 : 284}
  ariaLabel={m.nav_primary()}
>
  {#snippet left()}
    {#if ui.isMobileViewport}
      <button
        class="hamburger"
        onclick={() => {
          if (router.route !== "sessions") {
            router.navigate("sessions");
            ui.sidebarOpen = true;
          } else {
            ui.toggleSidebar();
          }
        }}
        title={m.nav_toggle_sidebar_shortcut()}
        aria-label={m.nav_toggle_sidebar()}
        aria-expanded={ui.sidebarOpen}
        aria-controls="session-sidebar"
        data-sidebar-focus-target="mobile"
      >
        <MenuIcon size="16" strokeWidth="2" aria-hidden="true" />
      </button>
    {/if}
    <!-- A host's tab already names the app. -->
    {#if !hosted}
      <button class="header-home" onclick={() => router.navigate("sessions")} title={m.nav_home()}>
        {@render logo(18)}
        <span class="header-title">AgentsView</span>
      </button>
    {/if}

    <span class="project-picker">
      <ProjectTypeahead
        projects={sessions.projects}
        value={sessions.filters.project}
        onselect={(v) => sessions.setProjectFilter(v)}
      />
    </span>
  {/snippet}

  {#snippet right()}
    {#if phone.current}
      {@render searchIconOnly()}
    {/if}

    {#if !sync.archiveOnly}
      <button
        class="header-btn sync-btn"
        class:syncing={sync.syncing}
        onclick={() => sync.triggerSync()}
        disabled={sync.syncing}
        title={
          sync.readOnly
            ? m.header_actions_refresh_data_shortcut()
            : m.header_actions_sync_sessions_shortcut()
        }
        aria-label={
          sync.readOnly ? m.header_actions_refresh_data() : m.header_actions_sync_sessions()
        }
      >
        <!-- Read-only Refresh means the same as each page's refresh control,
           so it uses the same glyph and size; Sync rescans session sources
           and keeps its own glyph at that size. -->
        {#if sync.syncing}
          <span class="sync-spinner" aria-hidden="true"><Spinner size={14} /></span>
        {:else if sync.readOnly}
          <RefreshCwIcon size="14" aria-hidden="true" />
        {:else}
          <DatabaseBackupIcon size="14" aria-hidden="true" />
        {/if}
        <span class="sync-label" class:collapsed={navCollapsed}>
          {sync.readOnly ? m.header_actions_refresh() : m.header_actions_sync()}
        </span>
      </button>
    {/if}

    <!-- Less frequent actions live in one labeled menu instead of a row of
         look-alike icons. -->
    <Menu align="end">
      <MenuTrigger
        class="header-btn overflow-btn"
        title={moreActionsLabel}
        ariaLabel={moreActionsLabel}
      >
        {#if phone.current && browserSync.running}
          <span class="overflow-progress" aria-hidden="true">
            <span class="sync-spinner"><Spinner size={24} /></span>
            <MoreHorizontalIcon size="14" />
          </span>
        {:else}
          <MoreHorizontalIcon size="16" aria-hidden="true" />
        {/if}
      </MenuTrigger>
      <MenuContent class="header-menu" ariaLabel={m.header_actions_more_actions()}>
        {#if hasActiveSession}
          <MenuItem onselect={exportActiveSession} keyshortcuts="E">
            {#snippet icon()}<FileDownIcon size="14" />{/snippet}
            {#snippet trailing()}<span class="menu-key">E</span>{/snippet}
            <span class="menu-label">
              {m.header_actions_download_html()}
              <span class="menu-hint">{m.header_actions_download_html_hint()}</span>
            </span>
          </MenuItem>
          <MenuItem onselect={handleCopyMarkdownExportLink}>
            {#snippet icon()}<LinkIcon size="14" />{/snippet}
            {m.header_actions_copy_markdown_link()}
          </MenuItem>
          <MenuItem onselect={handleCopyVisibleMarkdownLink}>
            {#snippet icon()}<LinkIcon size="14" />{/snippet}
            {m.header_actions_copy_markdown_link_visible()}
          </MenuItem>
          {#if activeSessionFilePath}
            <MenuItem onselect={handleCopySourceFilePath}>
              {#snippet icon()}<CopyIcon size="14" />{/snippet}
              {m.header_actions_copy_source_path()}
            </MenuItem>
          {/if}
          <MenuSeparator />
          <MenuItem onselect={() => openPublish(false)} keyshortcuts="P">
            {#snippet icon()}<GlobeIcon size="14" />{/snippet}
            {#snippet trailing()}<span class="menu-key">P</span>{/snippet}
            {m.header_actions_publish_public()}
          </MenuItem>
          <MenuItem onselect={() => openPublish(true)}>
            {#snippet icon()}<LockIcon size="14" />{/snippet}
            {m.header_actions_publish_secret()}
          </MenuItem>
          <MenuSeparator />
        {/if}
        <MenuItem onselect={() => ui.openImport()} disabled={sync.readOnly || sync.archiveOnly}>
          {#snippet icon()}<DownloadIcon size="14" />{/snippet}
          {sync.archiveOnly
            ? m.header_actions_import_archive_only()
            : sync.readOnly
              ? m.header_actions_import_unavailable()
              : m.header_actions_import_conversations()}
        </MenuItem>
        {#if phone.current}
          <MenuSeparator />
          <MenuItem onselect={() => router.navigate("sessions")}>
            {#snippet icon()}{@render logo(14)}{/snippet}
            {m.nav_home()}
          </MenuItem>
          <MenuItem onselect={() => ui.cycleTheme()}>
            {#snippet icon()}
              {#if ui.themeMode === "light"}
                <SunIcon size="14" />
              {:else if ui.themeMode === "dark"}
                <MoonIcon size="14" />
              {:else}
                <MonitorIcon size="14" />
              {/if}
            {/snippet}
            <!-- The choice shares the label's row so their baselines line up.
                 All three choices take the same cell, so the widest one sets
                 the menu's width whichever is current. -->
            <span class="menu-choice-row">
              {m.appearance_theme()}
              <span class="menu-hint menu-choices">
                {#each Object.entries(themeLabels) as [mode, label] (mode)}
                  <span class:current={mode === ui.themeMode}>{label}</span>
                {/each}
              </span>
            </span>
          </MenuItem>
          <MenuItem onselect={() => router.navigate("settings")}>
            {#snippet icon()}<SettingsIcon size="14" />{/snippet}
            {m.header_actions_settings()}
          </MenuItem>
          <MenuItem onselect={() => (ui.activeModal = "shortcuts")} keyshortcuts="?">
            {#snippet icon()}<CircleQuestionMarkIcon size="14" />{/snippet}
            {#snippet trailing()}<span class="menu-key">?</span>{/snippet}
            {m.header_actions_keyboard_shortcuts()}
          </MenuItem>
        {/if}
      </MenuContent>
    </Menu>

    <!-- A running browser Sync keeps its progress visible: an Import
         button here, or the spinner on More actions at phone width. -->
    {#if browserSync.running && !phone.current}
      <button
        class="import-btn"
        onclick={() => {
          if (!sync.readOnly && !sync.archiveOnly) ui.openImport();
        }}
        disabled={sync.readOnly || sync.archiveOnly}
        title={
          sync.archiveOnly
            ? m.header_actions_import_archive_only()
            : sync.readOnly
              ? m.header_actions_import_unavailable()
              : browserSync.running
                ? syncingLabel
                : m.header_actions_import_conversations()
        }
        aria-label={browserSync.running ? syncingLabel : m.header_actions_import_conversations()}
      >
        {#if browserSync.running}
          <span class="sync-spinner" aria-hidden="true"><Spinner size={12} /></span>
        {:else}
          <DownloadIcon size="12" strokeWidth="2" aria-hidden="true" />
        {/if}
        <span class="import-label" class:collapsed={navCollapsed}>{m.header_actions_import()}</span>
      </button>
    {/if}

    {#if !phone.current}
      <span class="header-divider"></span>

      <ThemeToggle
        class="header-btn theme-btn"
        lightLabel={m.appearance_light()}
        darkLabel={m.appearance_dark()}
        systemLabel={m.appearance_match_device()}
        cycleLabel={m.header_actions_change_theme({ mode: "{mode}" })}
      />

      <button
        class="header-btn"
        class:active={router.route === "settings"}
        onclick={() => router.navigate("settings")}
        title={m.header_actions_settings()}
        aria-label={m.header_actions_settings()}
      >
        <SettingsIcon size="16" aria-hidden="true" />
      </button>

      <button
        class="header-btn help-btn"
        onclick={() => (ui.activeModal = "shortcuts")}
        title={m.header_actions_keyboard_shortcuts_shortcut()}
        aria-label={m.header_actions_keyboard_shortcuts()}
      >
        <CircleQuestionMarkIcon size="16" aria-hidden="true" />
      </button>
    {/if}
  {/snippet}
</TopBar>

<ImportModal
  bind:open={ui.importOpen}
  bind:initialProvider={ui.importProvider}
  onclose={() => (ui.importOpen = false)}
  onimported={() => {
    sessions.invalidateFilterCaches();
    sessions.load();
  }}
/>

<style>
  .header-home {
    display: flex;
    align-items: center;
    gap: 6px;
    cursor: pointer;
    border-radius: var(--radius-sm);
    padding: 2px 6px 2px 2px;
    transition: background 0.1s;
  }

  .header-home:hover {
    background: var(--bg-surface-hover);
  }

  .header-logo {
    flex-shrink: 0;
  }

  .header-title {
    font-size: 12px;
    font-weight: 650;
    color: var(--text-primary);
    white-space: nowrap;
    letter-spacing: -0.01em;
  }

  /* The closed trigger keeps a fixed width so the bar never reflows (and
     the tabs never collapse) when the picker opens. With ten tabs on a
     server that can sync, 128px leaves the 1440px bar about 12px of slack
     before its tabs collapse. */
  .project-picker {
    position: relative;
    display: flex;
    align-items: center;
    width: 128px;
    height: 26px;
    min-width: 0;
    --typeahead-min-width: 0px;
  }

  /* The box is as wide as the trigger. Closed, that is the picker's own
     width. Open, kit-ui marks the trigger as holding, and it grows over the
     neighbouring tabs to its widest list row, which its hidden sizers
     measure, up to 340px. kit-ui anchors the list to this box, so field and
     list share a left edge and a width. The width must not depend on a
     :has() match for the filter field: in the macOS app that match can
     outlive the field and leave the closed picker over the tabs. */
  .project-picker :global(.kit-typeahead) {
    position: absolute;
    top: 0;
    left: 0;
    width: max-content;
    min-width: 128px;
    max-width: min(340px, calc(100vw - 16px));
  }

  .project-picker :global(.kit-typeahead__trigger:not(.kit-typeahead__trigger--holding)) {
    width: 128px;
  }

  /* The collapsed navigation and the search field are positioned and come
     later, so without a z-index they paint over the open field and take its
     clicks. */
  .project-picker :global(.kit-typeahead__input) {
    z-index: var(--z-popover);
  }

  /* Fixed-height rows, and a list height rounded down to a whole number
     of them, so the last visible project is never cut in half. The
     panel's own cap is 50vh of the viewport; 6px covers its padding and
     border. The list sits inside the interface zoom while vh does not, so
     the cap converts to the list's own pixels first. */
  .project-picker {
    --project-row: 27px;
  }

  /* The row sizers take the rows' type, so the open field fits them. */
  .project-picker :global(.kit-typeahead__option),
  .project-picker :global(.kit-typeahead__sizer--row) {
    font-size: 12.5px;
  }

  .project-picker :global(.kit-typeahead__option) {
    height: var(--project-row);
  }

  .project-picker :global(.kit-typeahead__body) {
    max-height: round(
      down,
      calc((50vh - 6px) * var(--agentsview-zoom-compensation, 1)),
      var(--project-row)
    );
  }

  /* FitStages' sizing contract: the host is sized by the flexible search
   * region, never by its own content. */
  :global(.search-fit) {
    width: 100%;
    display: flex;
    justify-content: center;
  }

  .search-hint {
    height: 26px;
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 6px;
    padding: 0 10px;
    min-width: 220px;
    width: 100%;
    max-width: 340px;
    background: var(--bg-inset);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
    color: var(--text-muted);
    font-size: 11px;
    cursor: pointer;
    white-space: nowrap;
    transition:
      border-color 0.15s,
      box-shadow 0.15s;
  }

  .search-hint--icon {
    min-width: 0;
    width: auto;
    padding: 0 8px;
  }

  .search-hint:hover {
    border-color: var(--border-default);
    box-shadow: var(--shadow-sm);
  }

  .search-hint-text {
    color: var(--text-muted);
  }

  /* Match parent's border-radius on outer edges */

  /* ── Header icon buttons ── */
  .header-btn {
    width: 28px;
    height: 28px;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
    font-size: 14px;
    font-weight: 600;
    transition:
      background 0.12s,
      color 0.12s;
    flex-shrink: 0;
  }

  .header-btn + .header-btn,
  :global(.theme-btn) + .header-btn {
    margin-left: 2px;
  }

  /* kit-ui ThemeToggle renders its own button, so scoped .header-btn rules
     cannot reach it. These match it to its icon neighbours. */
  :global(:root .kit-icon-button.theme-btn) {
    border-radius: var(--radius-sm);
    box-shadow: none;
    color: var(--text-secondary);
  }

  :global(:root .kit-icon-button.theme-btn.header-btn:hover) {
    color: var(--text-secondary);
  }

  :global(.theme-btn svg) {
    width: 16px;
    height: 16px;
  }

  /* kit-ui MenuTrigger renders the overflow button, so scoped
     .header-btn rules cannot reach it. The :root prefix outranks kit-ui's
     scoped trigger fill, so the button is a ghost at rest like its icon
     neighbours instead of a gray, pressed-looking well. */
  :global(:root .kit-menu__trigger.overflow-btn) {
    border-color: transparent;
    background: transparent;
    box-shadow: none;
    width: 28px;
    height: 28px;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
    flex-shrink: 0;
  }

  :global(:root .kit-menu__trigger.overflow-btn:hover),
  :global(:root .kit-menu__trigger.overflow-btn[aria-expanded="true"]) {
    border-color: transparent;
    background-color: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  /* At a large interface zoom the menu keeps its viewport-width cap, so
     labels wrap instead of running off its right edge. */
  :global(:root .header-menu .kit-menu__item) {
    white-space: normal;
    text-align: left;
  }

  :global(:root .header-menu .kit-menu__trailing) {
    flex-shrink: 0;
    margin-left: auto;
  }

  .menu-label {
    display: flex;
    flex-direction: column;
  }

  .menu-hint {
    font-size: var(--font-size-xs);
    color: var(--text-muted);
  }

  .menu-choice-row {
    display: flex;
    flex: 1;
    align-items: baseline;
    justify-content: space-between;
    gap: var(--space-7);
  }

  .menu-choices {
    display: inline-grid;
    justify-items: end;
  }

  .menu-choices > span {
    grid-area: 1 / 1;
  }

  .menu-choices > span:not(.current) {
    visibility: hidden;
  }

  .menu-key {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--text-muted);
    border: 1px solid var(--border-muted);
    border-radius: 3px;
    padding: 0 4px;
  }

  .header-btn:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  .header-btn:disabled {
    opacity: var(--opacity-disabled);
    cursor: default;
  }

  .header-btn.active {
    background: var(--selected-bg);
    box-shadow: var(--selected-edge);
    color: var(--text-primary);
  }

  .header-btn.syncing {
    color: var(--text-secondary);
  }

  .sync-spinner {
    display: flex;
    align-items: center;
  }

  /* The spinner rings the dots, so the button still reads as a menu. */
  .overflow-progress {
    display: grid;
    place-items: center;
  }

  .overflow-progress > :global(*) {
    grid-area: 1 / 1;
  }

  .sync-btn {
    width: auto;
    min-width: 56px;
    gap: var(--space-2);
    padding: 0 9px;
    font-size: 11px;
    font-weight: 500;
  }

  /* Labels drop while the nav tabs are collapsed, keeping the side
     regions lean at tight widths (TopBar's side regions never shrink). */
  .sync-label.collapsed,
  .import-label.collapsed {
    display: none;
  }

  /* ── Import button (icon + label) ── */
  .import-btn {
    height: 26px;
    display: flex;
    align-items: center;
    gap: var(--space-2);
    padding: 0 10px;
    border-radius: var(--radius-sm);
    font-size: 11px;
    font-weight: 500;
    color: var(--text-muted);
    white-space: nowrap;
    transition:
      background 0.12s,
      color 0.12s;
  }

  .import-btn:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  .import-btn:disabled {
    opacity: var(--opacity-disabled);
    cursor: default;
  }

  .header-divider {
    width: 1px;
    height: 14px;
    background: var(--border-default);
    margin: 0 6px;
    flex-shrink: 0;
  }

  .hamburger {
    display: flex;
    width: 28px;
    height: 28px;
    align-items: center;
    justify-content: center;
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    transition:
      background 0.12s,
      color 0.12s;
  }

  .hamburger:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  /* ── Responsive ──
   * Nav tabs and the search field degrade by measurement (TopBar +
   * FitStages); only the app-owned side-region content still uses the
   * shared layout breakpoints. */

  /* 760px: hide the project picker */
  @media (max-width: 760px) {
    .project-picker {
      display: none;
    }
  }

  /* Touch targets for coarse pointers */
  @media (pointer: coarse) {
    .header-btn,
    :global(.theme-btn),
    .search-hint--icon,
    .hamburger,
    .import-btn {
      min-width: min(44px, calc(44px * var(--agentsview-zoom-compensation, 1)));
      min-height: 44px;
    }

    /* kit-ui MenuTrigger sizes itself from --kit-control-height. */
    :global(.overflow-btn),
    :global(.view-trigger) {
      --kit-control-height: 44px;
      min-width: min(44px, calc(44px * var(--agentsview-zoom-compensation, 1)));
      height: 44px;
    }

    /* The open or pressed fill stays inside the bar, rounded like other
       controls, while the tap target keeps 44px. */
    :global(:root .kit-menu__trigger.overflow-btn) {
      border-width: 6px;
      border-radius: calc(var(--radius-sm) + 6px);
      background-clip: padding-box;
    }
  }

  /* A phone has no keyboard to press the shortcut, and the key chip would
     squeeze labels to one word per line. */
  @media (max-width: 640px) {
    .menu-key {
      display: none;
    }
  }

  /* 640px: one phone row. The menu button and the page menu sit on the
   * left, then 40px action squares on the right. It follows the touch rules
   * so its sizes win. */
  @media (max-width: 640px) {
    /* :root outranks kit-ui's scoped padding and gaps. */
    :global(:root header.kit-top-bar) {
      gap: 0;
      padding: 0 4px;
    }

    :global(:root .kit-top-bar__right) {
      gap: 0;
    }

    .header-home {
      display: none;
    }

    .hamburger {
      width: min(44px, calc(44px * var(--agentsview-zoom-compensation, 1)));
      min-width: 0;
      height: 44px;
    }

    .search-hint--icon,
    .header-btn,
    :global(:root .kit-menu__trigger.overflow-btn) {
      width: min(40px, calc(40px * var(--agentsview-zoom-compensation, 1)));
      min-width: 0;
      height: 40px;
      min-height: 0;
      padding: 0;
    }

    .header-btn,
    .header-btn + .header-btn {
      margin-left: 0;
    }

    /* A ghost button like the icons beside it. */
    .search-hint--icon {
      border-color: transparent;
      background: transparent;
      color: var(--text-secondary);
    }
  }
</style>
