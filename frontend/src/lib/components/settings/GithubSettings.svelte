<script lang="ts">
  import { m } from "../../i18n/index.js";
  import { CircleCheckIcon, InfoIcon } from "../../icons.js";
  import { settings } from "../../stores/settings.svelte.js";
  import GithubTokenForm from "./GithubTokenForm.svelte";
</script>

<!-- One setting, so the row is compact: the label fits its text and the
     status, token field, and messages share the control cell beside it. -->
<div class="setting-row compact github-settings">
  <span class="setting-label">{m.settings_github_status()}</span>
  <div class="control-stack">
    <span class="status-value" class:configured={settings.githubConfigured}>
      {#if settings.githubConfigured}
        <CircleCheckIcon size="14" aria-hidden="true" />
      {:else}
        <InfoIcon size="14" aria-hidden="true" />
      {/if}
      {settings.githubConfigured
        ? m.settings_github_configured()
        : m.settings_github_not_configured()}
    </span>

    <GithubTokenForm />
  </div>
</div>

<style>
  /* The row uses the shared settings grid from SettingsPage. The label
     sits level with the status line, not centred on the whole stack. */
  .setting-label,
  .control-stack {
    align-self: baseline;
  }

  .control-stack {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
    width: 100%;
    min-width: 0;
  }

  .setting-label {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-secondary);
  }

  /* A status glyph leads the word: the neutral info circle used for
     unavailable states when nothing is set up, a green check circle once
     a token is saved. */
  .status-value {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 12px;
    color: var(--text-secondary);
  }

  .status-value :global(svg) {
    color: var(--text-muted);
  }

  .status-value.configured,
  .status-value.configured :global(svg) {
    color: var(--accent-green);
  }
</style>
