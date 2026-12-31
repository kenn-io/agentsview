<script lang="ts">
  import { Chart, Group, Layer, Rect, Text } from "layerchart";
  import { contrastRatio, mixHexColors, parseHexColor, WCAG_AA_TEXT } from "@kenn-io/kit-ui";
  import { Treemap as LayerTreemap } from "layerchart/hierarchy";
  import { hierarchy } from "d3-hierarchy";
  import { getLocale, m } from "../../i18n/index.js";
  import type { SeriesStyle } from "@kenn-io/kit-ui/utils/palette";
  import { formatMoney, moneyFromMicrodollars } from "../../money.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { seriesPaint } from "../../utils/seriesPaint.js";
  import { resolveRootColor } from "../../utils/calmSeriesColor.js";
  import SeriesPatternDefs from "../shared/SeriesPatternDefs.svelte";
  import { treemapAreas, treemapLabelSize, type TreemapScale } from "./treemapScale.js";

  interface TreemapItem {
    id: string;
    label: string;
    value: number;
    style: Pick<SeriesStyle, "color" | "fill">;
    meta?: string;
    // Hover text and name for a tile that cannot be selected.
    title?: string;
    // Description of what clicking a selectable tile does.
    hint?: string;
    selected?: boolean;
    dimmed?: boolean;
    // Aggregate tiles (such as an "Other" remainder) are not selectable.
    selectable?: boolean;
  }

  interface Props {
    items: TreemapItem[];
    height?: number;
    onSelect?: (id: string) => void;
    onOpen?: (id: string) => void;
    formatValue?: (value: number) => string;
    scale?: TreemapScale;
  }

  const uid = $props.id();

  function formatCost(value: number): string {
    return formatMoney(moneyFromMicrodollars(value));
  }

  const {
    items,
    height = 260,
    onSelect,
    onOpen,
    formatValue = formatCost,
    scale = "linear",
  }: Props = $props();

  // The layout sizes tiles by their scaled area; labels and titles still
  // show each item's real value.
  type TreemapNode = TreemapItem & { area: number };

  const root = $derived.by(() => {
    const areas = treemapAreas(
      items.map((item) => item.value),
      scale,
    );
    const children: TreemapNode[] = items.map((item, i) => ({ ...item, area: areas[i] ?? 0 }));
    return hierarchy<{ children?: TreemapNode[]; area?: number }>({ children })
      .sum((node) => node.area ?? 0)
      .sort((a, b) => (b.value ?? 0) - (a.value ?? 0));
  });

  const totalArea = $derived(root.value ?? 0);

  let measuredWidth = $state(0);
  const chartWidth = $derived(measuredWidth > 0 ? measuredWidth : 600);

  // Tiles use the same series color as the chart and legend. Every label is
  // white in both themes, so labels never alternate between tiles; a tile
  // too light for white text darkens only as far as it needs to keep the
  // label above 4.5:1.
  // Palette colors can be CSS variables such as var(--chart-series-1).
  // Resolve them against the root so the contrast math sees the real hex;
  // reading the theme here re-runs the resolution when the theme changes.
  function resolveColor(color: string): string {
    void ui.theme;
    void ui.kitTheme;
    void ui.highContrast;
    return resolveRootColor(color);
  }

  const TILE_INK = "#ffffff";

  function tilePaint(color: string): { fill: string; ink: string } | null {
    const hex = parseHexColor(resolveColor(color));
    if (!hex) return null;
    let weight = 1;
    let fill = hex;
    while (weight > 0.3 && contrastRatio(fill, TILE_INK) < WCAG_AA_TEXT) {
      weight -= 0.02;
      fill = mixHexColors(hex, "#000000", weight);
    }
    return { fill, ink: TILE_INK };
  }

  // The name leads with the visible label, then the value and share the
  // tile draws when it has room.
  function tileName(tile: TreemapItem): string {
    const parts = [tile.label, formatValue(tile.value), tile.meta].filter(
      (part): part is string => !!part,
    );
    return new Intl.ListFormat(getLocale(), { type: "unit", style: "short" }).format(parts);
  }

  function handleKey(e: KeyboardEvent, id: string) {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      onSelect?.(id);
    }
  }
</script>

{#snippet tileBody(
  tile: TreemapNode,
  node: { x0: number; y0: number },
  tileWidth: number,
  tileHeight: number,
)}
  {@const large = tileWidth > 60 && tileHeight > 40}
  {@const medium = tileWidth > 40 && tileHeight > 20}
  <Group x={node.x0} y={node.y0}>
    <Rect width={tileWidth} height={tileHeight} rx={3} fill={seriesPaint(uid, tile.style)} />
    {#if large}
      {@const fontSize = treemapLabelSize(tile.area, totalArea, tileHeight)}
      <Text
        value={tile.label}
        x={6}
        y={fontSize + 5}
        width={tileWidth - 12}
        truncate
        class="tile-label"
        style={`font-size: ${fontSize}px`}
      />
      <Text
        value={formatValue(tile.value)}
        x={6}
        y={fontSize + 19}
        width={tileWidth - 12}
        truncate
        class="tile-value"
      />
      {#if tile.meta}
        <Text
          value={tile.meta}
          x={6}
          y={fontSize + 31}
          width={tileWidth - 12}
          truncate
          class="tile-meta"
        />
      {/if}
    {:else if medium}
      <Text value={tile.label} x={4} y={14} width={tileWidth - 8} truncate class="tile-label-sm" />
    {/if}
  </Group>
{/snippet}

<div class="treemap-container" bind:clientWidth={measuredWidth}>
  <Chart width={chartWidth} {height} padding={0}>
    <Layer class="treemap" title={m.usage_treemap()}>
      <SeriesPatternDefs scope={uid} styles={items.map((item) => item.style)} />
      <LayerTreemap hierarchy={root} padding={2}>
        {#snippet children({ nodes })}
          {#each
            nodes.filter((node) => node.depth === 1) as node, index ((node.data as TreemapNode).id)
          }
            {@const tile = node.data as TreemapNode}
            {@const tileWidth = node.x1 - node.x0}
            {@const tileHeight = node.y1 - node.y0}
            {@const clipId = `${uid}-tile-${index}`}
            {@const select = (tile.selectable ?? true) ? onSelect : undefined}
            {@const open = (tile.selectable ?? true) ? onOpen : undefined}
            <clipPath id={clipId}>
              <rect x={node.x0} y={node.y0} width={tileWidth} height={tileHeight} />
            </clipPath>
            {#if select}
              <!-- The name comes from <title>, not aria-label: it starts with
                   the visible label even when the tile truncates it or
                   draws it as separate text runs. -->
              <g
                class="tile selectable"
                class:dimmed={tile.dimmed}
                class:patterned={tile.style.fill !== "solid"}
                style:--tile-color={tile.style.color}
                style:--tile-fill={tilePaint(tile.style.color)?.fill}
                style:--tile-ink={tilePaint(tile.style.color)?.ink}
                clip-path={`url(#${clipId})`}
                tabindex="0"
                role="button"
                aria-pressed={tile.selected ?? false}
                onclick={(event) => {
                  if (event.detail < 2 || !open) select(tile.id);
                }}
                ondblclick={open ? () => open(tile.id) : undefined}
                onkeydown={(event) => handleKey(event, tile.id)}
              >
                <title>{tileName(tile)}</title>
                <desc>{tile.hint ?? m.usage_click_to_focus({ label: tile.label })}</desc>
                {@render tileBody(tile, node, tileWidth, tileHeight)}
              </g>
            {:else}
              <g
                class="tile"
                class:dimmed={tile.dimmed}
                class:patterned={tile.style.fill !== "solid"}
                style:--tile-color={tile.style.color}
                style:--tile-fill={tilePaint(tile.style.color)?.fill}
                style:--tile-ink={tilePaint(tile.style.color)?.ink}
                clip-path={`url(#${clipId})`}
              >
                <title>{tile.title ?? tileName(tile)}</title>
                {@render tileBody(tile, node, tileWidth, tileHeight)}
              </g>
            {/if}
          {/each}
        {/snippet}
      </LayerTreemap>
    </Layer>
  </Chart>
</div>

<style>
  .treemap-container {
    width: 100%;
    min-height: 0;
  }

  .treemap-container :global(.treemap) {
    display: block;
  }

  .treemap-container :global(.tile) {
    touch-action: manipulation;
  }

  /* On a patterned tile, a halo in the tile's color keeps labels clear of
     the pattern lines. */
  .treemap-container :global(.tile.patterned text) {
    paint-order: stroke;
    stroke: var(--tile-color);
    stroke-width: 3px;
    stroke-linejoin: round;
  }

  .treemap-container :global(.tile.dimmed) {
    opacity: 0.35;
  }

  .treemap-container :global(.tile.selectable) {
    cursor: pointer;
  }

  .treemap-container :global(.tile.selectable:hover rect) {
    opacity: 0.92;
  }

  .treemap-container :global(.tile rect) {
    stroke: transparent;
    stroke-width: 2;
  }

  .treemap-container :global(.tile:focus-visible) {
    outline: none;
  }

  .treemap-container :global(.tile:focus-visible rect) {
    stroke: white;
  }

  .treemap-container :global(.tile[aria-pressed="true"] rect) {
    stroke: white;
  }

  /* Solid tiles keep their series color so a project matches across the
     legend, chart, and treemap; a surface-colored seam separates tiles. */
  .treemap-container :global(.tile:not(.patterned) rect) {
    fill: var(--tile-fill, var(--tile-color));
    stroke: var(--bg-surface);
    stroke-width: 1;
  }

  .treemap-container :global(.tile:not(.patterned):focus-visible rect),
  .treemap-container :global(.tile:not(.patterned)[aria-pressed="true"] rect) {
    stroke: var(--text-primary);
    stroke-width: 2;
  }

  .treemap-container :global(.tile-label) {
    fill: white;
    font-size: 11px;
    font-weight: 600;
    font-family: var(--font-sans);
    pointer-events: none;
  }

  .treemap-container :global(.tile-value) {
    fill: white;
    fill-opacity: 0.85;
    font-size: 11px;
    font-weight: 500;
    font-family: var(--font-mono);
    pointer-events: none;
  }

  .treemap-container :global(.tile-meta) {
    fill: white;
    fill-opacity: 0.7;
    font-size: 11px;
    font-family: var(--font-sans);
    pointer-events: none;
  }

  .treemap-container :global(.tile-label-sm) {
    fill: white;
    font-size: 11px;
    font-weight: 500;
    font-family: var(--font-sans);
    pointer-events: none;
  }

  .treemap-container :global(.tile:not(.patterned) .tile-label),
  .treemap-container :global(.tile:not(.patterned) .tile-label-sm),
  .treemap-container :global(.tile:not(.patterned) .tile-value),
  .treemap-container :global(.tile:not(.patterned) .tile-meta) {
    fill: var(--tile-ink, white);
  }

  /* tilePaint() darkens a tile only until opaque ink reaches 4.5:1, so
     every solid-tile line stays opaque; weight and face set the order. */
  .treemap-container :global(.tile:not(.patterned) .tile-value),
  .treemap-container :global(.tile:not(.patterned) .tile-meta) {
    fill-opacity: 1;
  }

  .treemap-container :global(.tile:not(.patterned) .tile-value) {
    font-variant-numeric: tabular-nums;
  }
</style>
