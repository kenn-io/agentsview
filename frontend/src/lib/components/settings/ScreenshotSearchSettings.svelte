<script lang="ts">
  import { SearchByMeaningRow, type SearchByMeaningState } from "@kenn-io/kit-ui";
  import { onMount } from "svelte";
  import { formatDateTime, getLocale, m } from "../../i18n/index.js";
  import { ImageTextService, type ImagetextImageTextStatus } from "../../api/generated/index";
  import { ApiError, isAbortError } from "../../api/runtime.js";
  import { failureMessage } from "../../utils/failure.js";
  import { formatFullCount } from "../../utils/format.js";
  import { LatestRead } from "../../utils/latest-read.js";
  import LoadError from "../shared/LoadError.svelte";

  const ACTIVE_POLL_MS = 5000;
  const IDLE_POLL_MS = 60_000;

  let status = $state<ImagetextImageTextStatus | null>(null);
  let unavailableReason = $state<string | null>(null);
  let loadError = $state<string | null>(null);
  let saveError = $state<string | null>(null);
  let saving = $state(false);

  let timer: ReturnType<typeof setTimeout> | null = null;
  let disposed = false;
  const statusRead = new LatestRead();

  const downloading = $derived(!!status?.enabled && status.download_bytes > 0);
  const paused = $derived(!!status?.enabled && status.paused);

  const readError = $derived(
    status?.last_failure
      ? m.settings_screenshots_failed({
          time: formatDateTime(status.last_failure.at, { timeStyle: "short" }),
          error: status.last_failure.message,
        })
      : null,
  );

  function formatSize(bytes: number): string {
    const gigabytes = bytes >= 1_000_000_000;
    return new Intl.NumberFormat(getLocale(), {
      style: "unit",
      unit: gigabytes ? "gigabyte" : "megabyte",
      maximumFractionDigits: gigabytes ? 1 : 0,
    }).format(bytes / (gigabytes ? 1_000_000_000 : 1_000_000));
  }

  function formatTimeLeft(ms: number): string {
    if (ms < 60_000) return m.meaning_under_minute();
    let minutes = Math.round(ms / 60_000);
    if (minutes >= 60) minutes = Math.round(ms / 600_000) * 10;
    const unit = (value: number, name: "hour" | "minute") =>
      new Intl.NumberFormat(getLocale(), {
        style: "unit",
        unit: name,
        unitDisplay: "long",
      }).format(value);
    const parts: string[] = [];
    if (minutes >= 60) parts.push(unit(Math.floor(minutes / 60), "hour"));
    if (minutes % 60 > 0) parts.push(unit(minutes % 60, "minute"));
    const time = new Intl.ListFormat(getLocale(), { type: "unit", style: "narrow" }).format(parts);
    return m.meaning_about_time({ time });
  }

  function offLine(s: ImagetextImageTextStatus): string {
    if (s.configured) return m.meaning_configured();
    if (s.download_bytes > 0) {
      const size = formatSize(s.download_bytes);
      return s.tiny
        ? m.settings_screenshots_download_tiny({ size })
        : m.settings_screenshots_download({ size });
    }
    return s.tiny ? m.settings_screenshots_downloaded_tiny() : m.meaning_downloaded();
  }

  function onLine(s: ImagetextImageTextStatus): string {
    // A paused scan stops short, so its count is partial.
    if (s.scanning) return s.paused ? "" : m.settings_screenshots_scanning();
    if (s.left <= 0) return "";
    const left = m.settings_screenshots_left({
      count: s.left,
      countLabel: formatFullCount(s.left),
    });
    if (s.paused) return left;
    if (s.eta_milliseconds <= 0) return left;
    return `${left} · ${formatTimeLeft(s.eta_milliseconds)}`;
  }

  // The kit row has no state for this section, so each of its states stands in
  // for one of ours with this section's words.
  const rowState = $derived.by((): SearchByMeaningState => {
    if (downloading) return { kind: "downloading", doneBytes: 0, totalBytes: 0 };
    return { kind: status?.enabled && !status.paused ? "ollama" : "downloaded" };
  });

  const labels = $derived.by(() => {
    const s = status;
    return {
      name: m.settings_screenshots_title(),
      off: paused ? m.settings_screenshots_paused() : m.meaning_off(),
      ollama: m.meaning_on(),
      turningOn: m.meaning_turning_on(),
      turnOn: paused ? m.settings_screenshots_resume() : m.meaning_turn_on(),
      useBuiltIn: m.settings_screenshots_pause(),
      downloaded: s ? (s.enabled ? onLine(s) : offLine(s)) : "",
      keepsIndex: s ? onLine(s) : "",
      meanwhile: s
        ? m.settings_screenshots_downloading({ size: formatSize(s.download_bytes) })
        : "",
      progress: m.settings_screenshots_title(),
    };
  });

  function clearTimer(): void {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
  }

  function schedule(): void {
    clearTimer();
    if (disposed || saving || unavailableReason !== null || document.hidden) return;
    const active =
      downloading || (!!status?.enabled && !paused && (status.scanning || status.left > 0));
    timer = setTimeout(() => void refresh(), active ? ACTIVE_POLL_MS : IDLE_POLL_MS);
  }

  async function refresh(): Promise<void> {
    const signal = statusRead.begin();
    try {
      const next = await ImageTextService.getApiV1ImageText({ signal });
      if (disposed || !statusRead.isCurrent(signal)) return;
      status = next;
      loadError = null;
    } catch (e) {
      if (disposed || isAbortError(e) || !statusRead.isCurrent(signal)) return;
      if (e instanceof ApiError && e.status === 501) {
        unavailableReason = e.message;
        status = null;
      } else {
        loadError = failureMessage(e);
      }
    }
    if (statusRead.finish(signal)) schedule();
  }

  async function setPaused(next: boolean): Promise<void> {
    saving = true;
    saveError = null;
    clearTimer();
    // A read still under way would answer with the state from before this change.
    statusRead.cancel();
    try {
      const result = await ImageTextService.putApiV1ImageText({ paused: next });
      if (disposed) return;
      status = result;
      loadError = null;
    } catch (e) {
      if (disposed) return;
      saveError = failureMessage(e);
    } finally {
      saving = false;
    }
    schedule();
  }

  function onVisibilityChange(): void {
    clearTimer();
    if (document.hidden) {
      statusRead.cancel();
    } else if (!saving && unavailableReason === null) {
      void refresh();
    }
  }

  onMount(() => {
    void refresh();
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      disposed = true;
      statusRead.cancel();
      clearTimer();
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  });
</script>

<div class="screenshot-search">
  {#if unavailableReason !== null}
    <p class="unavailable">{unavailableReason}</p>
  {:else if status}
    <fieldset disabled={saving}>
      <SearchByMeaningRow
        state={rowState}
        {labels}
        locale={getLocale()}
        itemNoun=""
        onturnon={() => void setPaused(false)}
        onusebuiltin={() => void setPaused(true)}
      />
    </fieldset>
    {#if saveError || loadError}
      <p class="error" role="alert">{saveError || loadError}</p>
    {/if}
    {#if readError}
      <p class="error" role="alert">{readError}</p>
    {/if}
  {:else if loadError !== null}
    <LoadError message={loadError} onRetry={() => void refresh()} />
  {/if}
</div>

<style>
  .screenshot-search {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
  }

  fieldset {
    min-width: 0;
    margin: 0;
    padding: 0;
    border: 0;
  }

  .unavailable {
    margin: 0;
    font-size: 12px;
    color: var(--text-muted);
  }

  .error {
    margin: 0;
    font-size: var(--font-size-xs);
    color: var(--accent-red, #ef4444);
    overflow-wrap: anywhere;
  }
</style>
