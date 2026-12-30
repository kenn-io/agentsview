<script lang="ts">
  import {
    Button,
    Checkbox,
    IconButton,
    SegmentedControl,
    TextInput,
    isComposingKey,
  } from "@kenn-io/kit-ui";
  import { tick } from "svelte";
  import { XIcon } from "../../icons.js";
  import { isRemoteConnection } from "../../api/runtime.js";
  import { m } from "../../i18n/index.js";
  import { settings, type ArchiveContentPolicy } from "../../stores/settings.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import ArchiveContentSettings from "./ArchiveContentSettings.svelte";
  import RestartAction from "./RestartAction.svelte";
  import ToolImageCleanup from "./ToolImageCleanup.svelte";

  type FolderMode = "all" | "chosen";
  type Draft = {
    content: ArchiveContentPolicy;
    blocked: string[];
    mode: FolderMode;
    folders: string[];
    /** Text in the add field, saved with the list even before Add. */
    newFolder: string;
  };

  // The categories parser.NormalizeToolCategory returns, plus the MCP
  // category RooCode and Kilo Legacy record. Tool names are identifiers and
  // stay untranslated; the two catch-alls get labels.
  const CATEGORIES = $derived([
    { value: "Read", label: "Read" },
    { value: "Edit", label: "Edit" },
    { value: "Write", label: "Write" },
    { value: "Bash", label: "Bash" },
    { value: "Grep", label: "Grep" },
    { value: "Glob", label: "Glob" },
    { value: "Task", label: "Task" },
    { value: "MCP", label: "MCP" },
    { value: "Tool", label: m.settings_privacy_blocked_tool() },
    { value: "Other", label: m.settings_privacy_blocked_other() },
  ]);

  const CONTENT_OPTIONS = $derived([
    { value: "full", label: m.settings_privacy_content_full() },
    { value: "transcripts", label: m.settings_privacy_content_transcripts() },
    { value: "usage", label: m.settings_privacy_content_usage() },
  ]);

  const FOLDER_MODES = $derived([
    { value: "all", label: m.settings_privacy_collect_all() },
    { value: "chosen", label: m.settings_privacy_collect_chosen() },
  ]);

  const CONTENT_RANK: Record<ArchiveContentPolicy, number> = { full: 2, transcripts: 1, usage: 0 };

  /**
   * Match known categories without regard to case; title-case other names.
   */
  function normalizeCategory(value: string): string {
    const v = value.trim();
    return (
      CATEGORIES.find((c) => c.value.toLowerCase() === v.toLowerCase())?.value ??
      v.slice(0, 1).toUpperCase() + v.slice(1).toLowerCase()
    );
  }

  const saved: Draft = $derived({
    content: settings.archiveContent ?? "full",
    blocked: [...new Set(settings.resultContentBlockedCategories.map(normalizeCategory))].filter(
      Boolean,
    ),
    mode: settings.syncIncludeCwdPrefixes.length > 0 ? "chosen" : "all",
    folders: settings.syncIncludeCwdPrefixes,
    newFolder: "",
  });

  let draft = $state<Draft | null>(null);
  const shown = $derived(draft ?? saved);
  let error: string | null = $state(null);
  // Bumped to remount the folder fields: kit-ui's TextInput keeps typed
  // text when its value returns to an earlier one, so a dropped draft
  // would otherwise stay on screen.
  let revision = $state(0);
  let focusAdd = $state(false);

  /** The folder list a draft would save; All folders saves none. */
  function effectiveFolders(d: Draft): string[] {
    if (d.mode === "all") return [];
    const list = [...d.folders, d.newFolder].map((f) => f.trim()).filter(Boolean);
    return [...new Set(list)];
  }

  function sameSet(a: string[], b: string[]): boolean {
    const set = new Set(a);
    return set.size === new Set(b).size && b.every((v) => set.has(v));
  }

  function equal(a: Draft, b: Draft): boolean {
    return (
      a.content === b.content &&
      a.mode === b.mode &&
      sameSet(a.blocked, b.blocked) &&
      sameSet(effectiveFolders(a), effectiveFolders(b))
    );
  }

  function edit(patch: Partial<Draft>) {
    const next = { ...shown, ...patch };
    draft = equal(next, saved) ? null : next;
  }

  const savedFolders = $derived(effectiveFolders(saved));
  const draftFolders = $derived(effectiveFolders(shown));
  const missingFolders = $derived(shown.mode === "chosen" && draftFolders.length === 0);
  const busy = $derived(settings.saving || settings.readOnly);
  const toolResultsStored = $derived(shown.content === "full");

  const notes = $derived.by(() => {
    if (!draft) return [];
    const out: string[] = [];
    const from = CONTENT_RANK[saved.content];
    const to = CONTENT_RANK[shown.content];
    if (to < from) {
      out.push(m.settings_privacy_content_narrower());
      if (shown.content === "usage") out.push(m.settings_privacy_content_usage_note());
    } else if (to > from) {
      out.push(m.settings_privacy_content_wider());
    }
    if (shown.content === "full") {
      if (shown.blocked.some((c) => !saved.blocked.includes(c)))
        out.push(m.settings_privacy_categories_added());
      if (saved.blocked.some((c) => !shown.blocked.includes(c)))
        out.push(m.settings_privacy_categories_removed());
    }
    if (!sameSet(draftFolders, savedFolders)) out.push(m.settings_privacy_folders_changed());
    return out;
  });

  function toggleCategory(value: string, checked: boolean) {
    const rest = shown.blocked.filter((c) => c !== value);
    edit({ blocked: checked ? [...rest, value] : rest });
  }

  function setFolder(index: number, value: string) {
    edit({ folders: shown.folders.map((f, i) => (i === index ? value : f)) });
  }

  function removeFolder(index: number) {
    edit({ folders: shown.folders.filter((_, i) => i !== index) });
    revision++;
  }

  async function addFolder() {
    const value = shown.newFolder.trim();
    if (!value) return;
    const folders = shown.folders.some((f) => f.trim() === value)
      ? shown.folders
      : [...shown.folders, value];
    edit({ folders, newFolder: "" });
    focusAdd = true;
    revision++;
    await tick();
    focusAdd = false;
  }

  function discard() {
    draft = null;
    error = null;
    revision++;
  }

  async function save() {
    if (!draft || missingFolders || busy) return;
    const patch: Parameters<typeof settings.save>[0] = {};
    if (shown.content !== saved.content) patch.archive_content = shown.content;
    if (!sameSet(shown.blocked, saved.blocked))
      patch.result_content_blocked_categories = shown.blocked;
    if (!sameSet(draftFolders, savedFolders)) patch.sync_include_cwd_prefixes = draftFolders;
    error = null;
    if (await settings.save(patch)) {
      draft = null;
      revision++;
    } else {
      error = settings.saveError ?? m.settings_save_failed();
    }
  }

  // Holds the clicked state while it saves, so a failed save puts the
  // checkbox back to the saved one.
  let pendingAutoUpdate: boolean | null = $state(null);

  async function saveAutoUpdate(checked: boolean) {
    pendingAutoUpdate = checked;
    const saved = await settings.save({ disable_update_check: !checked });
    pendingAutoUpdate = null;
    // The page otherwise checks only when it opens.
    if (saved && checked) void sync.checkForUpdate();
  }
</script>

<div class="privacy-storage">
  {#if settings.archiveContent !== null}
    <section class="subsection" aria-labelledby="privacy-stored-content">
      <h4 class="subsection-title" id="privacy-stored-content">
        {m.settings_privacy_stored_title()}
      </h4>
      <div class="setting-row option-row">
        <span class="setting-label">{m.settings_privacy_content_label()}</span>
        <div class="control-stack">
          <SegmentedControl
            options={CONTENT_OPTIONS}
            value={shown.content}
            ariaLabel={m.settings_privacy_content_label()}
            disabled={busy}
            onchange={(value) => {
              if (value === "full" || value === "transcripts" || value === "usage")
                edit({ content: value });
            }}
          />
          <p class="setting-hint">
            {shown.content === "full"
              ? m.settings_privacy_content_full_hint()
              : shown.content === "transcripts"
                ? m.settings_privacy_content_transcripts_hint()
                : m.settings_privacy_content_usage_hint()}
          </p>
        </div>
      </div>
      <div class="setting-row">
        <span class="setting-label" id="privacy-blocked-label">
          {m.settings_privacy_blocked_label()}
        </span>
        <div class="control-stack">
          <div class="category-grid" role="group" aria-labelledby="privacy-blocked-label">
            {#each CATEGORIES as category (category.value)}
              <Checkbox
                class={
                  category.value === "Tool" || category.value === "Other"
                    ? "category-wide"
                    : undefined
                }
                label={category.label}
                checked={shown.blocked.includes(category.value)}
                disabled={busy || !toolResultsStored}
                onchange={(checked) => toggleCategory(category.value, checked)}
              />
            {/each}
          </div>
          <p class="setting-hint">
            {toolResultsStored
              ? m.settings_privacy_blocked_full_hint()
              : m.settings_privacy_blocked_disabled_hint()}
          </p>
          <p class="setting-hint">{m.settings_privacy_upload_hint()}</p>
        </div>
      </div>
    </section>

    <section class="subsection" aria-labelledby="privacy-projects">
      <h4 class="subsection-title" id="privacy-projects">{m.settings_privacy_projects_title()}</h4>
      <div class="setting-row option-row">
        <span class="setting-label">{m.settings_privacy_collect_label()}</span>
        <div class="control-stack">
          <SegmentedControl
            options={FOLDER_MODES}
            value={shown.mode}
            ariaLabel={m.settings_privacy_collect_label()}
            disabled={busy}
            onchange={(value) => {
              if (value === "all" || value === "chosen") edit({ mode: value });
            }}
          />
          {#if shown.mode === "chosen"}
            {#key revision}
              {#each shown.folders as folder, index (index)}
                <div class="folder-row">
                  <TextInput
                    size="md"
                    block
                    disabled={busy}
                    ariaLabel={m.settings_privacy_folder_aria({ folder })}
                    value={folder}
                    oninput={(value) => setFolder(index, value)}
                  />
                  <IconButton
                    size="sm"
                    disabled={busy}
                    ariaLabel={m.settings_privacy_folder_remove_aria({ folder })}
                    onclick={() => removeFolder(index)}
                  >
                    <XIcon size="12" strokeWidth="2" aria-hidden="true" />
                  </IconButton>
                </div>
              {/each}
              <div class="folder-row folder-add">
                <TextInput
                  size="md"
                  block
                  disabled={busy}
                  autofocus={focusAdd}
                  invalid={missingFolders}
                  ariaDescribedby={missingFolders ? "privacy-folders-error" : undefined}
                  placeholder="~/code/project"
                  ariaLabel={m.settings_privacy_folder_new_aria()}
                  value={shown.newFolder}
                  oninput={(value) => edit({ newFolder: value })}
                  onkeydown={(e) => {
                    if (e.key === "Enter" && !isComposingKey(e)) void addFolder();
                  }}
                />
                <Button disabled={busy || !shown.newFolder.trim()} onclick={() => void addFolder()}>
                  {m.settings_privacy_folder_add()}
                </Button>
              </div>
            {/key}
            {#if missingFolders}
              <p class="setting-error" id="privacy-folders-error">
                {m.settings_privacy_folders_required()}
              </p>
            {/if}
            <p class="setting-hint">{m.settings_privacy_collect_hint()}</p>
          {/if}
        </div>
      </div>
    </section>

    {#if draft}
      <section class="pending" aria-labelledby="privacy-pending">
        <h4 class="subsection-title" id="privacy-pending">{m.settings_privacy_pending_title()}</h4>
        {#if notes.length > 0}
          <ul class="pending-notes">
            {#each notes as note (note)}
              <li>{note}</li>
            {/each}
          </ul>
        {/if}
        <div class="pending-actions">
          <Button
            tone="info"
            surface="solid"
            disabled={busy || missingFolders}
            onclick={() => void save()}
          >
            {settings.saving ? m.settings_privacy_saving() : m.settings_privacy_save()}
          </Button>
          <Button disabled={settings.saving} onclick={discard}>
            {m.settings_privacy_discard()}
          </Button>
        </div>
        {#if error}
          <p class="setting-error" role="alert">{error}</p>
        {/if}
      </section>
    {/if}
  {/if}

  {#if settings.restartRequired}
    <div class="restart-row">
      <RestartAction notice={m.settings_privacy_restart_notice()} />
    </div>
  {/if}

  <section class="subsection" aria-labelledby="privacy-images">
    <h4 class="subsection-title" id="privacy-images">{m.settings_tool_images_title()}</h4>
    <ArchiveContentSettings />
    <ToolImageCleanup />
  </section>

  {#if settings.disableUpdateCheck !== null}
    <section class="subsection" aria-labelledby="privacy-updates">
      <h4 class="subsection-title" id="privacy-updates">{m.update_title()}</h4>
      <div class="setting-row">
        <span class="setting-label">{m.settings_updates_label()}</span>
        <div class="control-stack">
          <Checkbox
            label={m.settings_updates_automatic()}
            checked={pendingAutoUpdate ?? !settings.disableUpdateCheck}
            disabled={busy}
            ariaDescribedby="privacy-updates-hint"
            onchange={(checked) => void saveAutoUpdate(checked)}
          />
          <p class="setting-hint" id="privacy-updates-hint">
            {isRemoteConnection() ? m.settings_updates_remote_hint() : m.settings_updates_hint()}
          </p>
        </div>
      </div>
    </section>
  {/if}
</div>

<style>
  .privacy-storage,
  .subsection {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
  }

  /* More room above a heading than below it; the negative bottom margin
     pulls the first row toward its heading inside the 20px stack gap. */
  .subsection-title {
    margin: var(--space-2) 0 calc(-1 * var(--space-2));
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .setting-row > .setting-label,
  .control-stack {
    align-self: baseline;
  }

  .control-stack {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
    width: 100%;
    min-width: 0;
  }

  /* Tool names pair up in two short columns; the two catch-all kinds
     have long labels and take a whole row each. */
  .category-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, max-content));
    column-gap: var(--space-8);
    row-gap: var(--space-2);
  }

  .category-grid > :global(.category-wide) {
    grid-column: 1 / -1;
  }

  .folder-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
    width: 100%;
    max-width: 420px;
  }

  .folder-row > :global(.kit-text-input) {
    flex: 1 1 180px;
    min-width: 0;
  }

  .folder-add > :global(.kit-button) {
    min-width: 72px;
  }

  .setting-hint {
    margin: 0;
    max-width: 60ch;
    color: var(--text-muted);
    font-size: 11px;
    line-height: 1.4;
  }

  .setting-error {
    margin: 0;
    color: var(--accent-red);
    font-size: 11px;
    line-height: 1.4;
  }

  /* A full border and inset fill set the unsaved notes apart from the
     rows above without reading as an alert. */
  .pending {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    padding: var(--space-3) var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    margin-block: var(--space-5);
  }

  .pending .subsection-title {
    margin: 0;
  }

  .pending-notes {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
    margin: 0;
    padding-left: 1.2em;
    color: var(--text-secondary);
    font-size: 12px;
    line-height: 1.45;
  }

  .pending-actions {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }

  @media (max-width: 640px) {
    .control-stack {
      align-items: stretch;
    }

    .category-grid {
      grid-template-columns: minmax(0, 1fr);
    }

    .folder-row {
      max-width: none;
    }

    .option-row :global(.kit-segmented) {
      width: 100%;
    }

    .option-row :global(.kit-segmented__btn) {
      flex: 1;
      min-width: 0;
      padding-inline: 6px;
    }
  }
</style>
