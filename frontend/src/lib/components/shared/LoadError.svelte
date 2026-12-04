<script lang="ts">
  import { Button, Notice } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import type { ErrorKind } from "../../utils/telemetry.js";

  interface Props {
    /** The failure detail, usually the server's error message. */
    message: string;
    /** The heading. Defaults to "Failed to load". */
    label?: string;
    /** Retries the failed read. Omit when nothing can retry it. */
    onRetry?: () => void;
    /** Reports the shown error to telemetry under this kind. */
    telemetry?: ErrorKind;
    class?: string;
  }

  let { message, label = m.shared_failed_to_load(), onRetry = undefined, telemetry = undefined, class: className = "" }: Props =
    $props();

  const detail = $derived(message && message !== label ? message : undefined);
</script>

<!-- The failed-load card for every page and panel: a kit-ui error Notice,
     announced as an alert, with Retry when the read can be repeated. It
     replaces content that never loaded, and sits above content kept from
     an earlier load when a refresh fails. -->
<div class="load-error {className}" {@attach errorTelemetry(telemetry, message)}>
  <Notice tone="error" toneLabel={label} icon={dot} children={detail || onRetry ? body : undefined} />
</div>

<!-- The error dot, centered on the heading's first line. Notice colors
     its icon slot with the tone's accent. -->
{#snippet dot()}<span class="load-error__dot"></span>{/snippet}

<!-- Retry sits under the detail as a kit-ui Button, so it reads as a control
     rather than as text at the card's far edge. -->
{#snippet body()}
  {#if detail}<p class="load-error__detail">{detail}</p>{/if}
  {#if onRetry}
    <div class="load-error__actions">
      <Button surface="soft" size="sm" onclick={onRetry}>{m.shared_retry()}</Button>
    </div>
  {/if}
{/snippet}

<style>
  /* Above content kept from an earlier load, the card keeps one step of
     space before it; alone it needs none. Zero specificity, so a caller's
     class (a flex or grid gap, say) overrides it. */
  :global(:where(.load-error:not(:last-child))) {
    margin-bottom: var(--space-5);
  }

  .load-error__dot {
    width: 8px;
    height: 8px;
    margin-top: calc((var(--font-size-xs) * 1.4 - 8px) / 2);
    border-radius: 50%;
    background: currentColor;
    box-shadow: 0 0 0 3px color-mix(in srgb, currentColor 16%, transparent);
  }

  .load-error__detail {
    margin: 0;
  }

  .load-error__detail + .load-error__actions {
    margin-top: var(--space-3);
  }
</style>
