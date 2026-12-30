<script lang="ts">
  import { Card } from "@kenn-io/kit-ui";

  /**
   * One KPI card for every analytics summary row: value above label, an
   * optional sublabel (one line, or wrapping when `subLines` is 2), and three
   * value sizes. `lead` is the one or two figures a row is about,
   * `standard` the supporting metrics, and `context` the plain counts
   * (projects, models, days) that read quieter.
   */
  type Tier = "lead" | "standard" | "context";

  let {
    value,
    label,
    sub = "",
    tier = "standard",
    featured = false,
    subLines = 1,
    error = false,
    class: className = "",
    note,
  }: {
    value: string;
    label: string;
    sub?: string;
    tier?: Tier;
    featured?: boolean;
    /** 2 lets a long breakdown wrap instead of truncating. The card
     * reserves two lines whether or not the text needs them, so the
     * row's height does not change when the breakdown does; very narrow
     * cards wrap further rather than hide part of it. */
    subLines?: 1 | 2;
    error?: boolean;
    class?: string;
    /** A muted line under the sublabel, with an optional action link. */
    note?: { prefix?: string; action: string; title?: string; onAction: () => void };
  } = $props();

  const classes = $derived(
    [
      "card",
      "stat-card",
      tier,
      featured ? "featured" : "",
      subLines === 2 ? "sub-two-lines" : "",
      className,
    ]
      .filter(Boolean)
      .join(" "),
  );
</script>

<Card level="default" padding="none" class={classes}>
  <span class="card-value" class:error>{error ? "--" : value}</span>
  <span class="card-label" title={label}>{label}</span>
  {#if sub && !error}
    <span class="card-sub" title={sub}>{sub}</span>
  {/if}
  {#if note && !error}
    <span class="card-note">
      {#if note.prefix}
        {note.prefix}{" "}<span class="card-note-tail">
          ·
          <button type="button" class="card-note-action" title={note.title} onclick={note.onAction}>
            {note.action}
          </button>
        </span>
      {:else}
        <button type="button" class="card-note-action" title={note.title} onclick={note.onAction}>
          {note.action}
        </button>
      {/if}
    </span>
  {/if}
</Card>

<style>
  /* Fixed line boxes keep every card 64px tall, with or without a
     sublabel, so wrapped rows line up. Three classes outrank kit-ui's
     scoped padding and surface rules. */
  :global(.kit-card.stat-card.card) {
    flex: 1;
    min-width: 120px;
    min-height: 64px;
    box-sizing: border-box;
    padding: 5px 10px;
    display: flex;
    flex-direction: column;
    gap: 1px;
  }

  /* Room for a second sublabel line (12px). */
  :global(.kit-card.stat-card.sub-two-lines) {
    min-height: 78px;
  }

  :global(.stat-card > .kit-card__body) {
    display: contents;
  }

  /* The featured total keeps the neutral selected surface, not an
     accent outline that reads as a clickable choice. */
  :global(.kit-card.stat-card.featured) {
    background: var(--stat-card-selected-bg);
    border-color: color-mix(in srgb, var(--text-primary) 24%, var(--bg-surface));
    box-shadow: none;
  }

  /* A card is large, so it takes a lighter step than the small selected
     segments, but light still needs a visible tint: the plain surface
     matched every neighbouring card. */
  :global(:root:not(.dark)) {
    --stat-card-selected-bg: color-mix(in srgb, var(--text-primary) 6%, var(--bg-surface));
  }

  :global(:root.dark) {
    --stat-card-selected-bg: color-mix(in srgb, var(--text-primary) 9%, var(--bg-surface));
  }

  :global(.kit-card.stat-card.context) {
    border-color: var(--border-muted);
    box-shadow: none;
  }

  .card-value {
    font-size: 18px;
    line-height: 22px;
    font-weight: 600;
    color: var(--text-primary);
    font-variant-numeric: tabular-nums;
    letter-spacing: -0.01em;
    white-space: nowrap;
  }

  :global(.stat-card.lead) .card-value {
    font-size: 20px;
  }

  :global(.stat-card.context) .card-value {
    font-size: 16px;
  }

  .card-value.error {
    color: var(--text-muted);
  }

  .card-label,
  .card-sub {
    font-size: 11px;
    line-height: 14px;
    min-width: 0;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  /* Breakdowns such as "95 interactive / 79 subagents / 683 automated"
     wrap instead of hiding their last part. */
  :global(.stat-card.sub-two-lines) .card-sub {
    white-space: pre-line;
  }

  .card-label {
    font-weight: 500;
    color: var(--text-secondary);
  }

  /* Sublabels sit one size step below labels, in muted ink, with a small
     gap so the detail reads as a note under the label rather than a
     second label. Context cards are quieter through their smaller value,
     not a muted label. 22 + 1 + 14 + 1 + 2 + 12, padding, and borders
     keep 64px. */
  .card-sub {
    margin-top: 2px;
    font-size: 10px;
    line-height: 12px;
    color: var(--text-muted);
  }

  .card-note {
    font-size: 10px;
    line-height: 12px;
    color: var(--text-muted);
    min-width: 0;
  }

  /* The separator stays with its action when the line wraps. */
  .card-note-tail {
    white-space: nowrap;
  }

  .card-note-action {
    padding: 0;
    border: 0;
    border-bottom: 1px dotted var(--text-muted);
    background: none;
    color: var(--text-secondary);
    font: inherit;
    cursor: pointer;
  }

  .card-note-action:hover {
    color: var(--accent-blue, var(--text-primary));
  }
</style>
