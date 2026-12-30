<script lang="ts">
  import LoadError from "../shared/LoadError.svelte";
  import { usage } from "../../stores/usage.svelte.js";
  import type { AttributionView, GroupBy } from "../../stores/usagePreferences.js";
  import { tick } from "svelte";
  import { Button, overlayScrollbars } from "@kenn-io/kit-ui";
  import { seriesSwatchBackground, type SeriesStyle } from "@kenn-io/kit-ui/utils/palette";
  import { shortenId } from "../../utils/shortId.js";
  import { branchFilterToken, branchLabel } from "../../branchFilters.js";
  import Treemap from "./Treemap.svelte";
  import { TREEMAP_SCALES, type TreemapScale } from "./treemapScale.js";
  import { m } from "../../i18n/index.js";
  import { formatMoney, moneyFromMicrodollars } from "../../money.js";
  import { formatCount } from "../../utils/format.js";
  import { sumSelectedTokens } from "../../stores/usageTokenTypes.js";
  import type { DbTopSessionEntry } from "../../api/generated/index.js";

  interface Props {
    styleMap: ReadonlyMap<string, SeriesStyle>;
    /** Most rows Branch grouping shows, counting the Other row. */
    branchRowLimit?: number;
  }

  let { styleMap, branchRowLimit = 200 }: Props = $props();

  const MUTED_STYLE: SeriesStyle = {
    color: "var(--text-muted)",
    fill: "solid",
    dash: "solid",
    marker: "circle",
  };

  function fmtPct(v: number, total: number): string {
    if (total <= 0) return "";
    return `${((v / total) * 100).toFixed(1)}%`;
  }

  const groupBy = $derived(usage.toggles.attribution.groupBy);
  const hasSelection = $derived(usage.hasSelection(groupBy));
  const view = $derived(usage.toggles.attribution.view);
  const tileScale = $derived(usage.toggles.attribution.tileScale);
  const isTokenMode = $derived(usage.mode === "token");
  const noBranchLabel = $derived(m.shared_no_branch());
  const UNATTRIBUTED_ID = "__unattributed__";
  const OTHER_ID = "__attribution_other__";

  interface Row {
    id: string;
    label: string;
    value: number;
    style: SeriesStyle;
    swatch: string;
    pct: number;
    // Shown in place of the amount, with no share or bar.
    placeholder?: string;
    selectable: boolean;
  }

  let panel: HTMLElement;

  const zoomedProject = $derived(usage.zoomedProject);

  function zoomRowId(row: { groupKey?: string; machine?: string; sessionId: string }): string {
    return row.groupKey
      ? `group:${JSON.stringify([row.groupKey, row.machine ?? ""])}`
      : row.sessionId
        ? `session:${row.sessionId}`
        : "remainder";
  }

  function zoomRowText(
    row: DbTopSessionEntry,
    rows: DbTopSessionEntry[],
  ): { label: string; title: string } {
    const name = (item: DbTopSessionEntry) =>
      item.groupKey
        ? item.groupLabel || item.groupKey
        : item.sessionId
          ? item.displayName
          : m.shared_other();
    const key = (item: DbTopSessionEntry) => item.groupKey || item.sessionId;
    // Cron keys are "<job ID>:<home hash>"; job IDs never contain a colon.
    const job = (item: DbTopSessionEntry) =>
      item.groupKey ? item.groupKey.split(":")[0]! : item.sessionId;
    const home = (item: DbTopSessionEntry) =>
      item.groupKey ? item.groupKey.slice(job(item).length + 1) : "";
    const peers = rows.filter((other) => name(other) === name(row));
    const jobs = peers.map(job);
    const homes = peers.filter((other) => job(other) === job(row)).map(home);
    const machines = peers
      .filter((other) => key(other) === key(row))
      .map((other) => other.machine ?? "");
    const label = [name(row)];
    if (jobs.some((other) => other !== job(row))) label.push(shortenId(job(row), jobs));
    if (new Set(homes).size > 1) label.push(shortenId(home(row), homes));
    if (machines.length > 1) label.push(shortenId(row.machine ?? "", machines));
    return {
      label: label.filter(Boolean).join(" · "),
      title: [name(row), job(row) === name(row) ? "" : job(row), row.machine]
        .filter(Boolean)
        .join(" · "),
    };
  }

  function handleBackKey(event: KeyboardEvent) {
    if (event.defaultPrevented) return;
    const target = event.target as HTMLElement;
    if (
      !zoomedProject ||
      !panel.contains(document.activeElement) ||
      target.closest("input, textarea, select, [contenteditable]")
    )
      return;
    if (event.key === "Escape" || event.key === "Backspace") {
      event.preventDefault();
      void closeProject();
    }
  }

  // Leaving zoom unmounts the Back button, so hand focus to the project that was open.
  async function closeProject() {
    const key = zoomedProject?.key;
    usage.setOpenProject(null);
    await tick();
    const row = [...panel.querySelectorAll<HTMLElement>("[data-row-id]")].find(
      (el) => el.dataset.rowId === key,
    );
    (row ?? panel).focus();
  }

  const rowItems = $derived.by(() => {
    const s = usage.attributionSummary ?? usage.summary;
    if (!s && !zoomedProject) return [];

    let items: RowItem[] = [];

    if (zoomedProject && groupBy === "project") {
      const zoomRows = usage.zoomRows ?? [];
      items = zoomRows.map((row) => {
        const id = zoomRowId(row);
        return {
          id,
          label: zoomRowText(row, zoomRows).label,
          value: isTokenMode
            ? sumSelectedTokens(row, usage.selectedTokenTypes)
            : row.cost.microdollars,
          unpriced: row.unpriced,
        };
      });
    } else if (groupBy === "project") {
      items = s!.projectTotals.map((p) => ({
        id: p.project_key,
        // Sessions with no resolved project still need a visible label.
        label: p.project || m.insights_page_unassigned_project(),
        value: isTokenMode ? sumSelectedTokens(p, usage.selectedTokenTypes) : p.cost.microdollars,
        unpriced: p.unpriced,
      }));
    } else if (groupBy === "model") {
      // Day rows carry the group names shown here; unpricedModels has raw names.
      const unpriced = new Set(
        s!.daily.flatMap((day) =>
          (day.modelBreakdowns ?? []).filter((b) => b.unpriced).map((b) => b.modelName),
        ),
      );
      items = s!.modelTotals.map((total) => {
        // In cost mode a tokenless row with a reported cost keeps its cost:
        // another agent can report only a dollar total under the same model
        // name. Token mode has no tokens to show for that row either way.
        const planOnly =
          (total.planOnlySessions ?? 0) > 0 &&
          total.inputTokens +
            total.outputTokens +
            total.cacheCreationTokens +
            total.cacheReadTokens ===
            0 &&
          (isTokenMode || total.cost.microdollars === 0);
        return {
          id: total.model,
          label: total.model,
          value: isTokenMode
            ? sumSelectedTokens(total, usage.selectedTokenTypes)
            : total.cost.microdollars,
          placeholder: planOnly ? m.plan_usage_title() : undefined,
          unpriced: unpriced.has(total.model),
        };
      });
    } else if (groupBy === "branch") {
      items = s!.branchTotals.map((b) => ({
        id: branchFilterToken(b.project_key, b.branch),
        // Sessions with no resolved project still need a visible project.
        label: branchLabel(
          b.project || m.insights_page_unassigned_project(),
          b.branch,
          noBranchLabel,
        ),
        value: isTokenMode ? sumSelectedTokens(b, usage.selectedTokenTypes) : b.cost.microdollars,
        unpriced: b.unpriced,
      }));
      const attributed = items.reduce((sum, item) => sum + item.value, 0);
      const total = isTokenMode
        ? sumSelectedTokens(s!.totals, usage.selectedTokenTypes)
        : s!.totals.totalCost.microdollars;
      const unattributed = Math.max(0, total - attributed);
      if (unattributed > 0) {
        items.push({
          id: UNATTRIBUTED_ID,
          label: m.usage_unattributed(),
          value: unattributed,
          selectable: false,
        });
      }
    } else {
      items = s!.agentTotals.map((a) => ({
        id: a.agent,
        label: a.agent,
        value: isTokenMode ? sumSelectedTokens(a, usage.selectedTokenTypes) : a.cost.microdollars,
        unpriced: a.unpriced,
      }));
    }

    items.sort((a, b) => b.value - a.value);
    return groupBy === "branch" && !zoomedProject ? foldBranchItems(items) : items;
  });

  // An archive can hold thousands of (project, branch) pairs, and branch
  // cost has a long tail: on one 90-day archive of 1,900 pairs the largest
  // 39 held half the cost and the largest 200 three quarters. By default the
  // rail and list name the largest 199 and sum the rest into one row, so the
  // totals still add up without rendering every pair. The branch filter
  // reaches any branch the panel does not name.
  // One SVG group is drawn per tile, and tiles past the largest few dozen
  // are too small to read, so the treemap folds sooner than the rows do.
  const TREEMAP_MAX_TILES = 40;

  // Rows past the tile cap join the Other tile, or start one, so the treemap
  // still covers the whole total. Unattributed keeps its own tile.
  function foldTreemapRows(all: Row[]): Row[] {
    const aggregates = all.filter((row) => row.id === OTHER_ID || row.id === UNATTRIBUTED_ID);
    const named = all.filter((row) => row.id !== OTHER_ID && row.id !== UNATTRIBUTED_ID);
    const cap =
      TREEMAP_MAX_TILES - 1 - aggregates.filter((row) => row.id === UNATTRIBUTED_ID).length;
    if (named.length + aggregates.length <= TREEMAP_MAX_TILES) return all;
    const omitted = named.slice(cap);
    const other = aggregates.find((row) => row.id === OTHER_ID);
    const value = omitted.reduce((sum, row) => sum + row.value, other?.value ?? 0);
    const total = all.reduce((sum, row) => sum + row.value, 0);
    return [
      ...named.slice(0, cap),
      {
        id: OTHER_ID,
        label: m.shared_other(),
        value,
        ...styleFields(undefined),
        pct: total > 0 ? value / total : 0,
        selectable: false,
      },
      ...aggregates.filter((row) => row.id === UNATTRIBUTED_ID),
    ];
  }

  interface RowItem {
    id: string;
    label: string;
    value: number;
    placeholder?: string;
    unpriced?: boolean;
    selectable?: boolean;
  }

  function foldBranchItems(sorted: RowItem[]): RowItem[] {
    const named = sorted.filter((item) => item.id !== UNATTRIBUTED_ID);
    const unattributed = sorted.filter((item) => item.id === UNATTRIBUTED_ID);
    if (named.length <= branchRowLimit) return [...named, ...unattributed];
    const omitted = named.slice(branchRowLimit - 1);
    return [
      ...named.slice(0, branchRowLimit - 1),
      {
        id: OTHER_ID,
        label: m.shared_other(),
        value: omitted.reduce((sum, item) => sum + item.value, 0),
        unpriced: omitted.some((item) => item.unpriced),
        selectable: false,
      },
      ...unattributed,
    ];
  }

  function styleFields(style: SeriesStyle | undefined): Pick<Row, "style" | "swatch"> {
    const resolved = style ?? MUTED_STYLE;
    return { style: resolved, swatch: seriesSwatchBackground(resolved) };
  }

  const rows = $derived.by((): Row[] => {
    const items = rowItems;
    const total = items.reduce((sum, item) => sum + item.value, 0);

    return items.map((d) => ({
      id: d.id,
      label: d.label,
      value: d.value,
      ...styleFields(zoomedProject ? styleMap.get(zoomedProject.key) : styleMap.get(d.id)),
      pct: total > 0 ? d.value / total : 0,
      // Zero cost with a missing price is unknown, not free.
      placeholder:
        d.placeholder ??
        (!isTokenMode && d.value === 0 && d.unpriced ? m.usage_unpriced() : undefined),
      selectable: d.selectable ?? true,
    }));
  });

  // Zoomed rows are sessions, not attribution items, so they never select.
  function isInteractive(row: Row): boolean {
    return !zoomedProject && row.selectable;
  }

  const treemapItems = $derived.by(() => {
    const total = rows.reduce((sum, item) => sum + item.value, 0);
    // A row without an amount has no area, and its tile would announce zero.
    const drawn = rows.filter((row) => !row.placeholder);
    const tiles = groupBy === "branch" && !zoomedProject ? foldTreemapRows(drawn) : drawn;
    return tiles.map((r) => ({
      id: r.id,
      label: r.label,
      value: r.value,
      style: r.style,
      // Zoomed tiles cannot be selected, so the title names them; selectable
      // tiles take their name from the label and describe the click instead.
      title: isInteractive(r) ? undefined : rowTitle(r.id, r.label),
      hint: isInteractive(r) ? rowTitle(r.id, r.label) : undefined,
      selected: usage.isSelected(groupBy, r.id),
      dimmed: isInteractive(r) && hasSelection && !usage.isSelected(groupBy, r.id),
      meta: fmtPct(r.value, total),
      selectable: r.selectable,
    }));
  });

  function rowTitle(id: string, label: string): string {
    if (id === UNATTRIBUTED_ID || id === OTHER_ID) return label;
    if (zoomedProject) {
      const row = usage.zoomRows?.find((row) => zoomRowId(row) === id);
      return row ? zoomRowText(row, usage.zoomRows!).title : label;
    }
    return groupBy === "project"
      ? m.usage_click_project({ label })
      : m.usage_click_to_focus({ label });
  }

  function handleSelect(id: string) {
    if (id === UNATTRIBUTED_ID || id === OTHER_ID) return;
    usage.toggleSelection(groupBy, id);
  }

  function handleOpen(id: string) {
    if (groupBy !== "project") return;
    const project = rows.find((row) => row.id === id);
    if (!project) return;
    usage.setOpenProject(project.id);
    panel.focus();
  }

  function handleClick(event: MouseEvent, id: string) {
    // A second click opens a project instead of toggling it back.
    if (event.detail < 2 || groupBy !== "project") handleSelect(id);
  }

  function handleKey(event: KeyboardEvent, id: string) {
    if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      handleSelect(id);
    }
  }

  function handleGroupByChange(g: GroupBy) {
    usage.setAttributionGroupBy(g);
  }

  function handleViewChange(v: AttributionView) {
    usage.setAttributionView(v);
  }

  const tileScaleNames: Record<TreemapScale, () => string> = {
    linear: m.usage_tile_scale_linear,
    sqrt: m.usage_tile_scale_sqrt,
    log: m.usage_tile_scale_log,
  };
</script>

{#snippet rowValue(row: Row)}
  {row.placeholder ??
    (isTokenMode ? formatCount(row.value) : formatMoney(moneyFromMicrodollars(row.value)))}
{/snippet}

{#snippet railRowBody(row: Row, i: number)}
  <span class="rail-rank">{i + 1}</span>
  <span
    class="rail-dot"
    class:patterned={row.style.fill !== "solid"}
    style="background: {row.swatch}"
  ></span>
  <span class="rail-label">{row.label}</span>
  <span class="rail-cost">{@render rowValue(row)}</span>
{/snippet}

{#snippet listRowBody(row: Row, i: number)}
  <span class="list-rank">{i + 1}</span>
  <span
    class="list-dot"
    class:patterned={row.style.fill !== "solid"}
    style="background: {row.swatch}"
  ></span>
  <span class="list-label">{row.label}</span>
  <div class="list-bar-track">
    <div
      class="list-bar-fill"
      style="width: {row.placeholder ? 0 : Math.max(row.pct * 100, 1)}%;
             background: {row.swatch};"
    ></div>
  </div>
  <span class="list-pct">
    {row.placeholder ? "" : `${(row.pct * 100).toFixed(1)}%`}
  </span>
  <span class="list-cost">{@render rowValue(row)}</span>
{/snippet}

<svelte:window onkeydown={handleBackKey} />

<section
  class="attribution-panel"
  aria-label={isTokenMode ? m.usage_tokens_attribution_title() : m.usage_cost_attribution_title()}
  tabindex="-1"
  bind:this={panel}
>
  <div class="panel-header">
    {#if zoomedProject}
      <Button surface="soft" label={`← ${m.usage_all_projects()}`} onclick={closeProject} />
      <h3 class="chart-title">{zoomedProject.label}</h3>
    {:else}
      <h3 class="chart-title">
        {isTokenMode ? m.usage_tokens_attribution_title() : m.usage_cost_attribution_title()}
      </h3>
    {/if}
    <div class="toggles">
      <div class="selection-actions" class:inactive={!hasSelection}>
        <Button
          size="sm"
          surface="soft"
          label={m.usage_clear_selection()}
          onclick={() => usage.clearSelection(groupBy)}
        />
        {#if groupBy === "project"}
          <span
            class:inactive={
              !usage.selectedProjectKey ||
              !!zoomedProject ||
              !rows.some((row) => row.id === usage.selectedProjectKey)
            }
          >
            <Button
              size="sm"
              surface="soft"
              label={m.usage_open_project()}
              title={usage.focusLabel}
              onclick={() => handleOpen(usage.selectedProjectKey)}
            />
          </span>
        {/if}
      </div>
      <div class="segment-toggle">
        <button
          class="toggle-btn"
          class:active={groupBy === "project"}
          onclick={() => handleGroupByChange("project")}
        >
          {m.analytics_col_project()}
        </button>
        <button
          class="toggle-btn"
          class:active={groupBy === "model"}
          onclick={() => handleGroupByChange("model")}
        >
          {m.usage_model()}
        </button>
        <button
          class="toggle-btn"
          class:active={groupBy === "agent"}
          onclick={() => handleGroupByChange("agent")}
        >
          {m.analytics_col_agent()}
        </button>
        <button
          class="toggle-btn"
          class:active={groupBy === "branch"}
          onclick={() => handleGroupByChange("branch")}
        >
          {m.usage_branch()}
        </button>
      </div>
      <div class="segment-toggle">
        <button
          class="toggle-btn"
          class:active={view === "treemap"}
          onclick={() => handleViewChange("treemap")}
        >
          {m.usage_attribution_treemap()}
        </button>
        <button
          class="toggle-btn"
          class:active={view === "list"}
          onclick={() => handleViewChange("list")}
        >
          {m.usage_attribution_list()}
        </button>
      </div>
      {#if view === "treemap"}
        <div
          class="segment-toggle"
          role="group"
          aria-label={m.usage_tile_scale_title()}
          title={m.usage_tile_scale_title()}
        >
          {#each TREEMAP_SCALES as scale (scale)}
            <button
              class="toggle-btn"
              class:active={tileScale === scale}
              aria-pressed={tileScale === scale}
              onclick={() => usage.setAttributionTileScale(scale)}
            >
              {tileScaleNames[scale]()}
            </button>
          {/each}
        </div>
      {/if}
    </div>
  </div>
  {#if zoomedProject && usage.errors.zoom}
    <LoadError
      message={usage.errors.zoom}
      onRetry={() => void usage.fetchZoom()}
      telemetry="analytics"
    />
  {/if}
  {#if zoomedProject && usage.errors.zoom && usage.zoomRows === null}
    <!-- Nothing loaded to keep under the error. -->
  {:else if zoomedProject && usage.loading.zoom && usage.zoomRows === null}
    <div class="empty">{m.usage_loading()}</div>
  {:else if rows.length === 0}
    <!-- Without a current summary, the summary error or refresh status says why. -->
    {#if
      zoomedProject
        ? !usage.errors.zoom
        : (usage.attributionSummary !== null || usage.summary !== null) &&
          !usage.errors.summary &&
          !usage.catchingUp
    }
      <div class="empty">{m.shared_no_data_for_period()}</div>
    {/if}
  {:else}
    {#if !zoomedProject}
      <div class="hint">
        {groupBy === "project" ? m.usage_click_project_hint() : m.usage_click_to_focus_hint()}
      </div>
    {/if}
    {#if view === "treemap"}
      <div class="treemap-layout">
        <div class="treemap-main">
          <Treemap
            items={treemapItems}
            height={260}
            onSelect={zoomedProject ? undefined : handleSelect}
            onOpen={!zoomedProject && groupBy === "project" ? handleOpen : undefined}
            formatValue={isTokenMode ? formatCount : undefined}
            scale={tileScale}
          />
        </div>
        <div class="side-rail" {@attach overlayScrollbars({ axis: "y" })}>
          {#each rows as row, i (row.id)}
            {#if !isInteractive(row)}
              <div
                class="rail-row"
                data-row-id={row.id}
                class:selected={usage.isSelected(groupBy, row.id)}
                title={rowTitle(row.id, row.label)}
              >
                {@render railRowBody(row, i)}
              </div>
            {:else}
              <div
                class="rail-row selectable"
                data-row-id={row.id}
                class:selected={usage.isSelected(groupBy, row.id)}
                class:dimmed={hasSelection && !usage.isSelected(groupBy, row.id)}
                role="button"
                tabindex="0"
                aria-pressed={usage.isSelected(groupBy, row.id)}
                title={rowTitle(row.id, row.label)}
                onclick={(event) => handleClick(event, row.id)}
                ondblclick={groupBy === "project" ? () => handleOpen(row.id) : undefined}
                onkeydown={(event) => handleKey(event, row.id)}
              >
                {@render railRowBody(row, i)}
              </div>
            {/if}
          {/each}
        </div>
      </div>
    {:else}
      <div class="list-view-frame">
        <div class="list-view">
          {#each rows as row, i (row.id)}
            {#if !isInteractive(row)}
              <div
                class="list-row"
                data-row-id={row.id}
                class:selected={usage.isSelected(groupBy, row.id)}
                title={rowTitle(row.id, row.label)}
              >
                {@render listRowBody(row, i)}
              </div>
            {:else}
              <div
                class="list-row selectable"
                data-row-id={row.id}
                class:selected={usage.isSelected(groupBy, row.id)}
                class:dimmed={hasSelection && !usage.isSelected(groupBy, row.id)}
                role="button"
                tabindex="0"
                aria-pressed={usage.isSelected(groupBy, row.id)}
                title={rowTitle(row.id, row.label)}
                onclick={(event) => handleClick(event, row.id)}
                ondblclick={groupBy === "project" ? () => handleOpen(row.id) : undefined}
                onkeydown={(event) => handleKey(event, row.id)}
              >
                {@render listRowBody(row, i)}
              </div>
            {/if}
          {/each}
        </div>
      </div>
    {/if}
  {/if}
</section>

<style>
  .attribution-panel {
    display: flex;
    flex-direction: column;
  }

  .panel-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 12px;
    flex-wrap: nowrap;
    min-height: 32px;
    gap: 8px;
  }

  .chart-title {
    min-width: 0;
    font-size: 12px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .toggles {
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    gap: 8px;
  }

  .selection-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .inactive {
    visibility: hidden;
  }

  .segment-toggle {
    display: flex;
    gap: 2px;
    padding: 2px;
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .toggle-btn {
    padding: 2px 8px;
    font-size: 11px;
    font-weight: 500;
    border-radius: var(--radius-sm);
    color: var(--text-muted);
    cursor: pointer;
    transition:
      background 0.1s,
      color 0.1s;
  }

  /* Shared selected-segment idiom (app.css): raised pill, medium weight. */
  .toggle-btn.active {
    background: var(--selected-strong-bg);
    box-shadow: var(--selected-strong-edge);
    color: var(--text-primary);
    font-weight: var(--selected-strong-weight);
  }

  .toggle-btn:hover:not(.active) {
    color: var(--text-secondary);
  }

  /* Treemap layout: main + side rail */
  .treemap-layout {
    display: grid;
    grid-template-columns: 2.4fr 1fr;
    gap: 12px;
    min-height: 260px;
  }

  .treemap-main {
    overflow: hidden;
    border-radius: var(--radius-md);
  }

  /* Rows meet edge to edge so each keeps a 24px target at a 24px pitch. */
  .side-rail {
    display: flex;
    flex-direction: column;
    overflow-y: auto;
    max-height: 280px;
  }

  .rail-row {
    display: flex;
    align-items: center;
    min-height: 24px;
    gap: 6px;
    padding: 2px 4px;
    line-height: 1.45;
    border-radius: var(--radius-sm);
    transition: background 0.1s;
    box-sizing: border-box;
  }

  .rail-row.selectable:hover {
    background: var(--bg-surface-hover);
  }

  .rail-row,
  .list-row {
    touch-action: manipulation;
  }

  .dimmed {
    opacity: 0.35;
  }

  .rail-row.selected,
  .list-row.selected {
    background: var(--bg-surface-hover);
  }

  .rail-row.selectable,
  .list-row.selectable {
    cursor: pointer;
  }

  .rail-rank {
    width: 14px;
    text-align: right;
    font-size: 11px;
    font-weight: 600;
    color: var(--text-muted);
    font-family: var(--font-mono);
  }

  .rail-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
  }

  /* Patterned swatches need room to show at least one full pattern tile.
     Negative margins keep their footprint at the plain dot's width, so
     labels stay aligned. */
  .rail-dot.patterned {
    width: 10px;
    height: 10px;
    margin-inline: -2px;
    border-radius: 2px;
  }

  .list-dot.patterned {
    width: 12px;
    height: 12px;
    margin-inline: -2px;
    border-radius: 2px;
  }

  .rail-label {
    flex: 1;
    font-size: 12px;
    color: var(--text-secondary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .rail-cost {
    font-size: 12px;
    font-variant-numeric: tabular-nums;
    font-weight: 500;
    font-family: var(--font-mono);
    color: var(--text-primary);
  }

  /* List view: a full-width table. The name column fits the longest
     name (up to 13rem, longer names ellipsize), so each bar starts right
     after the names; only the bar column flexes, and share and total keep
     a stable rhythm. */
  .list-view {
    display: grid;
    grid-template-columns: 18px 12px fit-content(13rem) minmax(96px, 1fr) 56px 88px;
    column-gap: 12px;
    row-gap: 2px;
  }

  /* Phones: the fixed columns would leave no room for names, so each name
     takes the free column with its share and total beside it, and its bar
     runs underneath across the same width. */
  .list-view-frame {
    container-type: inline-size;
  }

  @container (max-width: 420px) {
    .list-view {
      grid-template-columns: 14px 8px minmax(0, 1fr) max-content max-content;
      column-gap: 8px;
    }

    /* Outranks the base track rule below, which comes later. */
    .list-view .list-bar-track {
      grid-column: 3 / -1;
      grid-row: 2;
      max-width: none;
      margin-top: 3px;
    }
  }

  .list-row {
    grid-column: 1 / -1;
    display: grid;
    grid-template-columns: subgrid;
    align-items: center;
    min-height: 26px;
    padding: 3px 6px;
    border-radius: var(--radius-sm);
    transition: background 0.1s;
    box-sizing: border-box;
  }

  .list-row.selectable:hover {
    background: var(--bg-surface-hover);
  }

  .list-rank {
    text-align: right;
    font-size: 11px;
    font-weight: 600;
    color: var(--text-muted);
    font-family: var(--font-mono);
  }

  .list-dot {
    justify-self: center;
    width: 8px;
    height: 8px;
    border-radius: 50%;
  }

  .list-label {
    min-width: 0;
    font-size: 12px;
    color: var(--text-secondary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  /* The bar shows a share, so its track stops at half the row: a full
     row of grey rail behind bars a few pixels wide reads as empty space.
     Share and total stay at the right edge. */
  .list-bar-track {
    width: 100%;
    max-width: 50cqi;
    height: 6px;
    background: var(--bg-inset);
    border-radius: 3px;
    overflow: hidden;
  }

  /* In dark the inset track nearly matches the card, so lift it one step
     to show the full scale behind each bar. */
  :global(:root.dark) .list-bar-track {
    background: color-mix(in srgb, var(--text-primary) 8%, var(--bg-inset));
  }

  .list-bar-fill {
    height: 100%;
    border-radius: 3px;
    transition: width 0.3s ease;
  }

  .list-pct {
    text-align: right;
    font-size: 11px;
    font-variant-numeric: tabular-nums;
    font-family: var(--font-mono);
    color: var(--text-muted);
  }

  .list-cost {
    text-align: right;
    font-size: 12px;
    font-variant-numeric: tabular-nums;
    font-weight: 500;
    font-family: var(--font-mono);
    color: var(--text-primary);
  }

  .empty {
    color: var(--text-muted);
    font-size: 12px;
    padding: 24px;
    text-align: center;
  }

  .hint {
    font-size: 11px;
    color: var(--text-secondary);
    margin-bottom: 6px;
    line-height: 14px;
    height: 14px;
    font-style: italic;
  }

  @media (max-width: 640px) {
    .treemap-layout {
      grid-template-columns: 1fr;
    }
  }
</style>
