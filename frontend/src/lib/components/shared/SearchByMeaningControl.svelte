<script lang="ts">
  import type { Snippet } from "svelte";
  import {
    Button,
    formatSize,
    SearchByMeaningHint,
    SearchByMeaningRow,
    type SearchByMeaningState,
  } from "@kenn-io/kit-ui";
  import { EmbeddingsService, type VectorBuildStatus } from "../../api/generated/index.js";
  import { ApiError } from "../../api/runtime.js";
  import { getLocale, m } from "../../i18n/index.js";
  import { searchStore } from "../../stores/search.svelte.js";

  let {
    status,
    hint = false,
    offerTurnOff = false,
    onchange = () => {},
    extra,
  }: {
    status: VectorBuildStatus | null;
    hint?: boolean;
    offerTurnOff?: boolean;
    onchange?: () => void;
    /** Rendered under the row, ahead of the stacked Turn off button. */
    extra?: Snippet;
  } = $props();
  let error = $state<string | null>(null);
  let turningOff = $state(false);
  const setup = $derived(status?.setup);
  const rowState = $derived.by((): SearchByMeaningState => {
    if (setup?.busy || setup?.installing)
      return {
        kind: "downloading",
        doneBytes: setup?.downloaded_bytes ?? 0,
        totalBytes: setup?.total_bytes ?? 0,
      };
    if (status?.running)
      return {
        kind: "indexing",
        done: status.done,
        total: status.total,
        etaMs: status.estimate_ready ? status.eta_milliseconds : undefined,
      };
    if (setup?.action === "turn-on" || !setup?.enabled)
      return setup?.missing_bytes && setup.provider === "built-in"
        ? { kind: "off", downloadBytes: setup.missing_bytes }
        : { kind: "downloaded" };
    if (setup.provider === "ollama") return { kind: "ollama" };
    return { kind: "on" };
  });
  const showTurnOff = $derived(
    offerTurnOff && setup?.can_turn_off && rowState.kind !== "downloading",
  );
  // Turn on approves only the download the row or hint shows; the server declines a larger one.
  const shownBytes = $derived(setup?.provider === "built-in" ? (setup.missing_bytes ?? 0) : 0);
  const downloadLabel = $derived(
    m.meaning_download({ size: formatSize(setup?.missing_bytes ?? 0, getLocale()) }),
  );
  const labels = $derived({
    name: m.meaning_name(),
    off: m.meaning_off(),
    on: setup?.server ? m.meaning_on_server({ server: setup.server }) : m.meaning_on(),
    ollama: m.meaning_ollama(),
    turningOn: m.meaning_turning_on(),
    turnOn: m.meaning_turn_on(),
    download: m.meaning_download({ size: "{size}" }),
    downloaded:
      setup?.provider === "ollama"
        ? m.meaning_uses_ollama()
        : setup?.provider === "configured"
          ? m.meaning_configured()
          : m.meaning_downloaded(),
    // An Ollama setup prints no line: nothing switches providers.
    keepsIndex: "",
    downloading: m.meaning_downloading({ done: "{done}", total: "{total}" }),
    indexing: m.meaning_indexing({ done: "{done}", total: "{total}", items: "{items}" }),
    timeLeft: m.meaning_time_left({ time: "{time}" }),
    meanwhile: m.meaning_meanwhile(),
    underMinute: m.meaning_under_minute(),
    aboutTime: m.meaning_about_time({ time: "{time}" }),
    progress: m.meaning_progress(),
    hint:
      setup?.provider === "built-in" && setup.missing_bytes > 0
        ? `${m.meaning_hint()} · ${downloadLabel}`
        : m.meaning_hint(),
  });
  async function activate() {
    if (setup?.action !== "turn-on") return;
    error = null;
    try {
      await EmbeddingsService.postApiV1EmbeddingsSetup({ approved_bytes: shownBytes }).catch(
        (e) => {
          if (!(e instanceof ApiError && e.status === 409)) throw e;
        },
      );
      onchange();
    } catch (e) {
      error = e instanceof Error ? e.message : m.settings_embeddings_load_failed();
    }
  }
  async function turnOff() {
    error = null;
    turningOff = true;
    try {
      await EmbeddingsService.deleteApiV1EmbeddingsSetup();
      if (searchStore.mode === "semantic") searchStore.setMode("fulltext");
      onchange();
    } catch (e) {
      error = e instanceof Error ? e.message : m.settings_embeddings_load_failed();
    } finally {
      turningOff = false;
    }
  }
</script>

{#if setup}
  {#if hint}
    {#if setup.action === "turn-on" && !setup.busy}
      <SearchByMeaningHint {labels} onturnon={() => void activate()} />
    {/if}
  {:else}
    <div
      class="status-row"
      class:status-row--action={showTurnOff}
      class:status-row--top={rowState.kind === "indexing"}
    >
      <SearchByMeaningRow
        state={rowState}
        {labels}
        locale={getLocale()}
        readonly={!setup.action || !!setup.error}
        itemNoun={m.meaning_chunks({ count: status?.total ?? 0 })}
        onturnon={() => void activate()}
        onusebuiltin={() => {}}
      />
      {@render extra?.()}
      {#if showTurnOff}
        <Button
          size="sm"
          tone="neutral"
          surface="outline"
          label={m.meaning_turn_off()}
          disabled={turningOff}
          onclick={() => void turnOff()}
        />
      {/if}
    </div>
  {/if}
  {#if error || setup.error}
    <div class="setup-error">
      <p role="alert">{error || setup.error}</p>
      {#if setup.error && setup.action}
        <Button size="sm" label={m.shared_retry()} onclick={() => void activate()} />
      {/if}
    </div>
  {/if}
{/if}

<style>
  .status-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: var(--space-3) var(--space-5);
    align-items: center;
  }
  .status-row--action {
    grid-template-columns: minmax(0, 1fr) max-content;
  }
  .status-row--action > :global(.kit-button) {
    grid-column: 2;
    grid-row: 1;
  }
  /* Indexing makes the row taller than its title line: keep the button on
     that line, and the line as tall as the button so they share a center. */
  .status-row--top {
    align-items: start;
  }
  .status-row--action.status-row--top :global(.kit-search-by-meaning__name) {
    display: flex;
    align-items: center;
    min-height: var(--control-height-sm);
  }
  @media (max-width: 640px) {
    /* Sets the stacked button apart from what follows, so it reads as the row's. */
    .status-row--action {
      grid-template-columns: minmax(0, 1fr);
      margin-bottom: var(--space-3);
    }
    .status-row--action > :global(.kit-button) {
      grid-column: auto;
      grid-row: auto;
      justify-self: start;
    }
  }
  .setup-error {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--space-3);
  }
  .setup-error p {
    margin: 0;
  }
</style>
