import { MetadataService } from "../api/generated/index.js";
import type { DbStatsOutcomeStats } from "../api/generated/index.js";
import { failureCode, type FailureCode } from "../api/runtime.js";
import { LatestRead } from "../utils/latest-read.js";
import { panelReads } from "../utils/limit.js";

/** The window the totals are read for. */
export interface OutcomeWindow {
  since: string;
  until: string;
  timezone?: string;
  agent?: string;
  includeProject?: string[];
  excludeProject?: string[];
  includeOneShot?: boolean;
  includeAutomated?: boolean;
}

type FetchStats = typeof MetadataService.getApiV1SessionStats;

/**
 * Reads the git and GitHub outcome totals for a window.
 *
 * The API has always accepted `include_git_outcomes` and
 * `include_github_outcomes`; nothing in the UI asked for them, so commits and
 * pull requests were reachable from the command line only.
 *
 * The two flags are kept apart on purpose. The git side reads local history.
 * The GitHub side shells out to `gh` once per discovered repository and can
 * take minutes, so it is requested only when the reader asks for it.
 */
export class OutcomeTotalsStore {
  stats = $state<DbStatsOutcomeStats | null>(null);
  loading = $state(false);
  error = $state<string | null>(null);
  /** The code of that failure; read only where error is set. */
  errorCode = $state<FailureCode>(null);
  includePullRequests = $state(false);
  pullRequestLookupFailed = $derived(
    this.includePullRequests &&
      !this.loading &&
      (this.error !== null ||
        this.stats?.prs_opened == null ||
        this.stats?.prs_merged == null ||
        (this.stats?.skipped?.length ?? 0) > 0),
  );

  /** Cancels replaced reads; only the newest request may apply its result. */
  private readonly latest = new LatestRead();

  constructor(private readonly fetchStats: FetchStats = MetadataService.getApiV1SessionStats) {}

  /** Reads the git totals for the window, without the GitHub lookups. */
  async load(window: OutcomeWindow): Promise<void> {
    await this.read(window, false);
  }

  /** Reads the window again, with the pull-request lookups included. */
  async loadWithPullRequests(window: OutcomeWindow): Promise<void> {
    await this.read(window, true);
  }

  /** Reads the window again as last asked, keeping the failure shown until it settles. */
  async retry(window: OutcomeWindow): Promise<void> {
    const failure = this.error;
    const reading = this.read(window, this.includePullRequests);
    // read clears the error before its first await; restore it so the retry
    // button stays on the page, busy, until the new result replaces it.
    this.error = failure;
    await reading;
  }

  reset(): void {
    this.latest.cancel();
    this.stats = null;
    this.error = null;
    this.loading = false;
    this.includePullRequests = false;
  }

  private async read(window: OutcomeWindow, withPullRequests: boolean): Promise<void> {
    const signal = this.latest.begin();
    this.stats = null;
    this.error = null;
    this.loading = true;
    this.includePullRequests = withPullRequests;
    try {
      const response = await panelReads.run(
        () =>
          this.fetchStats(
            {
              since: window.since,
              until: window.until,
              timezone: window.timezone,
              agent: window.agent,
              include_project: window.includeProject,
              exclude_project: window.excludeProject,
              include_one_shot: window.includeOneShot,
              include_automated: window.includeAutomated,
              outcomes_only: true,
              include_git_outcomes: true,
              include_github_outcomes: withPullRequests,
            },
            { signal },
          ),
        signal,
      );
      if (!this.latest.isCurrent(signal)) return;
      // An absent block means the window had no repository to read, which is
      // not the same as a window with zero commits.
      this.stats = response.outcome_stats ?? null;
      this.error = null;
    } catch (cause) {
      if (!this.latest.isCurrent(signal)) return;
      this.stats = null;
      this.error = cause instanceof Error ? cause.message : String(cause);
      this.errorCode = failureCode(cause);
    } finally {
      if (this.latest.finish(signal)) this.loading = false;
    }
  }
}

export const outcomeTotals = new OutcomeTotalsStore();
