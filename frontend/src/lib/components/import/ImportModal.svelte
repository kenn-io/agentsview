<script lang="ts">
  import {
    ImportService,
    type ChromeStatusOutputBody,
    type ImporterImportRefusal as ImportRefusal,
    type ImporterImportStats as ImportStats,
  } from "../../api/generated/index.js";
  import {
    Button,
    Card,
    Chip,
    CopyCommand,
    IconButton,
    Modal,
    Notice,
    Spinner,
    TextInput,
    Typeahead,
  } from "@kenn-io/kit-ui";
  import { LatestRead } from "../../utils/latest-read.js";
  import { normalizeMessagePreview } from "../../utils/messages.js";
  import { XIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";
  import { untrack } from "svelte";
  import { importClaudeAI, importChatGPT, connectClaudeAI, relayHost } from "../../api/client.js";
  import {
    browserSync,
    browserSyncPlatforms,
    type BrowserSyncPlatform,
  } from "../../stores/browserSync.svelte.js";
  import { getBrowserHost } from "../../api/browserHost.js";
  import { sync as syncState } from "../../stores/sync.svelte.js";
  import { ApiError, isRemoteConnection } from "../../api/runtime.js";
  import {
    FileCheckIcon,
    FileIcon,
    FileXIcon,
    TriangleAlertIcon,
    UploadIcon,
  } from "../../icons.js";

  interface Props {
    open: boolean;
    onclose: () => void;
    onimported: () => void;
    initialProvider?: BrowserSyncPlatform | null;
  }

  type SavedProject = Awaited<
    ReturnType<typeof ImportService.getApiV1ImportChatgptProjects>
  >["projects"][number];

  let {
    open = $bindable(),
    onclose,
    onimported,
    initialProvider = $bindable(null),
  }: Props = $props();

  let fileInput: HTMLInputElement | undefined = $state();
  let selectedFile = $state<File | null>(null);
  let provider = $state<BrowserSyncPlatform>("claude-ai");
  let importing = $state(false);
  let dragOver = $state(false);
  let dragCount = $state(0);
  let result = $state<ImportStats | null>(null);
  let error = $state<string | null>(null);
  let phase = $state<"importing" | "indexing">("importing");
  let progressStats = $state<ImportStats | null>(null);
  const host = getBrowserHost();
  // The desktop app relays Claude.ai only; other platforms use Chrome there too.
  const syncProvider = $derived(
    browserSync.running || browserSync.error || browserSync.flag === "browser_sync_auth_required"
      ? browserSync.provider
      : provider,
  );
  const activeHost = $derived(relayHost(syncProvider, host));
  const platform = $derived(browserSyncPlatforms[syncProvider]);
  let chromeRefused = $state(false);
  const canSync = $derived(open && !isRemoteConnection() && !syncState.readOnly && !chromeRefused);
  let chromeStatus = $state<ChromeStatusOutputBody | null>(null);
  let chromeSetup = $state<{ running: boolean; folder?: string; error?: string }>({
    running: false,
  });
  let signInError = $state<string | null>(null);
  const chromeRead = new LatestRead();
  const projectsRead = new LatestRead();
  const regularScope = "regular";
  let savedProjects = $state<SavedProject[]>([]);
  let selectedScopes = $state<string[]>([regularScope]);
  let savedSelection: string[] = [regularScope];
  let queuedSelection: string[] | undefined;
  let projectURL = $state("");
  let projectName = $state("");
  let loadingProjects = $state(false);
  let savingProject = $state(false);
  let savingSelection = $state(false);
  let projectError = $state<string | null>(null);
  const scopeOptions = $derived([
    { name: regularScope, label: m.import_chatgpt_sync_regular() },
    ...savedProjects.map(({ id, name }) => ({ name: id, label: name })),
  ]);
  // A file import blocks the dialog; a running Sync does not.
  const busy = $derived(importing || browserSync.running);
  // The last result stays during a Replace, so a failed one keeps its refused list.
  const shownResult = $derived(importing ? null : (result ?? browserSync.result));
  const shownProgress = $derived(browserSync.running ? browserSync.progress : progressStats);
  const chromeState = $derived(
    browserSync.running
      ? "connected"
      : !activeHost && browserSync.flag === "chrome_host_update_required"
        ? "extension-update"
        : !activeHost && !chromeStatus
          ? "checking"
          : !activeHost && !chromeStatus?.connected
            ? "disconnected"
            : browserSync.flag === "browser_sync_auth_required"
              ? "signed-out"
              : "connected",
  );
  const needsSetup = $derived(
    !activeHost && (chromeState === "disconnected" || chromeState === "extension-update"),
  );
  const syncDisabled = $derived(
    busy ||
      (syncProvider === "chatgpt" &&
        (loadingProjects || savingProject || savingSelection || selectedScopes.length === 0)) ||
      (!activeHost && !chromeStatus?.connected),
  );

  async function loadProjects() {
    const signal = projectsRead.begin();
    loadingProjects = true;
    try {
      const { projects, selected_project_ids, include_regular } =
        await ImportService.getApiV1ImportChatgptProjects({ signal });
      if (projectsRead.isCurrent(signal)) {
        savedProjects = projects;
        const ids = (selected_project_ids ?? []).filter((id) =>
          projects.some((project) => project.id === id),
        );
        savedSelection = include_regular ? [regularScope, ...ids] : ids;
        selectedScopes = savedSelection;
      }
    } catch (e) {
      if (projectsRead.isCurrent(signal)) {
        if (e instanceof ApiError && [403, 501].includes(e.status)) {
          chromeRefused = true;
          return;
        }
        projectError = e instanceof Error ? e.message : m.import_chatgpt_projects_error();
      }
    } finally {
      if (projectsRead.finish(signal)) loadingProjects = false;
    }
  }

  $effect(() => {
    if (!canSync || syncProvider !== "chatgpt") return;
    untrack(() => {
      projectError = null;
      if (!savingProject && !savingSelection) void loadProjects();
    });
    return () => {
      projectsRead.cancel();
      loadingProjects = false;
    };
  });

  function selectScope(id: string) {
    if (busy || loadingProjects || savingProject) return;
    const next = selectedScopes.includes(id)
      ? selectedScopes.filter((selected) => selected !== id)
      : [...selectedScopes, id];
    if (browserSync.error && provider === "chatgpt") browserSync.dismiss();
    void saveSelection(next);
  }

  async function saveSelection(scopes: string[]) {
    selectedScopes = scopes;
    queuedSelection = scopes;
    if (savingSelection) return;
    savingSelection = true;
    projectError = null;
    try {
      // Keep only the latest pending set while one write is in flight.
      while (queuedSelection) {
        const next = queuedSelection;
        queuedSelection = undefined;
        await ImportService.putApiV1ImportChatgptProjectsSelection(
          {
            project_ids: next.filter((id) => id !== regularScope),
            include_regular: next.includes(regularScope),
          },
          { keepalive: true },
        );
        savedSelection = next;
      }
    } catch (e) {
      queuedSelection = undefined;
      selectedScopes = savedSelection;
      projectError = e instanceof Error ? e.message : m.import_chatgpt_projects_error();
    } finally {
      savingSelection = false;
    }
  }

  // The server saves new Projects selected; reload so the scope list shows
  // the saved state.
  async function saveProject(e: SubmitEvent) {
    e.preventDefault();
    const url = projectURL.trim();
    const name = projectName.trim();
    if (!url || !canSync || busy || loadingProjects || savingProject || savingSelection) return;
    await editProjects(async () => {
      await ImportService.postApiV1ImportChatgptProjects({ url, name: name || undefined });
      projectURL = "";
      projectName = "";
    });
  }

  async function removeProject(id: string) {
    if (!canSync || busy || loadingProjects || savingProject || savingSelection) return;
    await editProjects(() => ImportService.deleteApiV1ImportChatgptProjectsById({ id }));
  }

  async function editProjects(edit: () => Promise<unknown>) {
    savingProject = true;
    projectError = null;
    try {
      await edit();
      if (browserSync.error && provider === "chatgpt") browserSync.dismiss();
    } catch (e) {
      projectError = e instanceof Error ? e.message : m.import_chatgpt_projects_error();
      return;
    } finally {
      savingProject = false;
    }
    await loadProjects();
  }

  $effect(() => {
    if (!open || !initialProvider) return;
    dismissOutcome();
    provider = initialProvider;
    initialProvider = null;
  });

  // A running Sync's outcome waits for the next open. Status can't detect an
  // outdated extension, so its flag stays until Sync succeeds.
  function dismissOutcome() {
    if (!browserSync.running && browserSync.flag !== "chrome_host_update_required")
      browserSync.dismiss();
  }

  async function setUpChrome() {
    chromeSetup = { running: true };
    try {
      const { folder } = await ImportService.postApiV1ImportClaudeAiChrome();
      chromeSetup = { running: false, folder };
      void refreshChrome();
    } catch (e) {
      chromeSetup = { running: false, error: e instanceof Error ? e.message : String(e) };
    }
  }

  async function refreshChrome() {
    if (!canSync || activeHost || browserSync.running || document.hidden) return;
    const signal = chromeRead.begin();
    try {
      const status = await ImportService.getApiV1ImportClaudeAiChrome({ signal });
      if (chromeRead.isCurrent(signal)) {
        chromeStatus = status;
      }
    } catch (e) {
      if (chromeRead.isCurrent(signal)) {
        if (e instanceof ApiError && [403, 501].includes(e.status)) chromeRefused = true;
      }
    } finally {
      chromeRead.finish(signal);
    }
  }

  $effect(() => {
    if (!canSync || activeHost || browserSync.running) return;
    let timer: ReturnType<typeof setInterval> | undefined;
    function resume() {
      if (timer !== undefined) clearInterval(timer);
      chromeRead.cancel();
      if (document.hidden) return;
      void refreshChrome();
      timer = setInterval(() => void refreshChrome(), 2000);
    }
    untrack(resume);
    document.addEventListener("visibilitychange", resume);
    window.addEventListener("focus", resume);
    return () => {
      clearInterval(timer);
      chromeRead.cancel();
      document.removeEventListener("visibilitychange", resume);
      window.removeEventListener("focus", resume);
    };
  });

  $effect(() => {
    if (open) return;
    chromeStatus = null;
    chromeRefused = false;
    signInError = null;
    untrack(dismissOutcome);
  });

  async function connect() {
    signInError = null;
    try {
      if (activeHost) await connectClaudeAI(activeHost);
      else window.open(platform.signInURL, "_blank", "noopener,noreferrer");
    } catch (e) {
      signInError = e instanceof Error ? e.message : String(e);
    }
  }

  function sync(targetProvider: BrowserSyncPlatform = provider) {
    if (!canSync || syncDisabled) return;
    error = null;
    signInError = null;
    result = null;
    void browserSync.start(targetProvider, relayHost(targetProvider, host), onimported);
  }

  const fileSize = $derived(
    selectedFile
      ? selectedFile.size < 1024 * 1024
        ? `${(selectedFile.size / 1024).toFixed(1)} KB`
        : `${(selectedFile.size / (1024 * 1024)).toFixed(1)} MB`
      : "",
  );

  const accepted = $derived(provider === "claude-ai" ? ".json,.zip" : ".zip");

  const totalProcessed = $derived(
    shownResult ? shownResult.imported + shownResult.updated + shownResult.skipped : 0,
  );

  // Reset file when provider changes. The fileInput access
  // must be untracked: when the result view replaces the
  // upload view, bind:this sets fileInput to undefined,
  // which would re-trigger this effect and wipe the results.
  $effect(() => {
    // eslint-disable-next-line @typescript-eslint/no-unused-expressions
    provider;
    selectedFile = null;
    result = null;
    error = null;
    untrack(() => {
      if (fileInput) fileInput.value = "";
      // Provider pills are disabled while Sync runs, so any outcome here
      // belongs to the previous provider; the extension flag belongs to Chrome.
      dismissOutcome();
      signInError = null;
    });
  });

  function selectProvider(p: typeof provider) {
    if (busy) return;
    provider = p;
  }

  function handleFileChange(e: Event) {
    const input = e.target as HTMLInputElement;
    selectedFile = input.files?.[0] ?? null;
    result = null;
    error = null;
  }

  function handleDragEnter(e: DragEvent) {
    e.preventDefault();
    dragCount++;
    if (!busy) dragOver = true;
  }

  function handleDragOver(e: DragEvent) {
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = "copy";
  }

  function handleDragLeave() {
    dragCount--;
    if (dragCount <= 0) {
      dragCount = 0;
      dragOver = false;
    }
  }

  function handleDrop(e: DragEvent) {
    e.preventDefault();
    dragCount = 0;
    dragOver = false;
    if (busy) return;

    const file = e.dataTransfer?.files[0];
    if (!file) return;

    const ext = file.name.toLowerCase().split(".").pop() ?? "";
    const allowed = provider === "claude-ai" ? ["json", "zip"] : ["zip"];
    if (!allowed.includes(ext)) {
      error = `Expected ${allowed.map((s) => "." + s).join(" or ")} file`;
      return;
    }
    selectedFile = file;
    result = null;
    error = null;
  }

  function clearFile() {
    selectedFile = null;
    error = null;
    if (fileInput) fileInput.value = "";
  }

  const refusalLabels: Record<ImportRefusal["reason"], () => string> = {
    diverged: m.import_refusal_diverged,
    shorter_export: m.import_refusal_shorter_export,
    trashed: m.import_refusal_trashed,
    unreadable: m.import_refusal_unreadable,
    transient: m.import_refusal_transient,
  };

  const replaceable = (refusal: ImportRefusal) =>
    refusal.reason === "diverged" || refusal.reason === "shorter_export";

  async function handleImport(replace?: string[]) {
    if (busy || !selectedFile) return;
    importing = true;
    error = null;
    phase = "importing";
    progressStats = null;

    const cb = {
      onProgress: (stats: ImportStats) => {
        progressStats = stats;
      },
      onIndexing: () => {
        phase = "indexing";
      },
    };

    try {
      if (provider === "chatgpt") {
        result = await importChatGPT(selectedFile, cb, replace);
      } else {
        result = await importClaudeAI(selectedFile, cb, replace);
      }
      onimported();
    } catch (e) {
      error = e instanceof Error ? e.message : m.import_failed();
    } finally {
      importing = false;
    }
  }

  function handleClose() {
    if (importing) return;
    selectedFile = null;
    result = null;
    error = null;
    dragOver = false;
    dragCount = 0;
    open = false;
    onclose();
  }

  function handleReset() {
    selectedFile = null;
    result = null;
    error = null;
    signInError = null;
    browserSync.dismiss();
    if (fileInput) fileInput.value = "";
  }
</script>

{#snippet actions()}
  {#if shownResult}
    <Button label={m.import_import_more()} tone="neutral" surface="outline" onclick={handleReset} />
    <Button label={m.import_done()} tone="info" surface="solid" onclick={handleClose} />
  {:else}
    <Button
      label={browserSync.running ? m.import_close_aria() : m.import_cancel()}
      tone="neutral"
      surface="outline"
      disabled={importing}
      onclick={handleClose}
    />
    <Button
      label={m.import_import()}
      tone="info"
      surface="solid"
      disabled={!selectedFile || busy}
      onclick={() => handleImport()}
    />
  {/if}
{/snippet}

{#snippet counts(stats: ImportStats)}
  <div class="result-stats">
    <div class="stat">
      <span class="stat-num new">
        {stats.imported}
      </span>
      <span class="stat-lbl">{m.import_new()}</span>
    </div>
    <div class="stat">
      <span class="stat-num updated">
        {stats.updated}
      </span>
      <span class="stat-lbl">{m.import_updated()}</span>
    </div>
    {#if stats.skipped > 0}
      <div class="stat">
        <span class="stat-num skipped">
          {stats.skipped}
        </span>
        <span class="stat-lbl">{m.import_unchanged()}</span>
      </div>
    {/if}
    {#if stats.errors > 0}
      <div class="stat">
        <span class="stat-num errors">
          {stats.errors}
        </span>
        <span class="stat-lbl">{m.import_errors()}</span>
      </div>
    {/if}
  </div>
{/snippet}

{#if open}
  <Modal
    title={m.import_title()}
    closeLabel={m.import_close()}
    width="460px"
    maxWidth="min(460px, 92vw)"
    closable={!importing}
    closeOnOverlayClick={!importing}
    onclose={handleClose}
    footer={actions}
  >
    {#if shownResult}
      <!-- ── Results ── -->
      <div class="result-view" class:listed={shownResult.refusals?.length}>
        <div class="result-check">
          <FileCheckIcon size="32" strokeWidth="1.5" aria-hidden="true" />
        </div>

        <p class="result-heading">
          {m.import_processed({ count: totalProcessed })}
        </p>

        {@render counts(shownResult)}

        {#if shownResult.refusals?.length}
          <!-- Only a file import keeps the upload to send again; a Sync result can't replace. -->
          {#if result?.refusals?.some(replaceable)}
            <p class="hint refusal-note">{m.import_replace_note()}</p>
          {/if}
          <ul class="refusals">
            {#each shownResult.refusals as refusal, i (i)}
              {@const shown = normalizeMessagePreview(refusal.title)}
              {@const title = shown || refusal.session_id}
              <!-- Two chats can share a title, so the ID tells them apart. -->
              {@const name = shown ? `${shown} (${refusal.session_id})` : title}
              <li>
                <div class="refusal-text">
                  <span class="refusal-title" {title}>{title}</span>
                  {#if shown}
                    <span class="refusal-id">{refusal.session_id}</span>
                  {/if}
                  <span class="refusal-reason">{refusalLabels[refusal.reason]()}</span>
                </div>
                {#if result && replaceable(refusal)}
                  <Button
                    size="sm"
                    label={m.import_replace()}
                    ariaLabel={m.import_replace_aria({ title: name })}
                    tone="neutral"
                    surface="outline"
                    disabled={busy}
                    onclick={() => handleImport([refusal.session_id])}
                  />
                {/if}
              </li>
            {/each}
          </ul>
        {/if}
      </div>
    {:else}
      <!-- ── Provider selector ── -->
      <div class="provider-strip">
        <button
          class="provider-pill"
          class:selected={provider === "claude-ai"}
          onclick={() => selectProvider("claude-ai")}
          disabled={busy}
        >
          <span class="pdot claude"></span>
          <span>Claude.ai</span>
        </button>
        <button
          class="provider-pill"
          class:selected={provider === "chatgpt"}
          onclick={() => selectProvider("chatgpt")}
          disabled={busy}
        >
          <span class="pdot chatgpt"></span>
          <span>ChatGPT</span>
        </button>
      </div>

      {#if canSync}
        <Card
          class="chrome-card"
          level="inset"
          padding="sm"
          title={activeHost ? m.import_claude_desktop_title() : m.import_sync_chrome_title()}
        >
          {#snippet actions()}
            {#if chromeState === "signed-out"}
              <Chip size="xs" tone="warning">{m.import_sync_status_signed_out()}</Chip>
            {:else if chromeState === "extension-update"}
              <Chip size="xs" tone="warning">{m.import_sync_status_update()}</Chip>
            {:else if chromeState === "disconnected"}
              <Chip size="xs" tone="muted">{m.import_sync_status_disconnected()}</Chip>
            {:else if !activeHost && chromeState === "connected"}
              <Chip size="xs" tone="success">{m.import_sync_status_connected()}</Chip>
            {/if}
            {#if browserSync.running}
              <Button
                size="sm"
                label={m.import_sync_stop()}
                tone="neutral"
                surface="outline"
                onclick={() => browserSync.stop()}
              />
            {:else}
              {#if activeHost || chromeState === "signed-out"}
                <Button
                  size="sm"
                  label={m.import_sync_connect()}
                  ariaLabel={
                    activeHost ? undefined : m.import_sync_signed_out({ site: platform.site })
                  }
                  tone={chromeState === "signed-out" ? "info" : "neutral"}
                  surface={chromeState === "signed-out" ? "soft" : "outline"}
                  disabled={busy}
                  onclick={connect}
                />
              {/if}
              {#if needsSetup}
                <Button
                  size="sm"
                  label={m.import_sync_setup()}
                  tone={chromeSetup.folder ? "neutral" : "info"}
                  surface={chromeSetup.folder ? "outline" : "soft"}
                  busy={chromeSetup.running}
                  onclick={setUpChrome}
                />
              {/if}
              <Button
                size="sm"
                label={m.import_sync()}
                tone={
                  chromeState === "signed-out" || (needsSetup && !chromeSetup.folder)
                    ? "neutral"
                    : "info"
                }
                surface={
                  chromeState === "signed-out" || (needsSetup && !chromeSetup.folder)
                    ? "outline"
                    : "soft"
                }
                disabled={syncDisabled}
                onclick={() => sync(syncProvider)}
              />
            {/if}
          {/snippet}
          <div class="chrome-body">
            {#if activeHost}
              <p class="hint">{m.import_claude_desktop_note()}</p>
            {:else if chromeState === "disconnected"}
              <p class="hint">
                {chromeStatus?.launcher_program_missing
                  ? m.import_sync_launcher_missing()
                  : m.import_sync_open_chrome()}
              </p>
            {:else if chromeState === "connected"}
              <p class="hint">{m.import_sync_tab_note({ site: platform.site })}</p>
            {:else if chromeState === "signed-out"}
              <p class="hint">{m.import_sync_signed_out({ site: platform.site })}</p>
            {:else if chromeState === "extension-update" && !chromeSetup.folder}
              <p class="hint">
                {chromeStatus?.launcher_program_missing
                  ? m.import_sync_launcher_missing()
                  : m.import_sync_update_app()}
              </p>
            {/if}
            {#if needsSetup && chromeSetup.folder}
              <div class="chrome-folder">
                <p class="hint">{m.import_sync_extension_folder()}</p>
                <CopyCommand
                  command={chromeSetup.folder}
                  width="fill"
                  ariaLabel={m.import_sync_copy_folder()}
                  copiedLabel={m.common_copied()}
                  failedLabel={m.common_copy_failed()}
                />
              </div>
              <p class="hint">
                {m.import_sync_setup_load({ url: "chrome://extensions" })}
              </p>
            {/if}
            {#if needsSetup && chromeSetup.error}
              <Notice
                tone="error"
                toneLabel={m.import_sync_setup_failed()}
                message={chromeSetup.error}
              />
            {/if}
            {#if syncProvider === "chatgpt"}
              <div class="chatgpt-scope">
                <span class="hint">{m.import_chatgpt_sync_scope()}</span>
                <Typeahead
                  options={scopeOptions}
                  multiple
                  values={selectedScopes}
                  multipleLabel={m.sidebar_selected_count({ countLabel: "{count}" })}
                  fallbackLabel={m.shared_none()}
                  placeholder={m.import_chatgpt_sync_scope()}
                  title={m.import_chatgpt_sync_scope()}
                  emptyLabel={m.shared_no_matching_projects()}
                  disabled={busy || loadingProjects || savingProject}
                  onselect={selectScope}
                />
              </div>
              <form class="chatgpt-project-form" onsubmit={saveProject}>
                <TextInput
                  type="url"
                  block
                  bind:value={projectURL}
                  placeholder={m.import_chatgpt_project_url()}
                  ariaLabel={m.import_chatgpt_project_url()}
                  disabled={busy || loadingProjects || savingProject || savingSelection}
                />
                <div class="chatgpt-project-name">
                  <TextInput
                    block
                    bind:value={projectName}
                    placeholder={m.import_chatgpt_project_name()}
                    ariaLabel={m.import_chatgpt_project_name()}
                    disabled={busy || loadingProjects || savingProject || savingSelection}
                  />
                  <Button
                    type="submit"
                    size="sm"
                    label={m.import_chatgpt_save_project()}
                    tone="neutral"
                    surface="outline"
                    disabled={
                      busy ||
                      loadingProjects ||
                      savingProject ||
                      savingSelection ||
                      !projectURL.trim()
                    }
                  />
                </div>
              </form>
              {#if savedProjects.length > 0}
                <ul class="chatgpt-saved-projects">
                  {#each savedProjects as project (project.id)}
                    <li>
                      <span title={project.url}>{project.name}</span>
                      <IconButton
                        size="sm"
                        ariaLabel={m.import_chatgpt_remove_project({ name: project.name })}
                        disabled={busy || loadingProjects || savingProject || savingSelection}
                        onclick={() => void removeProject(project.id)}
                      >
                        <XIcon size="12" strokeWidth="2" aria-hidden="true" />
                      </IconButton>
                    </li>
                  {/each}
                </ul>
              {/if}
              {#if projectError}
                <Notice
                  tone="error"
                  toneLabel={m.import_chatgpt_projects_error()}
                  message={projectError}
                />
              {/if}
            {/if}
            {#if browserSync.error}
              <Notice
                tone="error"
                toneLabel={m.import_sync_failed()}
                message={browserSync.error}
                actionLabel={m.shared_retry()}
                onaction={() => sync(browserSync.provider)}
              />
            {/if}
            {#if signInError}
              <Notice
                tone="error"
                toneLabel={m.import_sync_sign_in_failed()}
                message={signInError}
              />
            {/if}
            {#if
              !browserSync.running &&
              browserSync.progress &&
              (browserSync.error || browserSync.flag)
            }
              {@const p = browserSync.progress}
              <p class="hint">
                {m.import_processed({ count: p.imported + p.updated + p.skipped })}
              </p>
              {@render counts(p)}
            {/if}
          </div>
        </Card>
      {:else if isRemoteConnection() || chromeRefused}
        <Notice
          tone="info"
          message={
            isRemoteConnection()
              ? m.import_sync_remote_unavailable()
              : m.import_sync_server_unavailable()
          }
        />
      {/if}

      {#if !browserSync.running}
        <p class="hint">
          {#if provider === "claude-ai"}
            {m.import_hint_claude({ json: "conversations.json", zip: ".zip" })}
          {:else}
            {m.import_hint_chatgpt({ zip: ".zip" })}
          {/if}
        </p>
      {/if}

      <!-- ── Drop zone ── -->
      {#if busy}
        <div class="zone zone-importing">
          <Spinner />
          {#if !browserSync.running && phase === "indexing"}
            <span class="importing-label">
              {m.import_rebuilding_index()}
            </span>
          {:else if shownProgress}
            {@const n =
              shownProgress.imported +
              shownProgress.updated +
              shownProgress.skipped +
              shownProgress.errors}
            <span class="importing-label">
              {m.import_processing_progress({ count: n })}
            </span>
          {:else}
            <span class="importing-label">
              {browserSync.running ? m.import_sync_syncing() : m.import_importing()}
            </span>
          {/if}
          {#if browserSync.running}
            <span class="importing-label">{m.import_sync_background()}</span>
          {/if}
        </div>
      {:else if selectedFile}
        <div class="zone zone-file">
          <div class="file-row">
            <FileIcon class="file-icon" size="20" strokeWidth="1.6" aria-hidden="true" />
            <div class="file-meta">
              <span class="file-name">
                {selectedFile.name}
              </span>
              <span class="file-size">
                {fileSize}
              </span>
            </div>
            <button
              class="file-clear"
              onclick={clearFile}
              title={m.import_remove_file()}
              aria-label={m.import_remove_file()}
            >
              <FileXIcon size="14" strokeWidth="1.8" aria-hidden="true" />
            </button>
          </div>
        </div>
      {:else}
        <div
          class="zone zone-empty"
          class:drag-over={dragOver}
          role="button"
          tabindex="0"
          ondragenter={handleDragEnter}
          ondragover={handleDragOver}
          ondragleave={handleDragLeave}
          ondrop={handleDrop}
          onclick={() => fileInput?.click()}
          onkeydown={(e) => {
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              fileInput?.click();
            }
          }}
        >
          <UploadIcon class="upload-icon" size="28" strokeWidth="1.5" aria-hidden="true" />
          <span class="drop-label">
            {m.import_drop_here()}
          </span>
          <span class="drop-sub">
            {m.import_or_browse()}
          </span>
        </div>
      {/if}

      <input
        bind:this={fileInput}
        type="file"
        accept={accepted}
        onchange={handleFileChange}
        class="kit-sr-only"
      />
    {/if}

    {#if error}
      <div class="import-error">
        <TriangleAlertIcon size="14" strokeWidth="1.8" aria-hidden="true" />
        <span>{error}</span>
      </div>
    {/if}
  </Modal>
{/if}

<style>
  :global(.chrome-card) {
    margin-bottom: 12px;
  }

  .chrome-body {
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
  }

  .chrome-body .hint {
    margin-bottom: 0;
  }

  .chrome-folder {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }

  /* A folder path wraps flush left, without a command's hanging indent. */
  .chrome-folder :global(.kit-copy-command__text),
  .chrome-folder :global(.kit-copy-command__text span.first) {
    width: auto;
    padding-left: 0;
    text-indent: 0;
  }

  /* On a phone, the status stays beside the title and the buttons wrap
   * together onto the next row, left-aligned with the title. */
  @media (max-width: 640px) {
    :global(.chrome-card .kit-card__actions) {
      display: contents;
    }
  }

  .chatgpt-scope {
    display: grid;
    grid-template-columns: auto minmax(0, 1fr);
    align-items: center;
    gap: var(--space-4);
  }

  .chatgpt-project-form {
    display: grid;
    gap: var(--space-2);
  }

  .chatgpt-project-name {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    gap: var(--space-2);
  }

  .chatgpt-saved-projects {
    display: grid;
    gap: var(--space-1);
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .chatgpt-saved-projects li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    min-width: 0;
  }

  .chatgpt-saved-projects span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* ── Provider strip ── */
  .provider-strip {
    display: flex;
    gap: 1px;
    background: var(--border-default);
    border-radius: var(--radius-md);
    overflow: hidden;
    margin-bottom: 12px;
  }

  .provider-pill {
    flex: 1;
    display: flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-4);
    height: 34px;
    font-size: 12px;
    font-weight: 500;
    color: var(--text-muted);
    background: var(--bg-surface);
    transition:
      color 0.12s,
      background 0.12s;
  }

  .provider-pill:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-secondary);
  }

  .provider-pill.selected {
    color: var(--text-primary);
    font-weight: 600;
  }

  .pdot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    opacity: 0.35;
    transition: opacity 0.15s;
  }

  .provider-pill.selected .pdot {
    opacity: 1;
  }

  .pdot.claude {
    background: var(--accent-coral);
  }

  .pdot.chatgpt {
    background: var(--accent-green);
  }

  /* ── Hint ── */
  .hint {
    font-size: 12px;
    color: var(--text-muted);
    margin-bottom: 12px;
    line-height: 1.5;
  }

  .hint :global(code) {
    font-family: var(--font-mono);
    font-size: 11px;
    background: var(--bg-inset);
    padding: 1px 5px;
    border-radius: var(--radius-sm);
    color: var(--text-secondary);
  }

  /* ── Drop zone (shared) ── */
  .zone {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 6px;
    border-radius: var(--radius-lg);
    transition:
      border-color 0.15s,
      background 0.15s,
      box-shadow 0.15s;
  }

  /* Empty: dashed border, invites interaction */
  .zone-empty {
    min-height: 140px;
    padding: 24px;
    border: 2px dashed var(--border-default);
    cursor: pointer;
    box-shadow: inset 0 1px 3px color-mix(in srgb, var(--overlay-bg) 10%, transparent);
  }

  .zone-empty:hover {
    border-color: var(--text-muted);
    background: var(--bg-surface-hover);
  }

  .zone-empty:focus-visible {
    outline: 2px solid var(--accent-blue);
    outline-offset: 2px;
  }

  .zone-empty.drag-over {
    border-color: var(--accent-blue);
    border-style: solid;
    background: color-mix(in srgb, var(--accent-blue) 6%, transparent);
    box-shadow: 0 0 0 3px color-mix(in srgb, var(--accent-blue) 12%, transparent);
  }

  .zone-empty.drag-over :global(.upload-icon) {
    color: var(--accent-blue);
    animation: icon-lift 0.35s ease-out;
  }

  @keyframes icon-lift {
    0% {
      transform: translateY(0);
    }
    50% {
      transform: translateY(-3px);
    }
    100% {
      transform: translateY(0);
    }
  }

  :global(.upload-icon) {
    color: var(--text-muted);
    margin-bottom: 2px;
    transition: color 0.15s;
  }

  .drop-label {
    font-size: 13px;
    font-weight: 500;
    color: var(--text-secondary);
  }

  .drop-sub {
    font-size: 11px;
    color: var(--text-muted);
  }

  /* File selected */
  .zone-file {
    border: 1px solid var(--border-default);
    background: var(--bg-inset);
    padding: 12px 16px;
  }

  .file-row {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    width: 100%;
  }

  :global(.file-icon) {
    color: var(--text-muted);
    flex-shrink: 0;
  }

  .file-meta {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 1px;
  }

  .file-name {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-primary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .file-size {
    font-size: 11px;
    color: var(--text-muted);
  }

  .file-clear {
    width: 24px;
    height: 24px;
    display: flex;
    align-items: center;
    justify-content: center;
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    flex-shrink: 0;
    transition:
      background 0.08s,
      color 0.08s;
  }

  .file-clear:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }

  /* Importing state */
  .zone-importing {
    min-height: 140px;
    padding: 24px;
    border: 1px solid var(--border-muted);
    background: var(--bg-inset);
  }

  .importing-label {
    font-size: 12px;
    color: var(--text-muted);
    margin-top: 4px;
  }

  /* ── Error ── */
  .import-error {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    padding: 8px 12px;
    border: 1px solid var(--accent-red);
    border-radius: var(--radius-sm);
    font-size: 12px;
    color: var(--accent-red);
    margin-top: 12px;
    word-break: break-word;
  }

  .import-error :global(svg) {
    flex-shrink: 0;
    margin-top: 1px;
  }

  /* ── Result view ── */
  .result-view {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 8px;
    padding: 8px 0 4px;
  }

  .result-check {
    color: var(--accent-green);
    margin-bottom: 2px;
    animation: check-pop 0.35s ease-out;
  }

  @keyframes check-pop {
    0% {
      opacity: 0;
      transform: scale(0.6);
    }
    60% {
      transform: scale(1.08);
    }
    100% {
      opacity: 1;
      transform: scale(1);
    }
  }

  .result-heading {
    font-size: 14px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .result-stats {
    display: flex;
    gap: 12px;
    margin: 8px 0 4px;
  }

  /* With a list below, the counts share its edges. */
  .result-view.listed {
    padding-bottom: 0;
  }

  .listed .result-stats {
    align-self: stretch;
    display: grid;
    grid-auto-flow: column;
    grid-auto-columns: 1fr;
    gap: var(--space-4);
  }

  /* A long translated label widens its column instead of spilling out. */
  .listed .stat {
    min-width: auto;
    padding-inline: var(--space-2);
    text-align: center;
  }

  /* Four columns are narrow on a phone. */
  @media (max-width: 640px) {
    .listed .result-stats {
      gap: var(--space-2);
    }

    .listed .stat-lbl {
      letter-spacing: 0;
    }
  }

  .refusal-note {
    align-self: stretch;
    margin: var(--space-5) 0 0;
  }

  .refusals {
    align-self: stretch;
    max-height: 240px;
    overflow-y: auto;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .refusals li {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    padding: var(--space-4) 0;
    border-top: 1px solid var(--border-muted);
  }

  .refusals li:last-child {
    padding-bottom: 0;
  }

  .refusal-text {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
  }

  .refusal-title {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-primary);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .refusal-id {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--text-muted);
    overflow-wrap: anywhere;
  }

  .refusal-reason {
    font-size: 11px;
    color: var(--text-muted);
  }

  .stat {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 2px;
    min-width: 56px;
    padding: 8px 14px;
    background: var(--bg-inset);
    border-radius: var(--radius-md);
    animation: stat-up 0.3s ease-out backwards;
  }

  .stat:nth-child(1) {
    animation-delay: 0.05s;
  }

  .stat:nth-child(2) {
    animation-delay: 0.12s;
  }

  .stat:nth-child(3) {
    animation-delay: 0.19s;
  }

  .stat:nth-child(4) {
    animation-delay: 0.26s;
  }

  @keyframes stat-up {
    from {
      opacity: 0;
      transform: translateY(6px);
    }
  }

  .stat-num {
    font-size: 18px;
    font-weight: 700;
    font-variant-numeric: tabular-nums;
  }

  .stat-num.new {
    color: var(--accent-green);
  }

  .stat-num.updated {
    color: var(--accent-blue);
  }

  .stat-num.skipped {
    color: var(--accent-amber);
  }

  .stat-num.errors {
    color: var(--accent-red);
  }

  .stat-lbl {
    font-size: 10px;
    font-weight: 500;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.04em;
  }
</style>
