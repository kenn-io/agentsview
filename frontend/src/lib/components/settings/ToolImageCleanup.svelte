<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import {
    Button,
    Modal,
    SegmentedControl,
    TableHeaderCell,
    TableSort,
    TextInput,
  } from "@kenn-io/kit-ui";
  import { onDestroy } from "svelte";
  import { getLocale, m } from "../../i18n/index.js";
  import { DataService } from "../../api/generated/index";
  import type { DbCompactResult, DbStripImagesReport } from "../../api/generated/index";
  import { ApiError, isAbortError, isRemoteConnection } from "../../api/runtime.js";
  import { LatestRead } from "../../utils/latest-read.js";
  import { settings } from "../../stores/settings.svelte.js";

  type Mode = "move" | "remove";

  let mode = $state<Mode>("remove");
  let phase = $state<
    "idle" | "previewing" | "previewed" | "confirming" | "applying" | "applied" | "failed"
  >("idle");
  let projectFilter = $state("");
  let beforeFilter = $state("");
  let frozenFilter = $state<{ project: string; before: string } | null>(null);
  let preview = $state<DbStripImagesReport | null>(null);
  let applied = $state<{ mode: Mode; report: DbStripImagesReport } | null>(null);
  let errorText = $state("");
  let mayHavePartiallyApplied = $state(false);
  let unavailableReason = $state<string | null>(null);
  let compactPhase = $state<"idle" | "compacting" | "compacted" | "failed">("idle");
  let compacted = $state<DbCompactResult | null>(null);
  let compactError = $state("");
  const sort = new TableSort<NonNullable<DbStripImagesReport["projects"]>[number]>({
    project: (row) => row.project || m.shared_none(),
    sessions: { value: (row) => row.sessions, firstDirection: "desc" },
    payloads: { value: (row) => row.payloads, firstDirection: "desc" },
    stored: { value: (row) => row.stored_bytes, firstDirection: "desc" },
    decoded: { value: (row) => row.decoded_bytes, firstDirection: "desc" },
  });
  const previewRead = new LatestRead();
  let disposed = false;

  // Moving, removing, and compacting all rewrite the local archive file, so a
  // window that cannot write to one gets no actions at all.
  const writable = $derived(!settings.readOnly && !isRemoteConnection());

  const MODE_OPTIONS: { value: Mode; label: string }[] = $derived([
    { value: "move", label: m.settings_image_cleanup_mode_move() },
    { value: "remove", label: m.settings_image_cleanup_mode_remove() },
  ]);

  onDestroy(() => {
    disposed = true;
    previewRead.cancel();
  });

  function formatBytes(value: number): string {
    const thresholds = [1 << 30, 1 << 20, 1 << 10, 1] as const;
    const units = ["gigabyte", "megabyte", "kilobyte", "byte"] as const;
    for (let i = 0; i < thresholds.length; i++) {
      const threshold = thresholds[i];
      if (threshold !== undefined && value >= threshold) {
        return new Intl.NumberFormat(getLocale(), {
          style: "unit",
          unit: units[i]!,
          unitDisplay: threshold === 1 ? "long" : "short",
          maximumFractionDigits: 1,
        }).format(value / threshold);
      }
    }
    return new Intl.NumberFormat(getLocale(), {
      style: "unit",
      unit: "byte",
      unitDisplay: "long",
      maximumFractionDigits: 0,
    }).format(0);
  }

  // A 403 or 501 means the server will not run archive maintenance for this
  // window; returns the line to show, or null for any other error.
  function deniedReason(e: unknown): string | null {
    if (!(e instanceof ApiError)) return null;
    // The archive is local; the request reached the server through a proxy
    // or forwarded port, so name that rather than the remote-backend case.
    if (e.status === 403) return m.settings_image_cleanup_proxy_denied();
    if (e.status === 501) return m.settings_image_cleanup_unavailable();
    return null;
  }

  function onFilterInput() {
    // A rewrite in flight owns the frozen filter it was confirmed with, so an
    // edit must not reopen the panel underneath it.
    if (phase === "applying") return;
    // Drop any preview still in flight, or its late response would become the
    // accepted report for a selection the user has since changed.
    previewRead.cancel();
    preview = null;
    errorText = "";
    mayHavePartiallyApplied = false;
    if (phase !== "idle") phase = "idle";
  }

  function onModeChange(value: string) {
    if ((value !== "move" && value !== "remove") || value === mode) return;
    if (phase === "applying" || phase === "confirming") return;
    mode = value;
    onFilterInput();
  }

  async function runPreview() {
    if (previewBusy || compactPhase === "compacting") return;
    phase = "previewing";
    unavailableReason = null;
    errorText = "";
    mayHavePartiallyApplied = false;
    const signal = previewRead.begin();
    const filter = { project: projectFilter, before: beforeFilter };
    try {
      const report =
        mode === "move"
          ? await DataService.postApiV1DataMigrateImagesPreview(filter, { signal })
          : await DataService.postApiV1DataStripImagesPreview(filter, { signal });
      if (disposed || !previewRead.isCurrent(signal)) return;
      preview = report;
      phase = "previewed";
    } catch (e) {
      if (disposed || isAbortError(e) || !previewRead.isCurrent(signal)) return;
      const denied = deniedReason(e);
      if (denied !== null) {
        unavailableReason = denied;
        phase = "idle";
      } else {
        errorText =
          e instanceof ApiError && e.message
            ? e.message
            : m.settings_image_cleanup_preview_failed();
        phase = "failed";
      }
    } finally {
      previewRead.finish(signal);
    }
  }

  function requestApply() {
    frozenFilter = { project: projectFilter, before: beforeFilter };
    // Moving keeps every image, so it runs straight from the preview; removal
    // cannot be undone and asks first.
    if (mode === "move") void apply();
    else phase = "confirming";
  }

  function cancelConfirm() {
    phase = "previewed";
  }

  async function apply() {
    if (!frozenFilter) return;
    const applyMode = mode;
    const body = { project: frozenFilter.project, before: frozenFilter.before, confirmed: true };
    phase = "applying";
    errorText = "";
    mayHavePartiallyApplied = false;
    // Moving or removing images changes the archive's contents, so an earlier
    // compact result or error no longer describes the current archive.
    compactPhase = "idle";
    try {
      const report =
        applyMode === "move"
          ? await DataService.postApiV1DataMigrateImages(body, undefined)
          : await DataService.postApiV1DataStripImages(body, undefined);
      if (disposed) return;
      applied = { mode: applyMode, report };
      phase = "applied";
    } catch (e) {
      if (disposed || isAbortError(e)) return;
      const denied = deniedReason(e);
      if (denied !== null) {
        unavailableReason = denied;
        preview = null;
        phase = "idle";
      } else if (e instanceof ApiError && e.status === 409) {
        errorText = m.settings_image_cleanup_busy();
        phase = "previewed";
      } else if (e instanceof ApiError && e.status === 503) {
        // A closed writer during shutdown or a maintenance pass is transient
        // and carries its own Retry-After message; nothing was rewritten.
        errorText = e.message || m.settings_image_cleanup_busy();
        phase = "previewed";
      } else {
        mayHavePartiallyApplied = true;
        errorText = e instanceof ApiError && e.message ? e.message : "";
        preview = null;
        phase = "failed";
      }
    }
  }

  async function runCompact() {
    if (compactPhase === "compacting" || previewBusy) return;
    compactPhase = "compacting";
    compactError = "";
    try {
      const response = await DataService.postApiV1DataCompact({});
      const result: DbCompactResult = await response.json();
      if (disposed) return;
      compacted = result;
      compactPhase = "compacted";
    } catch (e) {
      if (disposed || isAbortError(e)) return;
      const denied = deniedReason(e);
      if (denied !== null) compactError = denied;
      else if (e instanceof ApiError && e.status === 409)
        compactError = m.settings_image_cleanup_busy();
      else
        compactError =
          e instanceof ApiError && e.message
            ? e.message
            : m.settings_image_cleanup_compact_failed();
      compactPhase = "failed";
    }
  }

  const previewBusy = $derived(
    phase === "previewing" || phase === "applying" || phase === "confirming",
  );
  const canApply = $derived(phase === "previewed" && preview !== null && preview.payloads > 0);
  const compactBusy = $derived(compactPhase === "compacting");
</script>

{#if !writable}
  <p class="msg muted unavailable">{m.settings_image_cleanup_needs_local()}</p>
{:else}
  <div class="tool-image-cleanup">
    <div class="setting-row option-row">
      <span class="setting-label">{m.settings_images_stored()}</span>
      <div class="cleanup-choice">
        <SegmentedControl
          options={MODE_OPTIONS}
          value={mode}
          ariaLabel={m.settings_images_stored()}
          disabled={phase === "applying" || compactBusy}
          onchange={onModeChange}
        />
        <p class="intro">{m.settings_image_cleanup_intro()}</p>
      </div>
    </div>

    <div class="filter-rows">
      <div class="setting-row">
        <label class="setting-label" for="tic-project">
          {m.settings_image_cleanup_project_label()}
        </label>
        <TextInput
          id="tic-project"
          placeholder={m.settings_image_cleanup_project_placeholder()}
          bind:value={projectFilter}
          disabled={phase === "applying"}
          oninput={onFilterInput}
        />
      </div>
      <div class="setting-row">
        <label class="setting-label" for="tic-before">
          {m.settings_image_cleanup_before_label()}
        </label>
        <TextInput
          id="tic-before"
          placeholder={m.settings_image_cleanup_before_placeholder()}
          bind:value={beforeFilter}
          disabled={phase === "applying"}
          oninput={onFilterInput}
        />
      </div>
    </div>

    <div class="action-row control-offset">
      <Button onclick={runPreview} disabled={previewBusy || compactBusy}>
        {phase === "previewing"
          ? m.settings_image_cleanup_previewing()
          : m.settings_image_cleanup_preview()}
      </Button>
    </div>

    {#if unavailableReason !== null}
      <p class="msg muted">{unavailableReason}</p>
    {/if}

    {#if errorText || mayHavePartiallyApplied}
      <p class="msg error" role="alert">
        {#if errorText}{errorText}{/if}
        {#if mayHavePartiallyApplied}
          {errorText ? " " : ""}{m.settings_image_cleanup_apply_failed()}
        {/if}
      </p>
    {/if}

    {#if
      preview !== null && (phase === "previewed" || phase === "confirming" || phase === "applying")
    }
      {#if preview.payloads === 0}
        <!-- The move preview counts only the formats the asset store accepts. -->
        <p class="msg muted">
          {mode === "move"
            ? m.settings_image_cleanup_move_empty()
            : m.settings_image_cleanup_empty()}
        </p>
      {:else}
        <div class="status-grid">
          <span class="row-label">{m.settings_image_cleanup_column_sessions()}</span>
          <span class="row-value">
            {m.settings_image_cleanup_sessions({
              count: preview.sessions,
              countLabel: formatCount(preview.sessions),
            })}
          </span>
          <span class="row-label">{m.settings_image_cleanup_column_payloads()}</span>
          <span class="row-value">
            {m.settings_image_cleanup_payloads({
              count: Number(preview.payloads),
              countLabel: formatCount(Number(preview.payloads)),
            })}
          </span>
          <span class="row-label">{m.settings_image_cleanup_column_stored()}</span>
          <span class="row-value">{formatBytes(Number(preview.stored_bytes))}</span>
          <span class="row-label">{m.settings_image_cleanup_column_decoded()}</span>
          <span class="row-value">{formatBytes(Number(preview.decoded_bytes))}</span>
        </div>

        {#if preview.projects && preview.projects.length > 0}
          <div class="by-project">
            <p class="subsection-title" id="tic-by-project">
              {m.settings_image_cleanup_by_project()}
            </p>
            <!-- Narrow panels scroll the table sideways here instead of
               pushing the whole settings panel wider. -->
            <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
            <div class="table-scroll" role="region" aria-labelledby="tic-by-project" tabindex="0">
              <table class="project-table">
                <thead>
                  <tr>
                    <TableHeaderCell
                      label={m.settings_image_cleanup_column_project()}
                      {sort}
                      column="project"
                    />
                    <TableHeaderCell
                      label={m.settings_image_cleanup_column_sessions()}
                      {sort}
                      column="sessions"
                      numeric
                    />
                    <TableHeaderCell
                      label={m.settings_image_cleanup_column_payloads()}
                      {sort}
                      column="payloads"
                      numeric
                    />
                    <TableHeaderCell
                      label={m.settings_image_cleanup_column_stored()}
                      {sort}
                      column="stored"
                      numeric
                    />
                    <TableHeaderCell
                      label={m.settings_image_cleanup_column_decoded()}
                      {sort}
                      column="decoded"
                      numeric
                    />
                  </tr>
                </thead>
                <tbody>
                  {#each sort.sort(preview.projects) as proj (proj.project)}
                    <tr>
                      <td class="project-name">{proj.project || m.shared_none()}</td>
                      <td>{formatCount(proj.sessions)}</td>
                      <td>{formatCount(Number(proj.payloads))}</td>
                      <td>{formatBytes(Number(proj.stored_bytes))}</td>
                      <td>{formatBytes(Number(proj.decoded_bytes))}</td>
                    </tr>
                  {/each}
                </tbody>
              </table>
            </div>
          </div>
        {/if}

        <p class="compact-note muted">{m.settings_image_cleanup_compact_note()}</p>

        <div class="apply-row">
          <Button
            tone={mode === "move" ? "neutral" : "danger"}
            surface="solid"
            disabled={!canApply || compactBusy}
            onclick={requestApply}
          >
            {#if mode === "move"}
              {phase === "applying"
                ? m.settings_image_cleanup_moving()
                : m.settings_image_cleanup_move()}
            {:else}
              {phase === "applying"
                ? m.settings_image_cleanup_applying()
                : m.settings_image_cleanup_apply()}
            {/if}
          </Button>
        </div>
      {/if}
    {/if}

    {#if phase === "applied" && applied !== null}
      <div class="applied-summary control-offset">
        <p class="applied-text">
          {#if applied.mode === "move"}
            {m.settings_image_cleanup_moved({
              payloads: applied.report.payloads,
              payloadsLabel: formatCount(applied.report.payloads),
              sessions: applied.report.changed,
              sessionsLabel: formatCount(applied.report.changed),
            })}
          {:else}
            {m.settings_image_cleanup_applied()}
            {" "}
            {m.settings_image_cleanup_changed({
              count: applied.report.changed,
              countLabel: formatCount(applied.report.changed),
            })}
          {/if}
        </p>
      </div>
    {/if}

    <div class="setting-row compact-row">
      <span class="setting-label">{m.settings_image_cleanup_compact_label()}</span>
      <div class="compact-stack">
        <Button onclick={runCompact} disabled={compactBusy || previewBusy}>
          {compactBusy ? m.settings_image_cleanup_compacting() : m.settings_image_cleanup_compact()}
        </Button>
        {#if compactPhase === "compacted" && compacted !== null}
          <p class="msg" role="status">
            {compacted.reclaimed_bytes > 0
              ? m.settings_image_cleanup_compacted({
                  size: formatBytes(Number(compacted.reclaimed_bytes)),
                })
              : m.settings_image_cleanup_compacted_none()}
          </p>
        {:else if compactPhase === "failed" && compactError}
          <p class="msg error" role="alert">{compactError}</p>
        {/if}
      </div>
    </div>
  </div>
{/if}

{#if phase === "confirming"}
  {#snippet confirmActions()}
    <Button label={m.settings_image_cleanup_cancel()} onclick={cancelConfirm} />
    <Button
      label={m.settings_image_cleanup_confirm_action()}
      tone="danger"
      surface="solid"
      onclick={apply}
    />
  {/snippet}
  <Modal
    title={m.settings_image_cleanup_confirm_title()}
    closeLabel={m.settings_image_cleanup_confirm_close()}
    tone="danger"
    width="440px"
    onclose={cancelConfirm}
    footer={confirmActions}
  >
    {#if frozenFilter}
      <dl class="confirm-filter">
        <dt>{m.settings_image_cleanup_project_label()}</dt>
        <dd>{frozenFilter.project || m.settings_image_cleanup_project_placeholder()}</dd>
        <dt>{m.settings_image_cleanup_before_label()}</dt>
        <dd>{frozenFilter.before || m.shared_none()}</dd>
      </dl>
    {/if}
    <p class="confirm-scope">{m.settings_image_cleanup_confirm_scope()}</p>
    <p class="confirm-body">{m.settings_image_cleanup_confirm_body()}</p>
    <p class="confirm-compact muted">{m.settings_image_cleanup_compact_note()}</p>
  </Modal>
{/if}

<style>
  .tool-image-cleanup {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
  }

  .intro {
    font-size: 12px;
    color: var(--text-secondary);
    margin: 0;
  }

  .cleanup-choice {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
    min-width: 0;
  }

  /* Filter rows use the shared settings grid from SettingsPage, so the
     inputs start on the same control column as every other panel. */
  .filter-rows {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
  }

  .setting-label {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-secondary);
  }

  /* The Preview action starts on the control column's edge. */
  .control-offset {
    padding-left: calc(var(--setting-label-width, 222px) + 12px);
  }

  @media (max-width: 640px) {
    .control-offset {
      padding-left: 0;
    }
  }

  .action-row {
    display: flex;
    gap: 8px;
    align-items: center;
  }

  .msg {
    font-size: 11px;
    color: var(--text-primary);
    margin: 0;
  }

  .msg.muted {
    color: var(--text-muted);
  }

  .msg.error {
    color: var(--accent-red, #ef4444);
  }

  .status-grid {
    display: grid;
    /* Same label column as the other settings rows. */
    grid-template-columns: var(--setting-label-width, 222px) minmax(0, 1fr);
    column-gap: 12px;
    row-gap: 6px;
    align-items: start;
  }

  /* Phones: the four short labels keep their own width, so values sit one
     gap after them instead of past a 222px column. Long translations wrap
     within half the row. */
  @media (max-width: 640px) {
    .status-grid {
      grid-template-columns: fit-content(50%) minmax(0, 1fr);
      column-gap: var(--space-6);
    }

    .row-label {
      overflow-wrap: anywhere;
    }
  }

  .row-label {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-secondary);
  }

  .row-value {
    font-size: 12px;
    color: var(--text-primary);
  }

  .by-project {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .subsection-title {
    margin: 0;
    font-size: 12px;
    font-weight: 600;
    color: var(--text-secondary);
  }

  .table-scroll {
    overflow-x: auto;
    max-width: 100%;
  }

  .project-table {
    font-size: 11px;
    border-collapse: collapse;
    width: 100%;
    min-width: 0;
  }

  .project-table :global(th),
  .project-table td {
    padding: 4px 8px;
    text-align: left;
    border-bottom: 1px solid var(--border-muted);
    white-space: nowrap;
  }

  .project-table :global(th) {
    font-weight: 600;
    color: var(--text-secondary);
    background: var(--bg-inset);
  }

  .project-table td {
    color: var(--text-primary);
  }

  .project-table :global(th.kit-th--numeric),
  .project-table td:not(:first-child) {
    text-align: right;
  }

  .project-name {
    font-family: var(--font-mono, monospace);
    max-width: 200px;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .compact-note {
    font-size: 11px;
    color: var(--text-muted);
    margin: 0;
  }

  /* The label sits level with the button, not centred on the result line
     below it. */
  .compact-row > .setting-label,
  .compact-stack {
    align-self: baseline;
  }

  .compact-stack {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
    min-width: 0;
  }

  .apply-row {
    display: flex;
    gap: 8px;
  }

  .applied-summary {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .applied-text {
    font-size: 12px;
    color: var(--text-primary);
    margin: 0;
  }

  .confirm-scope {
    font-size: 12px;
    color: var(--text-secondary);
    margin: 0 0 8px;
  }

  .confirm-body {
    font-size: 12px;
    color: var(--text-primary);
    margin: 0;
  }

  .confirm-filter {
    display: grid;
    grid-template-columns: auto 1fr;
    gap: 2px 12px;
    font-size: 12px;
    margin: 0 0 8px;
  }

  .confirm-filter dt {
    color: var(--text-secondary);
  }

  .confirm-filter dd {
    color: var(--text-primary);
    margin: 0;
    overflow-wrap: anywhere;
  }

  .confirm-compact {
    font-size: 11px;
    color: var(--text-secondary);
    margin: 8px 0 0;
  }
</style>
