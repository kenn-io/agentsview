<!-- Thin app-glue wrapper around kit-ui's FilterDropdown. It keeps the
     usage/analytics domain API (CSV-encoded exclusion/inclusion sets and
     the localized trigger label) and maps it onto kit-ui's sectioned
     item model; all popover markup and behavior live in kit-ui. -->
<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import {
    FilterDropdown,
    type FilterDropdownItem,
  } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";

  interface FilterItem {
    id?: string;
    name: string;
    /** Display label when name is an opaque identity (e.g. branch tokens). */
    label?: string;
    count?: number;
    description?: string;
  }

  interface Props {
    label: string;
    selectedLabel?: string;
    items: FilterItem[];
    /** Separator-joined list of excluded item IDs. */
    excludedCsv: string;
    /** List separator; branch tokens can contain commas. */
    separator?: string;
    onToggle: (id: string) => void;
    onSelectAll?: () => void;
    onDeselectAll?: () => void;
    color?: (name: string) => string;
    mode?: "exclude" | "include";
    /** Active exclusions represented outside excludedCsv. */
    unlistedExcludedCount?: number;
  }

  let {
    label,
    selectedLabel = "",
    items,
    excludedCsv,
    separator = ",",
    onToggle,
    onSelectAll,
    onDeselectAll,
    color,
    mode = "exclude",
    unlistedExcludedCount = 0,
  }: Props = $props();

  function itemId(item: FilterItem): string {
    return item.id ?? item.name;
  }

  const filterSet = $derived(
    new Set(excludedCsv ? excludedCsv.split(separator) : []),
  );

  const listedFilteredCount = $derived(
    items.reduce(
      (count, item) => count + (filterSet.has(itemId(item)) ? 1 : 0),
      0,
    ),
  );
  const filteredCount = $derived(
    filterSet.size + Math.max(0, unlistedExcludedCount),
  );
  const unlistedFilteredCount = $derived(
    Math.max(0, filterSet.size - listedFilteredCount) +
      Math.max(0, unlistedExcludedCount),
  );
  const visibleCount = $derived(
    items.length - listedFilteredCount,
  );

  function singleItemLabel(item: FilterItem): string {
    const display = item.label ?? item.name;
    const maxLen = 20;
    if (display.length > maxLen) {
      return `${label}: ${display.slice(0, maxLen)}...`;
    }
    return `${label}: ${display}`;
  }

  const buttonLabel = $derived.by(() => {
    if (selectedLabel) return `${label}: ${selectedLabel}`;
    if (filteredCount === 0) return m.usage_filter_all({ label });
    if (mode === "include") {
      if (filteredCount === 1) {
        // Resolve the display label: the name can be an opaque token
        // (branch tokens embed a control-character separator).
        const selected = items.find((item) => filterSet.has(itemId(item)));
        if (selected) return singleItemLabel(selected);
      }
      return m.usage_filter_selected({
        label,
        countLabel: formatCount(filteredCount),
      });
    }
    if (visibleCount === 1 && unlistedFilteredCount === 0) {
      const visible = items.find(
        (item) => !filterSet.has(itemId(item)),
      );
      if (visible) return singleItemLabel(visible);
    }
    if (visibleCount === 0 && unlistedFilteredCount === 0) {
      return m.usage_filter_none({ label });
    }
    return m.usage_filter_hidden({
      label,
      countLabel: formatCount(filteredCount),
    });
  });

  // Every label the button can show. Hidden copies of the widest few keep
  // the button as wide as its widest item, so a choice never resizes it.
  const SIZER_CAP = 32;
  const sizerLabels = $derived.by(() => {
    const countLabel = formatCount(items.length);
    const names = items.map((item) =>
      item.name.length > 20
        ? `${label}: ${item.name.slice(0, 20)}...`
        : `${label}: ${item.name}`,
    );
    names.sort((a, b) => b.length - a.length);
    return [
      buttonLabel,
      m.usage_filter_all({ label }),
      m.usage_filter_none({ label }),
      m.usage_filter_selected({ label, countLabel }),
      m.usage_filter_hidden({ label, countLabel }),
      ...names.slice(0, SIZER_CAP),
    ];
  });

  // The open list is at least as wide as the button, and otherwise fits
  // its own items.
  let buttonWidth = $state(0);

  const dropdownItems = $derived.by((): FilterDropdownItem[] => {
    const mapped = items.map((item): FilterDropdownItem => {
      const id = itemId(item);
      const included =
        mode === "include"
          ? filterSet.has(id)
          : !filterSet.has(id);
      return {
        id,
        label: item.label ?? item.name,
        description: item.description,
        active: included,
        count: item.count,
        color: color?.(item.name),
        onSelect: () => onToggle(id),
      };
    });
    if (mode === "include") {
      // "All <items>" row: selecting it clears the inclusion filter.
      mapped.unshift({
        id: "__all__",
        label: m.usage_filter_all_items({
          label: label.toLowerCase(),
          count: items.length,
        }),
        active: filteredCount === 0,
        color: "var(--accent-blue)",
        onSelect: () => onSelectAll?.(),
      });
    }
    return mapped;
  });
</script>

<div class="filter-chip-dropdown" bind:clientWidth={buttonWidth}>
<span class="sizer" aria-hidden="true">
  {#each sizerLabels as text, i (i)}
    <span>{text}</span>
  {/each}
</span>
<FilterDropdown
  label={buttonLabel}
  minWidth="{buttonWidth}px"
  active={filteredCount > 0 || selectedLabel !== ""}
  showBadge={false}
  sections={[{ items: dropdownItems }]}
  searchable={items.length > 8}
  searchPlaceholder={m.usage_filter_search()}
  emptyLabel={m.sidebar_filters_no_match()}
  onSelectAll={mode === "exclude" ? onSelectAll : undefined}
  onDeselectAll={mode === "exclude" ? onDeselectAll : undefined}
  selectAllLabel={m.usage_filter_select_all()}
  deselectAllLabel={m.usage_filter_deselect_all()}
/>
</div>

<style>
  /* Same chip height as the Typeahead filter chips (shared/FilterChip). */
  .filter-chip-dropdown {
    display: inline-grid;
    min-width: 0;
    --kit-control-height: var(--filter-chip-height);
  }

  .filter-chip-dropdown > :global(*) {
    grid-area: 1 / 1;
  }

  /* Invisible stack of every label the button can show; its widest line
     sets the button width. The one-sided padding is the button's chrome
     beside the label: 10px each side, the border, and the chevron with its
     gap (less its 1px pull-in). */
  .sizer {
    display: grid;
    height: 0;
    overflow: hidden;
    visibility: hidden;
    white-space: nowrap;
    box-sizing: content-box;
    padding-inline-end: calc(20px + 2px + 5px + 12px - 1px);
    font-size: var(--kit-control-font-size, var(--font-size-xs));
    font-weight: var(--font-weight-medium, 500);
  }

  /* The button fills the width the sizer sets. */
  .filter-chip-dropdown :global(.kit-filter-dropdown__btn) {
    width: 100%;
    box-sizing: border-box;
    text-align: start;
  }

  /* Like the Typeahead chips, these carry no funnel: the "Project:" label
     names the filter, and the page's single filter button keeps the
     funnel. kit-ui FilterDropdown has no icon-less variant yet. */
  .filter-chip-dropdown :global(.kit-filter-dropdown__btn > svg.lucide-funnel) {
    display: none;
  }

  /* kit-ui FilterDropdown has no chevron; draw the Typeahead chips' 12px
     muted chevron after the label so every filter chip that opens a list
     shows it. Kept in step with usage/TokenTypePicker. */
  .filter-chip-dropdown :global(.kit-filter-dropdown__btn)::after {
    content: "";
    flex-shrink: 0;
    width: 12px;
    height: 12px;
    margin-inline-start: -1px;
    background: var(--text-muted);
    opacity: 0.8;
    -webkit-mask: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='black' stroke-width='2.25' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='m6 9 6 6 6-6'/%3E%3C/svg%3E") center / 12px 12px no-repeat;
    mask: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='black' stroke-width='2.25' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='m6 9 6 6 6-6'/%3E%3C/svg%3E") center / 12px 12px no-repeat;
  }
</style>
