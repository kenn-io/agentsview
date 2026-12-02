<script lang="ts">
  import { SegmentedControl, type SegmentedControlOption } from "@kenn-io/kit-ui";
  import { getLocale, m } from "../../i18n/index.js";
  import { settings } from "../../stores/settings.svelte.js";

  type Row = "open" | "background";

  // Values are the server's Go duration text, so a saved choice matches
  // its option exactly.
  const OPEN_CHOICES = [
    { value: "1s", seconds: 1 },
    { value: "5s", seconds: 5 },
    { value: "30s", seconds: 30 },
    { value: "1m0s", seconds: 60 },
  ];
  const BACKGROUND_CHOICES = [
    { value: "0s", seconds: 0 },
    { value: "1m0s", seconds: 60 },
    { value: "5m0s", seconds: 300 },
    { value: "10m0s", seconds: 600 },
  ];

  const GO_UNIT_SECONDS: Record<string, number> = {
    h: 3600,
    m: 60,
    s: 1,
    ms: 1e-3,
    us: 1e-6,
    µs: 1e-6,
    ns: 1e-9,
  };

  /** Seconds in a Go duration string such as "30m0s", or null. */
  function durationSeconds(text: string): number | null {
    const parts = [...text.matchAll(/(\d+(?:\.\d+)?)(h|ms|m|s|us|µs|ns)/g)];
    if (parts.length === 0 || parts.map((p) => p[0]).join("") !== text) return null;
    return parts.reduce((sum, [, n, unit]) => sum + Number(n) * (GO_UNIT_SECONDS[unit ?? ""] ?? 0), 0);
  }

  /** Short units keep four segments inside a 320px-wide row. */
  function formatSeconds(seconds: number, unitDisplay: "short" | "long" = "short"): string {
    const [value, unit] =
      seconds >= 3600 && seconds % 3600 === 0
        ? [seconds / 3600, "hour"]
        : seconds >= 60 && seconds % 60 === 0
          ? [seconds / 60, "minute"]
          : [seconds, "second"];
    return new Intl.NumberFormat(getLocale(), {
      style: "unit",
      unit,
      unitDisplay,
    }).format(value);
  }

  /** The fixed choices, plus a saved value outside them shown as its raw text. */
  function withSaved(
    choices: SegmentedControlOption[],
    saved: string,
  ): SegmentedControlOption[] {
    if (!saved || choices.some((choice) => choice.value === saved)) return choices;
    return [...choices, { value: saved, label: saved }];
  }

  const idleSeconds = $derived(durationSeconds(settings.syncIdleAfter) ?? 0);

  const openOptions = $derived(
    withSaved(
      OPEN_CHOICES.map((c) => ({ value: c.value, label: formatSeconds(c.seconds) })),
      settings.syncInterval,
    ),
  );

  const backgroundOptions = $derived(
    withSaved(
      BACKGROUND_CHOICES.filter((c) => c.seconds === 0 || idleSeconds <= 0 || c.seconds <= idleSeconds)
        .map((c) => ({
          value: c.value,
          label: c.seconds === 0 ? m.settings_sync_same_as_open() : formatSeconds(c.seconds),
        })),
      settings.backgroundSyncInterval,
    ),
  );

  let pending: { row: Row; value: string } | null = $state(null);
  let failed: { row: Row; message: string } | null = $state(null);

  const disabled = $derived(settings.saving || settings.readOnly);

  async function choose(row: Row, value: string) {
    const current = row === "open" ? settings.syncInterval : settings.backgroundSyncInterval;
    if (value === current || disabled) return;
    pending = { row, value };
    failed = null;
    const saved = await settings.save(
      row === "open" ? { sync_interval: value } : { background_sync_interval: value },
    );
    if (!saved) {
      failed = { row, message: settings.saveError ?? m.settings_save_failed() };
    }
    pending = null;
  }

  function shown(row: Row, saved: string): string {
    return pending?.row === row ? pending.value : saved;
  }
</script>

<div class="sync-settings">
  <div class="setting-row option-row">
    <span class="setting-label">{m.settings_sync_open()}</span>
    <div class="control-stack">
      <SegmentedControl
        options={openOptions}
        value={shown("open", settings.syncInterval)}
        ariaLabel={m.settings_sync_open()}
        {disabled}
        onchange={(value) => void choose("open", value)}
      />
      {#if failed?.row === "open"}
        <p class="setting-error" role="alert">{failed.message}</p>
      {/if}
    </div>
  </div>
  <div class="setting-row option-row">
    <span class="setting-label">{m.settings_sync_background()}</span>
    <div class="control-stack">
      <SegmentedControl
        options={backgroundOptions}
        value={shown("background", settings.backgroundSyncInterval)}
        ariaLabel={m.settings_sync_background()}
        {disabled}
        onchange={(value) => void choose("background", value)}
      />
      {#if idleSeconds > 0}
        <p class="setting-hint">
          {m.settings_sync_idle_hint({ duration: formatSeconds(idleSeconds, "long") })}
        </p>
      {/if}
      {#if failed?.row === "background"}
        <p class="setting-error" role="alert">{failed.message}</p>
      {/if}
    </div>
  </div>
</div>

<style>
  /* Rows use the shared settings grid from SettingsPage, built like the
     tool-result image policy row. */
  .sync-settings {
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
  }

  .setting-label,
  .control-stack {
    align-self: baseline;
  }

  .control-stack {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
    width: 100%;
    min-width: 0;
  }

  .setting-hint,
  .setting-error {
    margin: 0;
    font-size: 11px;
    line-height: 1.4;
  }

  /* Narrow enough that the English hint breaks between its two sentences. */
  .setting-hint {
    max-width: 300px;
    color: var(--text-muted);
  }

  .setting-error {
    color: var(--accent-red);
  }

  @media (max-width: 640px) {
    .control-stack {
      align-items: stretch;
    }

    .option-row :global(.kit-segmented) {
      width: 100%;
    }

    /* Segments share the row by their label widths, and a label too long
       for its share ("Same as open") wraps onto a second line. */
    .option-row :global(.kit-segmented__btn) {
      flex: 1 1 auto;
      min-width: 0;
      padding-inline: 6px;
      white-space: normal;
      line-height: 1.2;
    }

    /* Below the 300px cap, even out the lines so the last word isn't
       left alone on its own line. */
    .setting-hint {
      text-wrap: balance;
    }
  }
</style>
