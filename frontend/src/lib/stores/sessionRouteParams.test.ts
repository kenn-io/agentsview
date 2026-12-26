import { describe, expect, it } from "vite-plus/test";
import {
  SESSION_FILTER_KEYS,
  hasFilterParams,
  hasSessionRouteDateIntent,
  joinLabelFilterParam,
  parseWindowDaysParam,
  routeParamsFromSearch,
  searchFromRouteParams,
  splitLabelFilterParam,
  sessionDateIntentCleared,
  sessionRouteParamsForDetailExit,
  sessionRouteParamsForFilters,
} from "./sessionRouteParams.js";

describe("session route params", () => {
  it("preserves rolling intent when materialized date bounds still match", () => {
    const params = sessionRouteParamsForFilters(
      {
        date_from: "2026-05-21",
        date_to: "2026-06-20",
        project: "agentsview",
      },
      {
        date_from: "2026-05-21",
        date_to: "2026-06-20",
        window_days: "30",
      },
      new Date(2026, 5, 20, 12),
    );

    expect(params).toEqual({
      date_from: "2026-05-21",
      date_to: "2026-06-20",
      project: "agentsview",
      window_days: "30",
    });
  });

  it("preserves direct rolling links during first materialized date writeback", () => {
    const params = sessionRouteParamsForFilters(
      {
        date_from: "2026-05-22",
        date_to: "2026-06-20",
      },
      { window_days: "30" },
      new Date(2026, 5, 20, 12),
    );

    expect(params).toEqual({
      date_from: "2026-05-22",
      date_to: "2026-06-20",
      window_days: "30",
    });
  });

  it("preserves stale materialized rolling links after date rollover", () => {
    const params = sessionRouteParamsForFilters(
      {
        date_from: "2026-05-22",
        date_to: "2026-06-20",
      },
      {
        date_from: "2026-05-21",
        date_to: "2026-06-19",
        window_days: "30",
      },
      new Date(2026, 5, 20, 12),
    );

    expect(params).toEqual({
      date_from: "2026-05-22",
      date_to: "2026-06-20",
      window_days: "30",
    });
  });

  it("does not preserve rolling intent for unrelated fixed dates", () => {
    const params = sessionRouteParamsForFilters(
      {
        date_from: "2026-01-01",
        date_to: "2026-01-31",
      },
      {
        date_from: "2026-05-20",
        date_to: "2026-06-19",
        window_days: "30",
      },
      new Date(2026, 5, 20, 12),
    );

    expect(params).toEqual({
      date_from: "2026-01-01",
      date_to: "2026-01-31",
    });
  });

  it("drops rolling intent when materialized date filters are cleared", () => {
    const params = sessionRouteParamsForFilters(
      { project: "agentsview" },
      {
        date_from: "2026-05-21",
        date_to: "2026-06-20",
        window_days: "30",
        project: "agentsview",
      },
      new Date(2026, 5, 20, 12),
    );

    expect(params).toEqual({ project: "agentsview" });
  });

  it("detects removed session date intent", () => {
    expect(
      sessionDateIntentCleared(
        {
          date_from: "2026-05-21",
          date_to: "2026-06-20",
          window_days: "30",
        },
        { project: "agentsview" },
      ),
    ).toBe(true);
    expect(
      sessionDateIntentCleared({ window_days: "30" }, { window_days: "30", project: "agentsview" }),
    ).toBe(false);
    expect(sessionDateIntentCleared({ project: "agentsview" }, { project: "agentsview" })).toBe(
      false,
    );
  });

  it("only treats window_days as session date intent on sessions routes", () => {
    expect(
      hasSessionRouteDateIntent("sessions", {
        window_days: "30",
      }),
    ).toBe(true);
    expect(
      hasSessionRouteDateIntent("usage", {
        window_days: "30",
      }),
    ).toBe(false);
    expect(
      hasSessionRouteDateIntent("quality", {
        window_days: "30",
      }),
    ).toBe(false);
  });

  it("prefers direct detail URL params over saved filters on exit", () => {
    const params = sessionRouteParamsForDetailExit(
      { project: "saved", agent: "codex" },
      { project: "direct", window_days: "14", msg: "stale" },
    );

    expect(params).toEqual({
      project: "direct",
      window_days: "14",
    });
  });

  it("tracks rolling window and termination as session route params", () => {
    expect(SESSION_FILTER_KEYS.has("window_days")).toBe(true);
    expect(SESSION_FILTER_KEYS.has("termination")).toBe(true);
  });

  it("treats label and pull request params as session filter deep links", () => {
    expect(hasFilterParams({ label: "ticket=example" })).toBe(true);
    expect(hasFilterParams({ pr: "acme/widgets" })).toBe(true);
  });

  it("rejects unrepresentable window_days values", () => {
    expect(parseWindowDaysParam("30")).toBe(30);
    expect(parseWindowDaysParam("1000000000")).toBeNull();
  });
});

describe("label filter params", () => {
  it("round-trips labels containing commas and query metacharacters", () => {
    const labels = ["ticket=example", "role=reviewer, lead", "a&b=c#d"];
    const query = searchFromRouteParams({ label: joinLabelFilterParam(labels) }).toString();
    const search = new URLSearchParams(query);
    const params = routeParamsFromSearch(search);

    expect(search.getAll("label")).toEqual(labels);
    expect(splitLabelFilterParam(params.label)).toEqual(labels);
  });

  it("drops blank and duplicate labels", () => {
    expect(joinLabelFilterParam([" a ", "", "a", "b"])).toBe("a\nb");
    expect(splitLabelFilterParam(undefined)).toEqual([]);
    expect(splitLabelFilterParam("")).toEqual([]);
  });

  it("writes no label key when there are no labels", () => {
    expect(searchFromRouteParams({ label: "", project: "p" }).toString()).toBe("project=p");
  });
});
