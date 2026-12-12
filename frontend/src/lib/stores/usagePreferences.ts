import { Setting, type SettingCodec } from "@kenn-io/kit-ui";
import { isTreemapScale, type TreemapScale } from "../components/usage/treemapScale.js";

// Usage page choices remembered in localStorage: chart and attribution
// toggles, and the picker exclusions.

export type GroupBy = "project" | "model" | "agent";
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
  return value === "project" || value === "model" || value === "agent";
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
      const parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object") return undefined;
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

function togglesSetting(): Setting<Toggles> {
  return new Setting(TOGGLES_KEY, defaultToggles(), togglesCodec);
}

export function loadToggles(): Toggles {
  return togglesSetting().value;
}

export function saveToggles(t: Toggles): void {
  togglesSetting().set({ timeSeries: { ...t.timeSeries }, attribution: { ...t.attribution } });
}

const USAGE_FILTERS_KEY = "usage-filters";

export interface UsageFilterState {
  excludedProjects: string;
  excludedProjectKeys?: string;
  excludedAgents: string;
  excludedModels: string;
}

function defaultUsageFilters(): UsageFilterState {
  return { excludedProjects: "", excludedProjectKeys: "", excludedAgents: "", excludedModels: "" };
}

const usageFiltersCodec: SettingCodec<UsageFilterState> = {
  parse(raw) {
    try {
      const saved = JSON.parse(raw);
      if (!saved || typeof saved !== "object") return undefined;
      return {
        excludedProjects: typeof saved.excludedProjects === "string" ? saved.excludedProjects : "",
        excludedProjectKeys: "",
        excludedAgents: typeof saved.excludedAgents === "string" ? saved.excludedAgents : "",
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
      excludedModels: value.excludedModels,
    }),
};

function usageFiltersSetting(): Setting<UsageFilterState> {
  return new Setting(USAGE_FILTERS_KEY, defaultUsageFilters(), usageFiltersCodec);
}

export function loadUsageFilters(): UsageFilterState {
  return usageFiltersSetting().value;
}

export function saveUsageFilters(f: UsageFilterState): void {
  usageFiltersSetting().set({
    excludedProjects: f.excludedProjects,
    excludedProjectKeys: f.excludedProjectKeys,
    excludedAgents: f.excludedAgents,
    excludedModels: f.excludedModels,
  });
}
