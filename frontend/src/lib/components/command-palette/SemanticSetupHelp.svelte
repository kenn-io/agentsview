<script lang="ts">
  import { resolvedBuildIds, resolvedBuildKey } from "./semanticSetupRetries.js";
  import { onMount } from "svelte";
  import { Button, CodeBlock, CopyCommand, Spinner } from "@kenn-io/kit-ui";
  import { getLocale, m } from "../../i18n/index.js";
  import { EmbeddingsService, type VectorBuildStatus } from "../../api/generated/index.js";
  import { ApiError, isAbortError } from "../../api/runtime.js";
  import SearchByMeaningControl from "../shared/SearchByMeaningControl.svelte";

  let setupStatus = $state<VectorBuildStatus | null>(null);

  interface Props {
    // Called when a build finishes successfully so the caller can re-run
    // the search that failed.
    onResolved: () => void;
    // The search's own 501 message. Most carry the generic "enable [vector]
    // ... run 'agentsview index embeddings build'" remediation the panel replaces,
    // but some name a specific recoverable state (stale index after an
    // embedding-config change, vectors.db schema mismatch) that the status
    // probe cannot distinguish — those are shown verbatim so their
    // remediation is not hidden.
    searchDetail?: string | null;
  }

  let { onResolved, searchDetail = null }: Props = $props();

  // db.ErrSemanticUnavailable's base message; search failures wrapping a
  // more specific cause differ from it.
  const GENERIC_SEARCH_UNAVAILABLE =
    "semantic search not available: run 'agentsview index embeddings build' or turn it on in Settings → Embeddings → Turn on";

  const specificSearchDetail = $derived(
    searchDetail !== null && searchDetail !== GENERIC_SEARCH_UNAVAILABLE
      ? searchDetail
      : null,
  );

  // The daemon returns this exact 501 message when [vector] is disabled in
  // config.toml (no embeddings manager wired). Any other 501 reason (e.g.
  // vector serving disabled because another process held vectors.write.lock)
  // is already actionable and is shown verbatim instead of the config
  // walkthrough.
  const GENERIC_UNAVAILABLE = "embeddings manager not available";

  const CONFIG_SNIPPET = `[vector]
enabled = true`;

  const BUILD_COMMAND = "agentsview index embeddings build";
  const BUILD_POLL_MS = 2000;

  type Phase =
    | "probing"
    | "unconfigured"
    | "disabled"
    | "ready"
    | "building"
    | "failed";

  let phase = $state<Phase>("probing");
  // Server-provided reason shown verbatim in the "disabled" and "failed"
  // phases.
  let detail = $state<string | null>(null);
  // What the "failed" phase's Retry button should do. A failure that came from
  // a build (persisted last_error, or a failed build POST) can only be cleared
  // by starting a new build; re-probing would just re-read the same persisted
  // last_error. Transport/API failures from the status calls retry by probing.
  let retryAction = $state<"probe" | "build">("probe");
  // A download was in progress while this panel was open.
  let watchedDownload = false;

  let timer: ReturnType<typeof setTimeout> | null = null;
  let disposed = false;

  onMount(() => {
    void probe();
    return () => {
      disposed = true;
      if (timer !== null) clearTimeout(timer);
    };
  });

  // Turning on, downloading, or a failed download the daemon will retry.
  function downloadPending(setup: VectorBuildStatus["setup"]): boolean {
    return !!setup && (setup.busy || setup.installing || (setup.enabled && !!setup.error));
  }

  async function probe(): Promise<void> {
    try {
      const status = await EmbeddingsService.getApiV1EmbeddingsStatus({});
      if (disposed) return;
      setupStatus = status;
      if (downloadPending(status.setup)) watchedDownload = true;
      if (!status.running && status.setup && (status.setup.action === "turn-on" || !status.setup.enabled || status.setup.busy || status.setup.installing || status.setup.error)) {
        phase = "unconfigured";
        if (downloadPending(status.setup)) schedulePoll();
      } else if (status.running) {
        watchBuild();
      } else if (watchedDownload) {
        // The awaited download finished and the daemon builds on its own.
        // Any build error left from the missing model is stale.
        onResolved();
      } else if (status.last_error) {
        showBuildFailure(status.last_error);
      } else if (status.last_result) {
        const buildKey = resolvedBuildKey(status);
        if (resolvedBuildIds.has(buildKey)) {
          // Already auto-retried this build once and the search still 501s, so
          // stop looping and offer the setup controls instead.
          phase = "ready";
        } else {
          resolvedBuildIds.add(buildKey);
          onResolved();
        }
      } else {
        phase = "ready";
      }
    } catch (e) {
      if (disposed || isAbortError(e)) return;
      if (e instanceof ApiError && e.status === 501) {
        if (specificSearchDetail) {
          detail = specificSearchDetail;
          phase = "disabled";
        } else if (e.message && e.message !== GENERIC_UNAVAILABLE) {
          detail = e.message;
          phase = "disabled";
        } else {
          phase = "unconfigured";
        }
        return;
      }
      detail = e instanceof Error ? e.message : null;
      retryAction = "probe";
      phase = "failed";
    }
  }

  function watchBuild(): void {
    phase = "building";
    schedulePoll();
  }

  // Keeps watching: the daemon rebuilds on its own after repairing the model.
  function showBuildFailure(error: string): void {
    detail = error;
    retryAction = "build";
    phase = "failed";
    schedulePoll();
  }

  async function startBuild(): Promise<void> {
    phase = "building";
    try {
      await EmbeddingsService.postApiV1EmbeddingsBuild({});
    } catch (e) {
      if (disposed || isAbortError(e)) return;
      // 409 means a build is already running (started by the CLI or the
      // scheduler); watching it is exactly what the user wants.
      if (!(e instanceof ApiError && e.status === 409)) {
        detail = e instanceof Error ? e.message : null;
        retryAction = "build";
        phase = "failed";
        return;
      }
    }
    if (disposed) return;
    schedulePoll();
  }

  function schedulePoll(): void {
    if (timer !== null) clearTimeout(timer);
    timer = setTimeout(() => void (document.hidden ? schedulePoll() : poll()), BUILD_POLL_MS);
  }

  async function poll(): Promise<void> {
    if (setupStatus?.setup && (!setupStatus.setup.enabled || downloadPending(setupStatus.setup))) { await probe(); return; }
    try {
      const status = await EmbeddingsService.getApiV1EmbeddingsStatus({});
      if (disposed) return;
      setupStatus = status;
      if (status.running) {
        watchBuild();
        return;
      }
      if (status.last_error) {
        showBuildFailure(status.last_error);
        return;
      }
      resolvedBuildIds.add(resolvedBuildKey(status));
      onResolved();
    } catch (e) {
      if (disposed || isAbortError(e)) return;
      detail = e instanceof Error ? e.message : null;
      retryAction = "probe";
      phase = "failed";
    }
  }


</script>

<div class="semantic-setup" role="alert">
  {#if phase === "unconfigured" && setupStatus?.setup?.enabled && specificSearchDetail}
    <strong>{m.command_palette_search_error()}</strong>
    <span class="setup-text setup-reason">{specificSearchDetail}</span>
  {/if}
  {#if setupStatus?.setup}
    <SearchByMeaningControl status={setupStatus} onchange={() => void probe()} />
  {/if}
  {#if phase === "probing"}
    <div class="setup-row centered">
      <Spinner size={13} />
    </div>
  {:else if phase === "unconfigured" && !setupStatus?.setup}
    <strong>{m.command_palette_semantic_setup_title()}</strong>
    <span class="setup-text">{m.command_palette_semantic_setup_config_step()}</span>
    <CodeBlock
      code={CONFIG_SNIPPET}
      language="toml"
      wrapToggle={false}
      copyLabel={m.command_palette_semantic_copy_config()}
      copiedLabel={m.command_palette_semantic_copied()}
    />
    <span class="setup-text">{m.command_palette_semantic_setup_build_step()}</span>
    <CopyCommand
      command={BUILD_COMMAND}
      ariaLabel={m.common_copy_command({ command: BUILD_COMMAND })}
      copiedLabel={m.command_palette_semantic_copied()}
      failedLabel={m.common_copy_failed()}
    />
    <span class="setup-text">
      {m.command_palette_semantic_setup_local()}
      <a href="https://agentsview.io/docs/semantic-search/#named-embeddings-servers" target="_blank" rel="noreferrer">{m.command_palette_semantic_setup_local_link()}</a>
    </span>
  {:else if phase === "disabled"}
    <strong>{m.command_palette_semantic_disabled_title()}</strong>
    <span class="setup-text">{detail}</span>
  {:else if phase === "ready"}
    <strong>{m.command_palette_semantic_ready_title()}</strong>
    {#if specificSearchDetail}
      <span class="setup-text mono">{specificSearchDetail}</span>
    {:else}
      <span class="setup-text">{m.command_palette_semantic_ready_intro()}</span>
    {/if}
    <div class="setup-action">
      <Button
        size="sm"
        tone="info"
        surface="soft"
        label={m.command_palette_semantic_build_button()}
        onclick={() => void startBuild()}
      />
    </div>
    <span class="setup-hint">{m.command_palette_semantic_build_hint()}</span>
  {:else if phase === "failed"}
    <strong>{m.command_palette_semantic_failed_title()}</strong>
    {#if detail}
      <span class="setup-text">{detail}</span>
    {/if}
    <div class="setup-action">
      <Button
        size="sm"
        tone="info"
        surface="soft"
        label={m.shared_retry()}
        onclick={() => {
          detail = null;
          if (retryAction === "build") {
            void startBuild();
          } else {
            phase = "probing";
            void probe();
          }
        }}
      />
    </div>
  {/if}
</div>

<style>
  .semantic-setup {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 16px;
    text-align: left;
    color: var(--text-muted);
    font-size: 13px;
  }

  .semantic-setup strong {
    color: var(--text-primary);
  }

  .setup-text {
    font-size: 12px;
  }

  /* Separates why the search returned nothing from the setup row below. */
  .setup-reason {
    margin-bottom: var(--space-4);
  }

  .setup-text.mono {
    font-family: var(--font-mono);
    font-size: 11px;
  }

  .setup-hint {
    font-size: 11px;
    color: var(--text-muted);
  }

  .setup-row {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .setup-row.centered {
    justify-content: center;
  }

  .setup-action {
    display: flex;
    margin-top: 4px;
  }
</style>
