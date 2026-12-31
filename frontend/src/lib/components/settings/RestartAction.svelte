<!-- A settings notice with the daemon restart beside it. Settings notices
     share one restart, so the busy and failed states live in the store.
     Where the server cannot restart itself, the notice says to
     restart the way AgentsView was started, and `recoverySteps` off keeps
     only the manual-restart step after a failed restart. -->
<script lang="ts">
  import { Button } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { settings } from "../../stores/settings.svelte.js";
  import InlineCode from "../shared/InlineCode.svelte";

  let { notice, recoverySteps = true }: { notice: string; recoverySteps?: boolean } = $props();
</script>

<div class="restart-action">
  {#if !settings.restartSupported}
    <p class="restart-text" role="status" aria-live="polite">
      {notice}
      {m.settings_restart_manual()}
    </p>
    {#if !recoverySteps}
      <Button disabled={settings.restarting} onclick={() => settings.checkConnection()}>
        {settings.restarting
          ? m.settings_restart_restarting()
          : m.settings_restart_check_connection()}
      </Button>
    {/if}
  {:else if settings.restartFailed && !settings.restartError}
    <p class="restart-text" role="status" aria-live="polite">
      {notice}
      {#if settings.restartCanRetry}
        {m.settings_restart_request_uncertain()}
        {m.settings_restart_consequence()}
      {:else}
        {m.settings_restart_reconnect_failed()}
      {/if}
    </p>
    <div class="restart-buttons">
      {#if settings.restartCanRetry}
        <Button
          disabled={settings.saving || settings.restarting}
          onclick={() => settings.restartDaemon()}
        >
          {m.settings_restart_now()}
        </Button>
      {/if}
      <Button disabled={settings.restarting} onclick={() => settings.checkConnection()}>
        {settings.restarting
          ? m.settings_restart_restarting()
          : m.settings_restart_check_connection()}
      </Button>
    </div>
  {:else}
    <p class="restart-text" role="status" aria-live="polite">
      {notice}
      {m.settings_restart_consequence()}
      {#if settings.requireAuth}{m.settings_restart_sign_in()}{/if}
    </p>
    <Button
      disabled={settings.saving || settings.restarting}
      onclick={() => settings.restartDaemon()}
    >
      {settings.restarting ? m.settings_restart_restarting() : m.settings_restart_now()}
    </Button>
  {/if}
  {#if settings.restartFailed}
    <div class="restart-action restart-recovery" role="alert">
      {#if settings.restartError}
        <p class="restart-text restart-error">{m.settings_restart_refused()}</p>
        <p class="restart-text">
          {m.settings_restart_reason({ error: settings.restartError.replace(/[.\s]+$/, "") })}
        </p>
      {/if}
      {#if recoverySteps}
        <ol class="restart-text restart-steps">
          <li>
            {#each
              m
                .settings_restart_address({ command: "agentsview serve status" })
                .split("agentsview serve status") as part, i
            }
              {#if i}<InlineCode>agentsview serve status</InlineCode>{/if}{part}
            {/each}
          </li>
          <li>{m.settings_restart_if_stopped()}</li>
        </ol>
      {:else}
        <p class="restart-text">{m.settings_restart_if_stopped()}</p>
      {/if}
    </div>
  {/if}
</div>

<style>
  /* Notice, button, and recovery stack in the control column so they share
     its left edge, like the hint above. */
  .restart-action {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
    width: 100%;
    min-width: 0;
    margin: 0;
    padding: 0;
  }

  .restart-text {
    margin: 0;
    color: var(--text-muted);
    font-size: 11px;
    line-height: 1.4;
  }

  .restart-buttons {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }

  /* The recovery steps are a separate block from the notice and button. */
  .restart-recovery {
    margin-top: var(--space-2);
  }

  /* Numbered so the two commands read as steps, not alternatives. */
  .restart-steps {
    padding-left: 1.6em;
    list-style: decimal;
  }

  .restart-steps li + li {
    margin-top: var(--space-2);
  }

  /* The localized headline carries the error color; the server's own
     reason follows it as muted detail. */
  .restart-error {
    color: var(--accent-red, #ef4444);
  }
</style>
