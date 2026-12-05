// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { UsageService } from "../../api/generated/index.js";
import type { UsageSummaryResponse } from "../../api/generated/index.js";
import { testMoney } from "../../test/money.js";
import { usage } from "../../stores/usage.svelte.js";
import CacheEfficiencyPanel from "./CacheEfficiencyPanel.svelte";

let component: ReturnType<typeof mount> | undefined;

function emptyUsageSummary(): UsageSummaryResponse {
  return {
    from: "2026-07-01",
    to: "2026-07-01",
    projects: {},
    totals: {
      inputTokens: 0,
      cacheCreationTokens: 0,
      cacheReadTokens: 0,
      outputTokens: 0,
      totalCost: testMoney(0),
      cacheSavings: testMoney(0),
    },
    daily: [],
    projectTotals: [],
    modelTotals: [],
    agentTotals: [],
    sessionCounts: { total: 0, byProject: {}, byAgent: {} },
    cacheStats: {
      cacheReadTokens: 0,
      cacheCreationTokens: 0,
      uncachedInputTokens: 0,
      outputTokens: 0,
      hitRate: 0,
      savingsVsUncached: testMoney(0),
    },
  };
}

afterEach(() => {
  if (component) {
    unmount(component);
    component = undefined;
  }
  usage.cancelInFlightReads();
  usage.summary = null;
  usage.errors.summary = null;
  vi.restoreAllMocks();
  document.body.innerHTML = "";
});

it("defers the no-token conclusion until the exact summary arrives", async () => {
  const exactSummary = emptyUsageSummary();
  const exact = Promise.withResolvers<UsageSummaryResponse>();
  vi.spyOn(UsageService, "getApiV1UsageSummary")
    .mockResolvedValueOnce({ ...exactSummary, catchingUp: true })
    .mockReturnValueOnce(exact.promise);
  usage.summary = null;
  const pending = usage.fetchSummary({ loadComparison: false });
  await vi.waitFor(() => expect(usage.catchingUp).toBe(true));

  component = mount(CacheEfficiencyPanel, { target: document.body });
  await tick();
  expect(document.body.textContent).not.toContain("No token data");

  exact.resolve(exactSummary);
  await pending;
  await tick();
  expect(document.body.textContent).toContain("No token data");
});
