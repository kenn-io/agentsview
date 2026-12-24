import { Setting, type SettingCodec } from "@kenn-io/kit-ui";
import { joinCsvParts } from "./usageUrl.js";
import { parseLocalDate, rollingRange } from "../utils/dates.js";
import { parseTerminationStatuses } from "../utils/terminationStatus.js";
import {
  SESSION_LABEL_PARAM,
  SESSION_PR_PARAM,
  joinLabelFilterParam,
  normalizeLabelFilters,
  splitLabelFilterParam,
} from "./sessionRouteParams.js";

// Session filter values, their localStorage copy, and their URL form.

export interface Filters {
  project: string;
  machine: string;
  branch: string;
  agent: string;
  termination: string;
  date: string;
  dateFrom: string;
  dateTo: string;
  recentlyActive: boolean;
  hideUnknownProject: boolean;
  excludeProjects: string[];
  minMessages: number;
  maxMessages: number;
  minUserMessages: number;
  includeOneShot: boolean;
  includeAutomated: boolean;
  automatedFilterSet: boolean;
  /** Exact labels a session must carry; every label must match. */
  labels: string[];
  /** Pull request reference: owner/repo or owner/repo#123. */
  pr: string;
}

export function shouldExcludeUnknownProject(
  filters: Pick<Filters, "hideUnknownProject" | "project">,
): boolean {
  return filters.hideUnknownProject && filters.project !== "unknown";
}

export function defaultFilters(): Filters {
  return {
    project: "",
    machine: "",
    branch: "",
    agent: "",
    termination: "",
    date: "",
    dateFrom: "",
    dateTo: "",
    recentlyActive: false,
    hideUnknownProject: false,
    excludeProjects: [],
    minMessages: 0,
    maxMessages: 0,
    minUserMessages: 0,
    includeOneShot: true,
    includeAutomated: false,
    automatedFilterSet: false,
    labels: [],
    pr: "",
  };
}

const SESSION_FILTERS_KEY = "session-filters";
// v2 marks entries whose date bounds carry provenance: rolling bounds are
// persisted as intent (`windowDays`) and rematerialized on load, never as
// pinned dates. Unversioned entries predate that guarantee and may hold
// rolling bounds saved as if explicit (#1086).
const SESSION_FILTERS_VERSION = 2;

interface SavedFilters {
  filters: Filters;
  windowDays: number | null;
}

function validWindowDays(value: unknown): value is number {
  if (typeof value !== "number" || !Number.isInteger(value) || value <= 0) return false;
  return parseLocalDate(rollingRange(value).from) !== null;
}

let legacyLoaded = false;
const filtersCodec: SettingCodec<SavedFilters> = {
  parse(raw) {
    try {
      const { version, windowDays, ...saved } = JSON.parse(raw) as Record<string, unknown>;
      const defaults = defaultFilters();
      const filters = { ...defaults, ...saved } as Filters;
      for (const key of Object.keys(defaults) as (keyof Filters)[]) {
        const valid = Array.isArray(defaults[key])
          ? Array.isArray(filters[key])
          : typeof filters[key] === typeof defaults[key];
        if (!valid) Object.assign(filters, { [key]: defaults[key] });
      }
      for (const key of ["date", "dateFrom", "dateTo"] as const) {
        if (filters[key] && !parseLocalDate(filters[key])) filters[key] = "";
      }
      if (filters.dateFrom && filters.dateTo && filters.dateFrom > filters.dateTo) {
        filters.dateFrom = "";
        filters.dateTo = "";
      }
      filters.labels = normalizeLabelFilters(filters.labels);
      filters.pr = filters.pr.trim();
      if (version !== SESSION_FILTERS_VERSION) {
        filters.date = "";
        filters.dateFrom = "";
        filters.dateTo = "";
        legacyLoaded = true;
        return { filters, windowDays: null };
      }
      if (validWindowDays(windowDays)) {
        const range = rollingRange(windowDays);
        filters.date = "";
        filters.dateFrom = range.from;
        filters.dateTo = range.to;
        return { filters, windowDays };
      }
      return { filters, windowDays: null };
    } catch {
      return undefined;
    }
  },
  format(value) {
    const { filters, windowDays } = value;
    const toSave =
      windowDays !== null
        ? { ...filters, date: "", dateFrom: "", dateTo: "", windowDays }
        : filters;
    return JSON.stringify({ ...toSave, version: SESSION_FILTERS_VERSION });
  },
};

const filtersSetting = new Setting<SavedFilters>(
  SESSION_FILTERS_KEY,
  { filters: defaultFilters(), windowDays: null },
  filtersCodec,
);

export function loadSavedFilters(): SavedFilters {
  legacyLoaded = false;
  Setting.sync(filtersSetting, SESSION_FILTERS_KEY);
  if (legacyLoaded) filtersSetting.set({ filters: filtersSetting.value.filters, windowDays: null });
  return filtersSetting.value;
}

export function saveFilters(filters: Filters, windowDays: number | null = null): void {
  filtersSetting.set({ filters, windowDays });
}

/** Serialize a Filters object into URL query params.
 *  Default-valued fields are omitted so the URL stays clean. */
export function filtersToParams(f: Filters): Record<string, string> {
  const p: Record<string, string> = {};
  if (f.project) p["project"] = f.project;
  if (f.machine) p["machine"] = f.machine;
  if (f.branch) p["git_branch"] = f.branch;
  if (f.agent) p["agent"] = f.agent;
  if (f.termination) p["termination"] = f.termination;
  if (f.date) p["date"] = f.date;
  if (f.dateFrom) p["date_from"] = f.dateFrom;
  if (f.dateTo) p["date_to"] = f.dateTo;
  if (f.recentlyActive) p["active_since"] = "true";
  const excluded = joinCsvParts(...f.excludeProjects, f.hideUnknownProject ? "unknown" : "");
  if (excluded) p["exclude_project"] = excluded;
  if (f.minMessages > 0) p["min_messages"] = String(f.minMessages);
  if (f.maxMessages > 0) p["max_messages"] = String(f.maxMessages);
  if (f.minUserMessages > 0) {
    p["min_user_messages"] = String(f.minUserMessages);
  }
  if (!f.includeOneShot) p["include_one_shot"] = "false";
  if (f.includeAutomated || f.automatedFilterSet)
    p["include_automated"] = String(f.includeAutomated);
  const labels = joinLabelFilterParam(f.labels);
  if (labels) p[SESSION_LABEL_PARAM] = labels;
  const pr = f.pr.trim();
  if (pr) p[SESSION_PR_PARAM] = pr;
  return p;
}

export function hasDateFilters(f: Filters): boolean {
  return !!(f.date || f.dateFrom || f.dateTo);
}

export function splitExcludeProjectParam(raw: string | undefined): {
  hideUnknownProject: boolean;
  excludeProjects: string[];
} {
  const projects: string[] = [];
  const seen = new Set<string>();
  let hideUnknownProject = false;
  for (const value of (raw ?? "").split(",")) {
    const trimmed = value.trim();
    if (!trimmed) continue;
    if (trimmed === "unknown") {
      hideUnknownProject = true;
      continue;
    }
    if (seen.has(trimmed)) continue;
    seen.add(trimmed);
    projects.push(trimmed);
  }
  return {
    hideUnknownProject,
    excludeProjects: projects,
  };
}

/** Parse URL query params into a typed Filters object.
 *  Unknown/missing params fall back to defaults. */
export function parseFiltersFromParams(params: Record<string, string>): Filters {
  const minMsgs = parseInt(params["min_messages"] ?? "", 10);
  const maxMsgs = parseInt(params["max_messages"] ?? "", 10);
  const minUserMsgs = parseInt(params["min_user_messages"] ?? "", 10);

  const { hideUnknownProject: hideUnknown, excludeProjects } = splitExcludeProjectParam(
    params["exclude_project"],
  );
  let project = params["project"] ?? "";
  if (hideUnknown && project === "unknown") {
    project = "";
  }

  const oneShotParam = params["include_one_shot"];
  const includeOneShot = oneShotParam === undefined ? true : oneShotParam === "true";

  return {
    project,
    machine: params["machine"] ?? "",
    branch: params["git_branch"] ?? "",
    agent: params["agent"] ?? "",
    termination: parseTerminationStatuses((params["termination"] ?? "").replace(/\s/g, "")).join(
      ",",
    ),
    date: params["date"] ?? "",
    dateFrom: params["date_from"] ?? "",
    dateTo: params["date_to"] ?? "",
    recentlyActive: params["active_since"] === "true",
    hideUnknownProject: hideUnknown,
    excludeProjects,
    minMessages: Number.isFinite(minMsgs) ? minMsgs : 0,
    maxMessages: Number.isFinite(maxMsgs) ? maxMsgs : 0,
    minUserMessages: Number.isFinite(minUserMsgs) ? minUserMsgs : 0,
    includeOneShot,
    includeAutomated: params["include_automated"] === "true",
    automatedFilterSet: params["include_automated"] !== undefined,
    labels: splitLabelFilterParam(params[SESSION_LABEL_PARAM]),
    pr: (params[SESSION_PR_PARAM] ?? "").trim(),
  };
}
