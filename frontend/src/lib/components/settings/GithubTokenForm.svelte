<script lang="ts">
  import { Button, TextInput } from "@kenn-io/kit-ui";
  import { onDestroy } from "svelte";
  import { m } from "../../i18n/index.js";
  import { settings } from "../../stores/settings.svelte.js";
  import { ConfigService } from "../../api/generated/index";

  interface Props {
    /** Called once the token is saved, if the form is still on screen. */
    onsaved?: () => void;
    /** Focus the token field when the form mounts. */
    autofocus?: boolean;
  }

  let { onsaved = undefined, autofocus = false }: Props = $props();

  let tokenInput: string = $state("");
  let saving: boolean = $state(false);
  let error: string | null = $state(null);
  let success: string | null = $state(null);
  let mounted = true;

  onDestroy(() => {
    mounted = false;
  });

  async function handleSave() {
    if (settings.saving || !tokenInput.trim()) return;
    saving = true;
    error = null;
    success = null;
    try {
      await settings.runMutation(async () => {
        await ConfigService.postApiV1ConfigGithub({ token: tokenInput.trim() });
        settings.githubConfigured = true;
        tokenInput = "";
        success = m.settings_github_token_saved();
        if (mounted) onsaved?.();
      });
      // A read still running may predate the save and would clear the
      // flag; a newer read makes the store discard it.
      if (settings.loading) void settings.load();
    } catch (e) {
      error = e instanceof Error ? e.message : m.settings_github_save_failed();
    } finally {
      saving = false;
    }
  }
</script>

<div class="github-token-form">
  <div class="token-row">
    <TextInput
      class="setting-input"
      size="md"
      type="password"
      placeholder="ghp_..."
      ariaLabel={m.analytics_outcome_add_github_token()}
      {autofocus}
      bind:value={tokenInput}
    />
    <Button
      tone="info"
      surface="solid"
      disabled={saving || settings.saving || !tokenInput.trim()}
      onclick={handleSave}
    >
      <!-- Both labels share one cell, so the button keeps the wider
           label's width and the field doesn't jump while saving. -->
      <span class="save-labels">
        <span class:inactive={saving} aria-hidden={saving}>{m.settings_github_save_token()}</span>
        <span class:inactive={!saving} aria-hidden={!saving}>{m.settings_github_saving()}</span>
      </span>
    </Button>
  </div>

  {#if error}
    <p class="msg error">{error}</p>
  {/if}
  {#if success}
    <p class="msg success">{success}</p>
  {/if}
</div>

<style>
  .github-token-form {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
    min-width: 0;
  }

  /* The button moves under the field when a long translated label
     leaves the field too little room beside it. */
  .token-row {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }

  /* Scoped to this row: a global flex: 1 collapsed the stacked inputs
     in Remote access to 18px. */
  .token-row :global(.setting-input.kit-text-input) {
    flex: 1 1 180px;
    min-width: 0;
    /* Stretch to the button, which touch type makes taller than the
       field's fixed height. */
    height: auto;
    font-family: var(--font-mono, monospace);
  }

  .save-labels {
    display: inline-grid;
  }

  .save-labels > span {
    grid-area: 1 / 1;
  }

  .save-labels > .inactive {
    visibility: hidden;
  }

  .msg {
    font-size: 11px;
    margin: 0;
  }

  .msg.error {
    color: var(--accent-red, #ef4444);
  }

  .msg.success {
    color: var(--accent-green, #22c55e);
  }
</style>
