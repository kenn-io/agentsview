<script lang="ts">
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import { onDestroy, tick } from "svelte";
  import { Button, CopyValue, Modal, Spinner } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import {
    ConfigService,
    InsightsService,
    SessionsService,
  } from "../../api/generated/index";
  import {
    isAbortError,
  } from "../../api/runtime.js";
  import type { PublishResponse } from "../../api/generated/index.js";
  import { LatestRead } from "../../utils/latest-read.js";
  import { reportTelemetry } from "../../utils/telemetry.js";

  type View = "loading" | "setup" | "confirm" | "progress" | "success" | "error";

  let view: View = $state("loading");
  let tokenInput: string = $state("");
  let errorMessage: string = $state("");
  let result: PublishResponse | null = $state(null);
  let closed = false;
  const configRead = new LatestRead();

  const target = ui.publishTarget ??
    (sessions.activeSessionId
      ? { kind: "session" as const, id: sessions.activeSessionId }
      : null);
  const publishSecret = ui.publishSecret;

  function isClosed() {
    return closed || ui.activeModal !== "publish";
  }

  function closeModal() {
    closed = true;
    ui.activeModal = null;
  }

  async function init() {
    const signal = configRead.begin();
    try {
      const config = await ConfigService.getApiV1ConfigGithub({ signal });
      if (isClosed() || !configRead.isCurrent(signal)) return;
      view = config.configured ? "confirm" : "setup";
    } catch (e) {
      if (isAbortError(e) || !configRead.isCurrent(signal)) return;
      view = "setup";
    } finally {
      configRead.finish(signal);
    }
  }

  async function handleSaveToken() {
    const token = tokenInput.trim();
    if (!token) return;

    view = "progress";
    try {
      await ConfigService.postApiV1ConfigGithub({ token });
      if (isClosed()) return;
      await doPublish();
    } catch (err) {
      if (isClosed()) return;
      errorMessage =
        err instanceof Error ? err.message : m.publish_save_token_failed();
      view = "error";
    }
  }

  async function doPublish() {
    if (isClosed()) return;
    if (!target) {
      errorMessage = m.publish_no_session_selected();
      view = "error";
      return;
    }
    reportTelemetry("export_run", { format: target.kind === "insight" ? "insight_gist" : "gist" });

    if (target.kind === "insight") {
      view = "progress";
      try {
        result = await InsightsService.postApiV1InsightsByIdPublish(
          { id: target.id },
          { secret: publishSecret },
        );
        if (isClosed()) return;
        view = "success";
      } catch (err) {
        if (isClosed()) return;
        errorMessage =
          err instanceof Error ? err.message : m.publish_failed();
        view = "error";
      }
      return;
    }

    view = "progress";
    try {
      result = await SessionsService.postApiV1SessionsByIdPublish(
        { id: target.id },
        { secret: publishSecret },
      );
      if (isClosed()) return;
      view = "success";
    } catch (err) {
      if (isClosed()) return;
      errorMessage =
        err instanceof Error ? err.message : m.publish_failed();
      view = "error";
    }
  }

  // The footer replaces the header's close button, and each view replaces the
  // last one's buttons, so focus would otherwise fall out of the dialog.
  $effect(() => {
    if (view === "loading" || view === "setup") return;
    void tick().then(() => {
      if (isClosed() || document.activeElement !== document.body) return;
      document.querySelector<HTMLElement>(".publish-focus")?.focus();
    });
  });

  onDestroy(() => {
    closed = true;
    configRead.cancel();
  });

  init();
</script>

{#snippet actions()}
  {#if view === "setup"}
    <a
      class="token-link"
      href="https://github.com/settings/tokens/new?scopes=gist"
      target="_blank"
      rel="noopener noreferrer"
    >
      {m.publish_create_token()}
    </a>
    <Button
      label={m.publish_save_and_publish()}
      tone="info"
      surface="solid"
      disabled={!tokenInput.trim()}
      onclick={handleSaveToken}
    />
  {:else if view === "confirm"}
    <Button
      class="publish-focus"
      label={m.publish_cancel()}
      tone="neutral"
      surface="outline"
      onclick={closeModal}
    />
    <Button
      label={m.publish_confirm()}
      ariaDescribedby="publish-visibility"
      tone="info"
      surface="solid"
      onclick={doPublish}
    />
  {:else if view === "success"}
    <Button
      label={m.publish_open_in_browser()}
      tone="info"
      surface="solid"
      onclick={() => window.open(result!.view_url, "_blank")}
    />
    <Button
      class="publish-focus"
      label={m.publish_close_btn()}
      tone="neutral"
      surface="outline"
      onclick={closeModal}
    />
  {:else if view === "error"}
    <Button
      class="publish-focus"
      label={m.publish_retry()}
      tone="info"
      surface="solid"
      onclick={doPublish}
    />
    <Button
      label={m.publish_close_btn()}
      tone="neutral"
      surface="outline"
      onclick={closeModal}
    />
  {/if}
{/snippet}

<Modal
  title={publishSecret ? m.publish_title_secret() : m.publish_title_public()}
  closeLabel={m.publish_close()}
  width="440px"
  onclose={closeModal}
  footer={view === "loading" || view === "progress" ? undefined : actions}
>
  {#if view === "setup"}
    <p class="setup-text">
      {m.publish_setup_text({ scope: "gist" })}
    </p>
    <input
      class="token-input"
      type="password"
      placeholder="ghp_..."
      bind:value={tokenInput}
      onkeydown={(e) => {
        if (e.key === "Enter") handleSaveToken();
      }}
    />

  {:else if view === "loading"}
    <div class="progress-view">
      <Spinner />
    </div>

  {:else if view === "confirm"}
    <p id="publish-visibility" class="confirm-text">
      {publishSecret ? m.publish_confirm_secret() : m.publish_confirm_public()}
    </p>

  {:else if view === "progress"}
    <div class="progress-view publish-focus" tabindex="-1">
      <Spinner />
      <p>
        {publishSecret ? m.publish_creating_secret() : m.publish_creating_public()}
      </p>
    </div>

  {:else if view === "success" && result}
    <div class="success-view">
      {#each [{ label: m.publish_view_url(), url: result.view_url }, { label: m.publish_gist_url(), url: result.gist_url }] as field (field.label)}
        <div class="url-field">
          <span class="url-label">{field.label}</span>
          <CopyValue
            value={field.url}
            label={field.label}
            ariaLabel={m.publish_copy_url({ label: field.label, url: field.url })}
            wrap
            copiedLabel={m.common_copied()}
            failedLabel={m.common_copy_failed()}
          />
        </div>
      {/each}
    </div>

  {:else if view === "error"}
    <p class="modal-error-text" {@attach errorTelemetry("export")}>{errorMessage}</p>
  {/if}
</Modal>

<style>
  .setup-text {
    font-size: 12px;
    color: var(--text-secondary);
    margin-bottom: 12px;
  }

  .confirm-text {
    font-size: 12px;
    color: var(--text-secondary);
  }

  .setup-text :global(code) {
    font-family: var(--font-mono);
    background: var(--bg-inset);
    padding: 1px 4px;
    border-radius: var(--radius-sm);
  }

  .token-input {
    width: 100%;
    height: 32px;
    padding: 0 8px;
    background: var(--bg-inset);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    font-size: 12px;
    font-family: var(--font-mono);
    color: var(--text-primary);
  }

  .token-input:focus {
    outline: none;
    border-color: var(--accent-blue);
  }

  .token-link {
    margin-right: auto;
    font-size: 11px;
    color: var(--accent-blue);
    text-decoration: none;
  }

  .token-link:hover {
    text-decoration: underline;
  }

  .progress-view {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 12px;
    padding: 24px 0;
    color: var(--text-secondary);
    font-size: 12px;
  }

  /* Focus rests here only while the buttons are gone; it is not a control. */
  .progress-view:focus {
    outline: none;
  }

  .success-view {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .url-field {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .url-label {
    font-size: 11px;
    font-weight: 600;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.5px;
  }

  .modal-error-text {
    font-size: var(--font-size-sm);
    color: var(--accent-red, #f85149);
    background: var(--bg-inset);
    padding: 8px 12px;
    border-radius: var(--radius-sm);
    border: 1px solid var(--accent-red, #f85149);
    word-break: break-word;
  }
</style>
