<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { Button, Card } from "@kenn-io/kit-ui";
  import type { DbStatsOutcomeStats } from "../../api/generated/index.js";
  import { m } from "../../i18n/index.js";
  import GithubTokenForm from "../settings/GithubTokenForm.svelte";
  import PanelStatus from "./PanelStatus.svelte";

  interface Props {
    stats: DbStatsOutcomeStats | null;
    loading: boolean;
    unavailable?: boolean;
    backendAvailable: boolean | undefined;
    githubConfigured: boolean;
    error: string | null;
    /** True once the caller has asked for the GitHub lookups too. */
    includePullRequests: boolean;
    onIncludePullRequests: () => void;
    onRetry: () => void;
  }

  let {
    stats,
    loading,
    unavailable = false,
    backendAvailable,
    githubConfigured,
    error,
    includePullRequests,
    onIncludePullRequests,
    onRetry,
  }: Props = $props();

  interface Metric {
    label: string;
    value: number;
  }

  const metrics = $derived.by((): Metric[] => {
    if (!stats) return [];
    const out: Metric[] = [
      { label: m.analytics_outcome_repositories(), value: stats.repos_active },
      { label: m.analytics_outcome_commits(), value: stats.commits },
      { label: m.analytics_outcome_loc_added(), value: stats.loc_added },
      { label: m.analytics_outcome_loc_removed(), value: stats.loc_removed },
      { label: m.analytics_outcome_files_changed(), value: stats.files_changed },
    ];
    // Absent pull-request counts mean "not asked for, or gh not configured",
    // which is not the same as zero, so the cards stay off the page entirely.
    if (stats.prs_opened !== undefined) {
      out.push({
        label: m.analytics_outcome_prs_opened(),
        value: stats.prs_opened,
      });
    }
    if (stats.prs_merged !== undefined) {
      out.push({
        label: m.analytics_outcome_prs_merged(),
        value: stats.prs_merged,
      });
    }
    return out;
  });

  const skipped = $derived(stats?.skipped ?? []);
  const canLoad = $derived(backendAvailable === true && !unavailable);
  let addingToken = $state(false);
  // Set only by this form's own successful save, so a settings read that
  // finds a token leaves the form and its typed value in place.
  let tokenSaved = $state(false);
  let savedLine: HTMLElement | undefined = $state();

  // The saved line replaces the form and whatever had focus in it.
  $effect(() => {
    savedLine?.focus();
  });
</script>

<div class="outcome-container">
  <div class="outcome-header">
    <h3 class="chart-title">{m.analytics_outcome_title()}</h3>
    {#if canLoad && githubConfigured && !includePullRequests}
      <button
        class="outcome-load-prs"
        title={m.analytics_outcome_include_prs_hint()}
        onclick={onIncludePullRequests}
      >
        {m.analytics_outcome_include_prs()}
      </button>
    {/if}
  </div>

  <!-- Offer the token only when totals can load after the save. An open
       form stays through a filter change; its own save swaps it for a
       focused saved line. -->
  {#if canLoad && !githubConfigured}
    <div class="outcome-setup" class:with-action={!addingToken}>
      <span class="outcome-empty">{m.analytics_outcome_configure_github()}</span>
      {#if !addingToken}
        <Button
          class="outcome-add-token"
          size="sm"
          tone="info"
          surface="soft"
          label={m.analytics_outcome_add_github_token()}
          onclick={() => (addingToken = true)}
        />
      {/if}
    </div>
  {/if}
  {#if addingToken}
    {#if tokenSaved}
      <p class="outcome-token-saved" role="status" tabindex="-1" bind:this={savedLine}>
        {m.settings_github_token_saved()}
      </p>
    {:else}
      <div class="outcome-token-form">
        <GithubTokenForm
          autofocus
          onsaved={() => {
            tokenSaved = true;
            if (canLoad) onIncludePullRequests();
          }}
        />
      </div>
    {/if}
  {/if}

  {#if backendAvailable === false}
    <div class="outcome-empty">{m.analytics_outcome_backend_unavailable()}</div>
  {:else if unavailable}
    <div class="outcome-empty">{m.analytics_outcome_filters_unsupported()}</div>
  {:else if error}
    <PanelStatus hasData={stats !== null} pending={loading} {error} {onRetry} />
  {:else if backendAvailable === undefined || (loading && !stats)}
    <div class="outcome-loading">{m.analytics_outcome_loading()}</div>
  {:else if !stats}
    <div class="outcome-empty">{m.analytics_outcome_empty()}</div>
  {:else}
    <div class="outcome-cards">
      {#each metrics as item (item.label)}
        <Card level="default" padding="none" class="outcome-card">
          <span class="outcome-value">{formatCount(item.value)}</span>
          <span class="outcome-label">{item.label}</span>
        </Card>
      {/each}
    </div>
    {#if skipped.length > 0}
      <div class="outcome-partial">
        <span class="outcome-partial-title">{m.analytics_outcome_partial()}</span>
        <ul class="outcome-partial-list">
          {#each skipped as entry (entry.repo + entry.op)}
            <li>
              {m.analytics_outcome_partial_entry({
                repo: entry.repo,
                op: entry.op,
                reason: entry.reason,
              })}
            </li>
          {/each}
        </ul>
      </div>
    {/if}
  {/if}
</div>

<style>
  .outcome-container {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .outcome-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }

  .chart-title {
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
    margin: 0;
  }

  .outcome-cards {
    display: flex;
    gap: 8px;
    flex-wrap: wrap;
  }

  .outcome-cards :global(.outcome-card) {
    flex: 1;
    min-width: 120px;
    padding: 12px;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .outcome-cards :global(.outcome-card > .kit-card__body) {
    display: contents;
  }

  .outcome-value {
    font-size: 20px;
    font-weight: 600;
    color: var(--text-primary);
    line-height: 1.2;
  }

  .outcome-label {
    font-size: 11px;
    color: var(--text-muted);
    font-weight: 500;
  }

  .outcome-empty,
  .outcome-loading {
    font-size: 11px;
    color: var(--text-muted);
  }

  .outcome-setup {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }

  /* The action belongs to the sentence above it, so the larger gap
     goes below it, before the cards. */
  .outcome-setup.with-action {
    margin-bottom: 8px;
  }

  /* Touch type grows kit-ui's sm text to 15px, louder than the 11px
     sentence; keep the desktop sm size. */
  .outcome-setup :global(.outcome-add-token) {
    font-size: 12px;
  }

  /* Settings' width and control text size for the field and button,
     rather than the panel's full width and touch type. The bottom margin
     is more than the form's own field-to-error gap, so an error stays
     with the field rather than the cards. */
  .outcome-token-form {
    margin-bottom: 8px;
    max-width: 480px;
    --kit-control-font-size: 12px;
  }

  .outcome-token-saved {
    margin: 0 0 8px;
    font-size: 11px;
    color: var(--accent-green, #22c55e);
  }

  .outcome-partial {
    font-size: 11px;
    color: var(--accent-orange);
  }

  .outcome-partial-title {
    font-weight: 600;
  }

  .outcome-partial-list {
    margin: 2px 0 0;
    padding-left: 16px;
  }
</style>
