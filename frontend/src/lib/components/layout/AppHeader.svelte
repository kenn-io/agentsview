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
    MoreHorizontalIcon,
    RefreshCwIcon,
    SearchIcon,
    SettingsIcon,
    SunIcon,
  } from "../../icons.js";
  import {
    ui,
  } from "../../stores/ui.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { router, type Route } from "../../stores/router.svelte.js";
  import {
    downloadExport,
    getMarkdownExportUrl,
  } from "../../api/client.js";
  import { copyToClipboard } from "../../utils/clipboard.js";
  import { reportTelemetry } from "../../utils/telemetry.js";
  import ProjectTypeahead from "./ProjectTypeahead.svelte";
  import ImportModal from "../import/ImportModal.svelte";
  import { browserSync, browserSyncPlatforms } from "../../stores/browserSync.svelte.js";

  const isMac = navigator.platform.toUpperCase().includes("MAC");
  const modKey = isMac ? "⌘" : "Ctrl";

  const syncingLabel = $derived(
    m.header_actions_import_syncing({ service: browserSyncPlatforms[browserSync.provider].service }),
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
  const activeTab = $derived(
    tabs.some((tab) => tab.id === router.route) ? router.route : "",
  );

  async function handleExport() {
    if (sessions.activeSessionId) {
      try {
        await downloadExport(sessions.activeSessionId);
      } catch (e) {
        console.error("Export failed:", e);
      }
    }
  }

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

  const hasActiveSession = $derived(
    sessions.activeSessionId !== null,
  );
  const activeSessionFilePath = $derived(
    sessions.activeSession?.file_path ?? "",
  );

  // main.ts marks <html> when a host app embeds the page.
  const hosted = document.documentElement.hasAttribute("data-kit-host");

  // Where the screen is short once zoom is counted, as at 200% zoom on a
  // phone, the menu tightens its rows and note so every action fits on the
  // screen with the note readable.
  const MENU_ROOMY_SCREEN_HEIGHT = 560;

  // The kit scrolls a focused item only to the menu's edge, which is under
  // the compact menu's fade. After focus moves, scroll it clear of any fade
  // that is showing.
  function keepFocusClearOfFade(probe: HTMLElement) {
    const menu = probe.closest<HTMLElement>(".kit-menu__content");
    if (!menu) return;
    // A pointer also focuses items, on movement or on a press; scrolling then
    // would move an item out from under it before it is clicked.
    let byKeyboard = false;
    const markKeyboard = () => (byKeyboard = true);
    const markPointer = () => (byKeyboard = false);
    function clear(event: FocusEvent) {
      const item = event.target;
      if (!byKeyboard || !menu || !(item instanceof HTMLElement) || !menu.classList.contains("more-menu--compact")) return;
      queueMicrotask(() => {
        const fade = Number.parseFloat(getComputedStyle(menu).getPropertyValue("--kit-scroll-fade-size")) || 0;
        const zoom = menu.currentCSSZoom ?? 1;
        const view = menu.getBoundingClientRect();
        const box = item.getBoundingClientRect();
        // The kit's fade attributes lag a frame behind scrolling, so read the
        // scroll position itself.
        const moreBelow = menu.scrollHeight - menu.clientHeight - menu.scrollTop > 1;
        const moreAbove = menu.scrollTop > 1;
        if (moreBelow && box.bottom > view.bottom - fade) {
          menu.scrollTop += (box.bottom - (view.bottom - fade)) / zoom;
        } else if (moreAbove && box.top < view.top + fade) {
          menu.scrollTop -= (view.top + fade - box.top) / zoom;
        }
      });
    }
    menu.addEventListener("keydown", markKeyboard, true);
    menu.addEventListener("pointermove", markPointer, true);
    menu.addEventListener("pointerdown", markPointer, true);
    menu.addEventListener("focusin", clear);
    return () => {
      menu.removeEventListener("keydown", markKeyboard, true);
      menu.removeEventListener("pointermove", markPointer, true);
      menu.removeEventListener("pointerdown", markPointer, true);
      menu.removeEventListener("focusin", clear);
    };
  }
  let windowHeight = $state(0);

  function menuIsCompact(height: number): boolean {
    const compensation =
      Number.parseFloat(
        getComputedStyle(document.documentElement).getPropertyValue("--agentsview-zoom-compensation"),
      ) || 1;
    return height * compensation < MENU_ROOMY_SCREEN_HEIGHT;
  }
</script>

<svelte:window bind:innerHeight={windowHeight} />

{#snippet logo(size: number)}
  <svg class="header-logo" width={size} height={size} viewBox="0 0 32 32" aria-hidden="true">
    <rect width="32" height="32" rx="6" fill="var(--accent-blue, #3b82f6)"/>
    <rect x="13" y="10" width="6" height="16" rx="2" fill="var(--bg-surface, #fff)"/>
    <rect x="11" y="5" width="10" height="7" rx="2" fill="var(--bg-surface, #fff)"/>
    <circle cx="18" cy="8.5" r="2" fill="var(--accent-blue, #3b82f6)"/>
    <circle cx="18" cy="8.5" r="1" fill="#1d4ed8"/>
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
  <FitStages
    class="search-fit"
    stages={[searchField, searchIconOnly]}
    bind:stage={searchStage}
  />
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
      <button
        class="header-home"
        onclick={() => router.navigate("sessions")}
        title={m.nav_home()}
      >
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
      title={sync.readOnly ? m.header_actions_refresh_data_shortcut() : m.header_actions_sync_sessions_shortcut()}
      aria-label={sync.readOnly ? m.header_actions_refresh_data() : m.header_actions_sync_sessions()}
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
      <span class="sync-label" class:collapsed={navCollapsed}>{sync.readOnly ? m.header_actions_refresh() : m.header_actions_sync()}</span>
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
      <MenuContent
        ariaLabel={m.header_actions_more_actions()}
        class={menuIsCompact(windowHeight) ? "more-menu--compact" : ""}
      >
        <span hidden {@attach keepFocusClearOfFade}></span>
        {#if hasActiveSession}
          <MenuItem onselect={handleExport} keyshortcuts="E">
            {#snippet icon()}<FileDownIcon size="14" />{/snippet}
            {#snippet trailing()}<span class="menu-key">E</span>{/snippet}
            {m.header_actions_download_html()}
          </MenuItem>
          <MenuItem onselect={handleCopyMarkdownExportLink}>
            {#snippet icon()}<LinkIcon size="14" />{/snippet}
            {m.header_actions_copy_markdown_link()}
          </MenuItem>
          <MenuItem class="menu-item--note" onselect={handleCopyVisibleMarkdownLink}>
            {#snippet icon()}<LinkIcon size="14" />{/snippet}
            <span class="menu-item-text">
              {m.header_actions_copy_markdown_link_visible()}
              <span class="menu-item-note">{m.header_actions_copy_as_markdown_help()}</span>
            </span>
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
        <MenuItem
          onselect={() => ui.openImport()}
          disabled={sync.readOnly || sync.archiveOnly}
        >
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
          <MenuItem onselect={() => ui.toggleTheme()}>
            {#snippet icon()}
              {#if ui.theme === "light"}<MoonIcon size="14" />{:else}<SunIcon size="14" />{/if}
            {/snippet}
            {m.header_actions_toggle_theme()}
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
        title={sync.archiveOnly
          ? m.header_actions_import_archive_only()
          : sync.readOnly
          ? m.header_actions_import_unavailable()
          : browserSync.running
          ? syncingLabel
          : m.header_actions_import_conversations()}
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

      <button
        class="header-btn"
        onclick={() => ui.toggleTheme()}
        title={m.header_actions_toggle_theme()}
        aria-label={m.header_actions_toggle_theme()}
      >
        {#if ui.theme === "light"}
          <MoonIcon size="16" aria-hidden="true" />
        {:else}
          <SunIcon size="16" aria-hidden="true" />
        {/if}
      </button>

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
  onclose={() => ui.importOpen = false}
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

  .project-picker :global(.kit-typeahead) {
    width: 100%;
  }

  /* Open, the filter field lifts out of the flow over the neighbouring
     tabs and grows to its widest list row, which kit-ui's hidden sizers
     in the trigger measure, up to 340px. kit-ui anchors the list to this
     box, so field and list share a left edge and a width. */
  .project-picker:has(:global(.kit-typeahead__input)) :global(.kit-typeahead) {
    position: absolute;
    top: 0;
    left: 0;
    /* The collapsed navigation and the search field are positioned and
       come later, so without a z-index they paint over the open field and
       take its clicks. The popover layer keeps the fixed list above the
       sidebar inside this box's stacking context. */
    z-index: var(--z-popover);
    width: max-content;
    min-width: 128px;
    max-width: min(340px, calc(100vw - 16px));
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
    transition: border-color 0.15s, box-shadow 0.15s;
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
    transition: background 0.12s, color 0.12s;
    flex-shrink: 0;
  }

  .header-btn + .header-btn {
    margin-left: 2px;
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

  /* A note under a menu label stays inside the item, so touch and keyboard
     users read it too. */
  /* The icon sits on the title line, not centred on the title and note. */
  :global(.kit-menu__item.menu-item--note) {
    align-items: flex-start;
  }

  :global(.kit-menu__item.menu-item--note .kit-menu__icon) {
    margin-top: 2px;
    margin-top: calc((1lh - var(--menu-icon-width, 16px)) / 2);
  }

  .menu-item-text {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
    white-space: normal;
  }

  .menu-item-note {
    max-width: 24em;
    color: var(--text-muted);
    font-size: 11px;
    line-height: 1.35;
    white-space: normal;
  }

  /* Under a short screen the menu rows and the note tighten so nothing
     falls below the menu's edge. */
  /* Under zoom the kit's overlay scrollbar track doubles the menu's scroll
     range, leaving empty space past the last item. The menu uses the
     browser's thin scrollbar instead, which also stays visible as a cue
     that more items lie below. */
  :global(.more-menu--compact) {
    scrollbar-width: thin !important;
    scrollbar-color: var(--scrollbar-thumb) transparent !important;
  }

  /* A tall fade and an edge shadow mark the menu's bottom while more items
     lie below it. */
  :global(.more-menu--compact) {
    --kit-scroll-fade-size: 56px;
  }

  :global(.more-menu--compact[data-kit-scroll-fade-bottom]) {
    box-shadow: inset 0 -8px 6px -6px color-mix(in srgb, var(--text-muted) 55%, transparent);
  }

  :global(.more-menu--compact > .kit-scrollbar) {
    display: none;
  }

  /* The shortcut hints would leave the labels a sliver of width. */
  :global(.more-menu--compact .kit-menu__trailing) {
    display: none;
  }

  /* Labels wrap rather than run past the menu's right edge. */
  :global(.more-menu--compact .kit-menu__item) {
    min-height: 0;
    padding-block: 1px;
    white-space: normal;
  }

  :global(.more-menu--compact) .menu-item-note {
    max-width: none;
    font-size: 10px;
    line-height: 1.2;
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
    transition: background 0.12s, color 0.12s;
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
    transition: background 0.12s, color 0.12s;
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
