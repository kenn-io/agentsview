<script lang="ts">
  import { Button, IconButton, TextInput, Toggle, isComposingKey } from "@kenn-io/kit-ui";
  import { XIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";
  import { settings, type SessionProvider } from "../../stores/settings.svelte.js";

  const HOME_ENV_VARS: Record<string, string> = {
    claude: "CLAUDE_CONFIG_DIR",
    codex: "CODEX_HOME",
    pi: "PI_CODING_AGENT_DIR",
  };

  let homeDrafts: Record<string, string> = $state({});
  let homesSaving: string | null = $state(null);

  // Unsaved text per scan-folder field, keyed by scanKey(); a field with
  // no entry shows its saved folder.
  let scanDrafts: Record<string, string> = $state({});
  let scanSaving: string | null = $state(null);
  // The field whose text was not saved and why: it names a folder the
  // list already has, or the server refused it.
  let fieldError: { key: string; message: string } | null = $state(null);
  // Bumped to remount a field when its draft is dropped: kit-ui's
  // TextInput keeps typed text when the value it is given returns to an
  // earlier one, so a cleared draft would otherwise stay on screen.
  let fieldRevision: Record<string, number> = $state({});

  let pendingDisabledAgents: string[] = $state([]);
  let providerSaving = $state(false);
  let saveError: string | null = $state(null);
  let changesApplied = $state(false);

  $effect(() => {
    if (!providerSaving) {
      pendingDisabledAgents = [...settings.disabledAgents];
    }
  });

  // Path segments that each end with their separator, so a long path
  // wraps only after "/" or "\\" and never inside a directory name.
  function pathSegments(path: string): string[] {
    return path.split(/(?<=[/\\])/);
  }

  function providerEnabled(id: string): boolean {
    return !pendingDisabledAgents.includes(id);
  }

  async function setProviderEnabled(id: string, enabled: boolean) {
    if (providerSaving || settings.saving || settings.readOnly) return;

    const confirmed = [...settings.disabledAgents];
    const next = enabled ? confirmed.filter((agent) => agent !== id) : [...confirmed, id];
    pendingDisabledAgents = next;
    providerSaving = true;
    saveError = null;

    const saved = await settings.save({ disabled_agents: next });
    if (saved) {
      pendingDisabledAgents = [...settings.disabledAgents];
      changesApplied = true;
    } else {
      pendingDisabledAgents = confirmed;
      saveError = m.settings_session_providers_save_failed();
    }
    providerSaving = false;
  }

  function busy(): boolean {
    return (
      providerSaving ||
      homesSaving !== null ||
      scanSaving !== null ||
      settings.saving ||
      settings.readOnly
    );
  }

  async function saveHomes(id: string, next: string[]) {
    if (busy()) return false;
    homesSaving = id;
    saveError = null;
    const saved = await settings.save({ agent_homes: { [id]: next } });
    if (saved) {
      changesApplied = true;
    } else {
      saveError = m.settings_session_providers_save_failed();
    }
    homesSaving = null;
    return saved;
  }

  async function addHome(id: string, current: string[]) {
    const draft = (homeDrafts[id] ?? "").trim();
    if (!draft || current.includes(draft)) return;
    if (await saveHomes(id, [...current, draft])) {
      homeDrafts[id] = "";
    }
  }

  function removeHome(id: string, current: string[], home: string) {
    void saveHomes(
      id,
      current.filter((entry) => entry !== home),
    );
  }

  const NEW_FIELD = "\u0000new";

  function scanKey(id: string, dir: string): string {
    return `${id}\u0000${dir}`;
  }

  /** Saves one agent's whole scan-folder list, or with `null` returns it
   *  to the built-in folders. A refusal shows the server's reason beside
   *  `field` when given, else below the list. */
  async function saveScanDirs(id: string, next: string[] | null, field?: string): Promise<boolean> {
    if (busy()) return false;
    scanSaving = id;
    saveError = null;
    fieldError = null;
    const saved = await settings.save(
      next === null ? { reset_scan_dirs: [id] } : { scan_dirs: { [id]: next } },
    );
    if (saved) {
      changesApplied = true;
    } else {
      const message = settings.saveError ?? m.settings_session_providers_save_failed();
      if (field === undefined) saveError = message;
      else fieldError = { key: field, message };
    }
    scanSaving = null;
    return saved;
  }

  function setScanDraft(key: string, value: string) {
    scanDrafts[key] = value;
    if (fieldError?.key === key) fieldError = null;
  }

  function clearScanDraft(key: string) {
    delete scanDrafts[key];
    fieldRevision[key] = (fieldRevision[key] ?? 0) + 1;
    if (fieldError?.key === key) fieldError = null;
  }

  async function commitScanEdit(provider: SessionProvider, dir: string) {
    const key = scanKey(provider.id, dir);
    const draft = scanDrafts[key];
    if (draft === undefined || busy()) return;
    const next = draft.trim();
    // A cleared field goes back to its saved folder; removing is the X.
    if (next === "" || next === dir) {
      clearScanDraft(key);
      return;
    }
    if (provider.scan_dirs.includes(next)) {
      fieldError = { key, message: m.settings_scan_dirs_duplicate() };
      return;
    }
    const list = provider.scan_dirs.map((entry) => (entry === dir ? next : entry));
    if (await saveScanDirs(provider.id, list, key)) clearScanDraft(key);
  }

  async function addScanDir(provider: SessionProvider) {
    const key = scanKey(provider.id, NEW_FIELD);
    const next = (scanDrafts[key] ?? "").trim();
    if (!next || busy()) return;
    if (provider.scan_dirs.includes(next)) {
      fieldError = { key, message: m.settings_scan_dirs_duplicate() };
      return;
    }
    if (await saveScanDirs(provider.id, [...provider.scan_dirs, next], key)) {
      clearScanDraft(key);
    }
  }

  async function resetScanDirs(id: string) {
    if (!(await saveScanDirs(id, null))) return;
    const prefix = scanKey(id, "");
    for (const key of Object.keys(scanDrafts)) {
      if (key.startsWith(prefix)) clearScanDraft(key);
    }
  }

  function keepScanFocus(button: HTMLElement) {
    const preventFocus = (event: PointerEvent) => {
      if (event.button === 0) event.preventDefault();
    };
    button.addEventListener("pointerdown", preventFocus);
    return () => button.removeEventListener("pointerdown", preventFocus);
  }

  async function removeScanDir(provider: SessionProvider, dir: string) {
    const list = provider.scan_dirs.filter((entry) => entry !== dir);
    if (await saveScanDirs(provider.id, list)) clearScanDraft(scanKey(provider.id, dir));
  }
</script>

<div class="provider-list">
  {#each settings.sessionProviders as provider (provider.id)}
    <div class="provider-row">
      <span class="provider-name">{provider.display_name}</span>
      <Toggle
        checked={providerEnabled(provider.id)}
        disabled={busy()}
        ariaLabel={m.settings_session_providers_enable_aria({
          provider: provider.display_name,
        })}
        onchange={(enabled) => setProviderEnabled(provider.id, enabled)}
      />
      <div class="provider-details">
        <div class="provider-scan">
          <div class="provider-scan-header">
            <span class="provider-homes-title">{m.settings_scan_dirs_title()}</span>
            {#if provider.scan_dirs_state === "saved"}
              <span {@attach keepScanFocus}>
                <Button
                  size="sm"
                  surface="soft"
                  disabled={busy()}
                  onclick={() => void resetScanDirs(provider.id)}
                >
                  {m.settings_scan_dirs_use_defaults()}
                </Button>
              </span>
            {/if}
          </div>
          {#if provider.scan_dirs.length === 0}
            <span class="provider-not-configured">{m.settings_scan_dirs_empty()}</span>
          {/if}
          {#if provider.scan_dirs_state === "env"}
            {#each provider.scan_dirs as dir (dir)}
              <code class="provider-path">
                {#each pathSegments(dir) as seg, i (i)}
                  <span class="provider-path-seg">{seg}</span><wbr />
                {/each}
              </code>
            {/each}
            <p class="provider-scan-hint">{m.settings_scan_dirs_env_hint()}</p>
          {:else}
            {#each provider.scan_dirs as dir (dir)}
              {@const key = scanKey(provider.id, dir)}
              <div class="provider-home provider-scan-row">
                {#key fieldRevision[key]}
                  <TextInput
                    size="md"
                    block
                    disabled={busy()}
                    invalid={fieldError?.key === key}
                    ariaLabel={m.settings_scan_dirs_input_aria({
                      provider: provider.display_name,
                      dir,
                    })}
                    value={scanDrafts[key] ?? dir}
                    oninput={(value) => setScanDraft(key, value)}
                    onblur={() => void commitScanEdit(provider, dir)}
                    onkeydown={(e) => {
                      if (e.key === "Enter" && !isComposingKey(e))
                        void commitScanEdit(provider, dir);
                    }}
                  />
                {/key}
                <IconButton
                  {@attach keepScanFocus}
                  size="sm"
                  disabled={busy()}
                  ariaLabel={m.settings_scan_dirs_remove_aria({
                    provider: provider.display_name,
                    dir,
                  })}
                  onclick={() => void removeScanDir(provider, dir)}
                >
                  <XIcon size="12" strokeWidth="2" aria-hidden="true" />
                </IconButton>
              </div>
              {#if fieldError?.key === key}
                <p class="provider-field-error" role="alert">{fieldError.message}</p>
              {/if}
            {/each}
            {@const newKey = scanKey(provider.id, NEW_FIELD)}
            <div class="provider-home-add">
              <TextInput
                size="md"
                block
                disabled={busy()}
                invalid={fieldError?.key === newKey}
                placeholder={m.settings_scan_dirs_placeholder()}
                ariaLabel={m.settings_scan_dirs_new_aria({
                  provider: provider.display_name,
                })}
                value={scanDrafts[newKey] ?? ""}
                oninput={(value) => setScanDraft(newKey, value)}
                onkeydown={(e) => {
                  if (e.key === "Enter" && !isComposingKey(e)) void addScanDir(provider);
                }}
              />
              <Button
                disabled={busy() || !(scanDrafts[newKey] ?? "").trim()}
                onclick={() => void addScanDir(provider)}
              >
                {m.settings_scan_dirs_add()}
              </Button>
            </div>
            {#if fieldError?.key === newKey}
              <p class="provider-field-error" role="alert">{fieldError.message}</p>
            {/if}
            {#if provider.scan_dirs_state === "default"}
              <p class="provider-scan-hint">{m.settings_scan_dirs_default_hint()}</p>
            {/if}
          {/if}
          {#if provider.scan_dirs.some((dir) => dir.toLowerCase().startsWith("s3://"))}
            <p class="provider-scan-hint">{m.settings_scan_dirs_s3_hint()}</p>
          {/if}
        </div>
        {#if provider.session_sources?.length}
          <div class="provider-homes">
            <span class="provider-homes-title"><code>session_sources</code></span>
            {#each provider.session_sources as source}
              <div class="provider-home">
                <code class="provider-path">
                  {#each pathSegments(source.dir) as seg, i (i)}
                    <span class="provider-path-seg">{seg}</span><wbr />
                  {/each}
                </code>
                {#if source.machine}<span class="provider-homes-hint">{source.machine}</span>{/if}
              </div>
            {/each}
          </div>
        {/if}
        {#if provider.homes_supported}
          <div class="provider-homes">
            <span class="provider-homes-title">
              {m.settings_session_providers_homes_title()}
            </span>
            {#each provider.homes as home (home)}
              <div class="provider-home">
                <code class="provider-path">
                  {#each pathSegments(home) as seg, i (i)}
                    <span class="provider-path-seg">{seg}</span><wbr />
                  {/each}
                </code>
                <IconButton
                  size="sm"
                  disabled={busy()}
                  ariaLabel={m.settings_session_providers_homes_remove_aria({
                    provider: provider.display_name,
                    home,
                  })}
                  onclick={() => removeHome(provider.id, provider.homes, home)}
                >
                  <XIcon size="12" strokeWidth="2" aria-hidden="true" />
                </IconButton>
              </div>
            {/each}
            <div class="provider-home-add">
              <TextInput
                size="md"
                block
                disabled={busy()}
                placeholder={m.settings_session_providers_homes_placeholder({
                  agent: provider.id,
                })}
                ariaLabel={m.settings_session_providers_homes_input_aria({
                  provider: provider.display_name,
                })}
                value={homeDrafts[provider.id] ?? ""}
                oninput={(value) => {
                  homeDrafts[provider.id] = value;
                }}
                onkeydown={(e) => {
                  if (e.key === "Enter" && !isComposingKey(e))
                    void addHome(provider.id, provider.homes);
                }}
              />
              <Button
                disabled={busy() || !(homeDrafts[provider.id] ?? "").trim()}
                onclick={() => void addHome(provider.id, provider.homes)}
              >
                {m.settings_session_providers_homes_add()}
              </Button>
            </div>
            <p class="provider-homes-hint">
              {m.settings_session_providers_homes_hint({
                envVar: HOME_ENV_VARS[provider.id] ?? "HOME",
              })}
            </p>
          </div>
        {/if}
      </div>
    </div>
  {/each}

  {#if changesApplied}
    <p class="provider-status" role="status" aria-live="polite">
      {m.settings_session_providers_applied_notice()}
    </p>
  {/if}
  {#if saveError}
    <p class="provider-error" role="alert">{saveError}</p>
  {/if}
</div>

<style>
  /* Three columns: provider name, switch, configuration. The list owns the
     columns and every row is a subgrid of them, so the name column is only
     as wide as the longest provider name (capped at the settings label
     width, where longer names wrap) and the switches and paths still line
     up down the list. This panel trades lining up with the label column of
     the other settings panels for a tighter name column. */
  .provider-list {
    display: grid;
    grid-template-columns: fit-content(var(--setting-label-width, 222px)) auto minmax(0, 1fr);
    column-gap: 12px;
  }

  .provider-list > :not(.provider-row) {
    grid-column: 1 / -1;
  }

  .provider-row {
    display: grid;
    grid-column: 1 / -1;
    grid-template-columns: subgrid;
    align-items: start;
    column-gap: 12px;
    row-gap: var(--space-2);
    padding: var(--space-3) 0;
    border-bottom: 1px solid var(--border-muted);
  }

  .provider-row:first-child {
    padding-top: 0;
  }

  .provider-details {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    min-width: 0;
    padding-inline-start: var(--space-2);
  }

  /* Provider names use the shared field-label size and weight with
     primary ink, since each one heads a block; the 20px line box matches
     the switch track. */
  .provider-name {
    color: var(--text-primary);
    font-size: 12px;
    font-weight: 500;
    line-height: 20px;
    overflow-wrap: anywhere;
  }

  /* The scan block opens with its title on the 20px line the name and
     switch share, so the title row is that tall even without a button. */
  .provider-scan {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
    min-width: 0;
  }

  .provider-scan-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    min-height: 20px;
    max-width: 420px;
  }

  .provider-scan-header > :global(.kit-button) {
    flex: none;
  }

  .provider-field-error {
    margin: 0;
    color: var(--accent-red);
    font-size: 11px;
    line-height: 1.4;
  }

  .provider-path,
  .provider-not-configured {
    color: var(--text-muted);
    font-size: 11px;
    line-height: 1.4;
    letter-spacing: -0.01em;
  }

  /* Wrap only between segments (after a separator); each segment,
     including names with spaces, stays on one line. */
  /* A path that wraps indents its continuation lines, so a wrapped tail
     never reads as the start of another path. */
  .provider-path {
    min-width: 0;
    padding-inline-start: 2ch;
    text-indent: -2ch;
  }

  /* Each segment is its own inline box, so lines still break between
     segments; a single segment wider than the column wraps inside its
     box instead of running out of the panel. */
  .provider-path-seg {
    display: inline-block;
    max-width: 100%;
    text-indent: 0;
    overflow-wrap: anywhere;
  }

  .provider-not-configured {
    font-style: italic;
  }

  .provider-homes {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    margin-top: var(--space-2);
    min-width: 0;
  }

  .provider-homes-title {
    color: var(--text-muted);
    font-size: 11px;
    font-weight: 400;
  }

  .provider-home {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    min-width: 0;
    max-width: 420px;
  }

  .provider-home > .provider-path {
    flex: 1 1 auto;
  }

  /* Phones: like the other settings rows, the label column goes away.
     The name and switch share the header line and the configuration
     takes the row's full width below them. */
  @media (max-width: 640px) {
    .provider-list {
      display: flex;
      flex-direction: column;
    }

    .provider-row {
      grid-template-columns: minmax(0, 1fr) auto;
    }

    .provider-details {
      grid-column: 1 / -1;
      padding-inline-start: 0;
    }
  }

  /* The Add button moves under the field when a long translated label
     leaves the field too little room beside it. */
  .provider-home-add {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
    max-width: 420px;
  }

  .provider-scan-row > :global(.kit-text-input),
  .provider-home-add > :global(.kit-text-input) {
    flex: 1 1 180px;
    min-width: 0;
  }

  .provider-home-add > :global(.kit-button) {
    min-width: 90px;
  }

  .provider-homes-hint,
  .provider-scan-hint {
    margin: 0;
    color: var(--text-muted);
    font-size: 11px;
    line-height: 1.4;
  }

  .provider-status,
  .provider-error {
    margin: 10px 0 0;
    font-size: 11px;
    line-height: 1.5;
  }

  .provider-status {
    color: var(--text-muted);
  }

  .provider-error {
    color: var(--accent-red);
  }
</style>
