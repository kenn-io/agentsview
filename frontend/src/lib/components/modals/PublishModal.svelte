<script lang="ts">
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import { onDestroy } from "svelte";
  import { Button, CopyValue, Modal, Spinner, isComposingKey } from "@kenn-io/kit-ui";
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

  type View = "setup" | "confirm" | "progress" | "success" | "error";

  let view: View = $state("progress");
  let tokenInput: string = $state("");
  let errorMessage: string = $state("");
  let result: PublishResponse | null = $state(null);
  // The server answers within its 30s write timeout. A request still open
  // after this long is stuck, so the dialog can be closed again; a late answer
  // still shows if it is left open.
  const STUCK_AFTER_MS = 35_000;
  let closed = false;
  let confirmed = false;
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

  function handleClose() {
    if (!ui.publishPending) closeModal();
  }

  async function lockWhile<T>(request: Promise<T>): Promise<T> {
    // An answer for a closed dialog must not unlock the one open now.
    const unlock = () => {
      if (!closed) ui.publishPending = false;
    };
    ui.publishPending = true;
    const stuck = setTimeout(unlock, STUCK_AFTER_MS);
    try {
      return await request;
    } finally {
      clearTimeout(stuck);
      unlock();
    }
  }

  async function init() {
    const signal = configRead.begin();
    try {
      const config = await ConfigService.getApiV1ConfigGithub({ signal });
      if (isClosed() || !configRead.isCurrent(signal)) return;
      if (config.configured) {
        await startPublish();
      } else {
        view = "setup";
      }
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
      await lockWhile(ConfigService.postApiV1ConfigGithub({ token }));
      if (isClosed()) return;
      await startPublish();
    } catch (err) {
      if (isClosed()) return;
      errorMessage =
        err instanceof Error ? err.message : m.publish_save_token_failed();
      view = "error";
    }
  }

  // A session's Gist carries command output, so ask once before sending it.
  async function startPublish() {
    if (target?.kind === "session" && !confirmed) {
      view = "confirm";
      return;
    }
    await doPublish();
  }

  async function confirmPublish() {
    confirmed = true;
    await doPublish();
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
        result = await lockWhile(
          InsightsService.postApiV1InsightsByIdPublish(
            { id: target.id },
            { secret: publishSecret },
          ),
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
      result = await lockWhile(
        SessionsService.postApiV1SessionsByIdPublish(
          { id: target.id },
          { secret: publishSecret },
        ),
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

  onDestroy(() => {
    closed = true;
    ui.publishPending = false;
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
      label={m.publish_cancel_btn()}
      tone="neutral"
      surface="outline"
      onclick={closeModal}
    />
    <Button
      label={m.publish_confirm_btn()}
      tone="info"
      surface="solid"
      onclick={confirmPublish}
    />
  {:else if view === "success"}
    <Button
      label={m.publish_open_in_browser()}
      tone="info"
      surface="solid"
      onclick={() => window.open(result!.view_url, "_blank")}
    />
    <Button
      label={m.publish_close_btn()}
      tone="neutral"
      surface="outline"
      onclick={closeModal}
    />
  {:else if view === "error"}
    <Button
      label={m.publish_retry()}
      tone="info"
      surface="solid"
      onclick={startPublish}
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
  closable={ui.publishPending ? false : undefined}
  closeOnOverlayClick={!ui.publishPending}
  onclose={handleClose}
  footer={view === "progress" ? undefined : actions}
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
        if (e.key === "Enter" && !isComposingKey(e)) handleSaveToken();
      }}
    />

  {:else if view === "confirm"}
    <p class="setup-text">{m.publish_confirm_content()}</p>

  {:else if view === "progress"}
    <div class="progress-view">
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
