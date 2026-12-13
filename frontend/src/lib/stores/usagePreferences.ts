import { Setting, type SettingCodec } from "@kenn-io/kit-ui";
import { isTreemapScale, type TreemapScale } from "../components/usage/treemapScale.js";

// Usage page choices remembered in localStorage: chart and attribution
// toggles, and the picker exclusions.

export type GroupBy = "project" | "model" | "agent" | "branch";
export type TimeSeriesView = "smooth" | "lines" | "bars";
export type AttributionView = "treemap" | "list" | "bars";

export interface Toggles {
  timeSeries: { groupBy: GroupBy; view: TimeSeriesView };
  attribution: { groupBy: GroupBy; view: AttributionView; tileScale: TreemapScale };
}

const TOGGLES_KEY = "usage-toggles";

function defaultToggles(): Toggles {
  return {
    timeSeries: { groupBy: "project", view: "smooth" },
    attribution: { groupBy: "project", view: "treemap", tileScale: "linear" },
  };
}

function isGroupBy(value: unknown): value is GroupBy {
  return value === "project" || value === "model" || value === "agent" || value === "branch";
}

function isTimeSeriesView(value: unknown): value is TimeSeriesView {
  return value === "smooth" || value === "lines" || value === "bars";
}

function isAttributionView(value: unknown): value is AttributionView {
  return value === "treemap" || value === "list" || value === "bars";
}

const togglesCodec: SettingCodec<Toggles> = {
  parse(raw) {
    try {
      const parsed = JSON.parse(raw) as {
        timeSeries?: { groupBy?: unknown; view?: unknown };
        attribution?: { groupBy?: unknown; view?: unknown; tileScale?: unknown };
      };
      const defaults = defaultToggles();
      const sharedGroupBy = isGroupBy(parsed.timeSeries?.groupBy)
        ? parsed.timeSeries.groupBy
        : isGroupBy(parsed.attribution?.groupBy)
          ? parsed.attribution.groupBy
          : defaults.timeSeries.groupBy;
      return {
        timeSeries: {
          groupBy: sharedGroupBy,
          view: isTimeSeriesView(parsed.timeSeries?.view)
            ? parsed.timeSeries.view
            : defaults.timeSeries.view,
        },
        attribution: {
          groupBy: sharedGroupBy,
          view: isAttributionView(parsed.attribution?.view)
            ? parsed.attribution.view
            : defaults.attribution.view,
          tileScale: isTreemapScale(parsed.attribution?.tileScale)
            ? parsed.attribution.tileScale
            : defaults.attribution.tileScale,
        },
      };
    } catch {
      return undefined;
    }
  },
  format: (value) => JSON.stringify(value),
};

const togglesSetting = new Setting(TOGGLES_KEY, defaultToggles(), togglesCodec);

export function loadToggles(): Toggles {
  Setting.sync(togglesSetting, TOGGLES_KEY);
  return togglesSetting.value;
}

export function saveToggles(t: Toggles): void {
  togglesSetting.set(t);
}

const USAGE_FILTERS_KEY = "usage-filters";

export interface UsageFilterState {
  excludedProjects: string;
  excludedProjectKeys?: string;
  excludedAgents: string;
  selectedGitBranch: string;
  excludedModels: string;
}

function defaultUsageFilters(): UsageFilterState {
  return {
    excludedProjects: "",
    excludedProjectKeys: "",
    excludedAgents: "",
    selectedGitBranch: "",
    excludedModels: "",
  };
}

const usageFiltersCodec: SettingCodec<UsageFilterState> = {
  parse(raw) {
    try {
      const saved = JSON.parse(raw) as Record<string, unknown>;
      return {
        excludedProjects: typeof saved.excludedProjects === "string" ? saved.excludedProjects : "",
        excludedProjectKeys: "",
        excludedAgents: typeof saved.excludedAgents === "string" ? saved.excludedAgents : "",
        selectedGitBranch:
          typeof saved.selectedGitBranch === "string" ? saved.selectedGitBranch : "",
        excludedModels: typeof saved.excludedModels === "string" ? saved.excludedModels : "",
      };
    } catch {
      return undefined;
    }
  },
  format: (value) =>
    JSON.stringify({
      excludedProjects: value.excludedProjects,
      excludedAgents: value.excludedAgents,
      selectedGitBranch: value.selectedGitBranch,
      excludedModels: value.excludedModels,
    }),
};

const usageFiltersSetting = new Setting(
  USAGE_FILTERS_KEY,
  defaultUsageFilters(),
  usageFiltersCodec,
);

export function loadUsageFilters(): UsageFilterState {
  Setting.sync(usageFiltersSetting, USAGE_FILTERS_KEY);
  return usageFiltersSetting.value;
}

export function saveUsageFilters(f: UsageFilterState): void {
  usageFiltersSetting.set(f);
}
