<script lang="ts">
  import { Button } from "@kenn-io/kit-ui";
  import { restoreDesktopRemoteSelection, useLocalArchiveOnce } from "./lib/api/runtime.js";
  import LoadError from "./lib/components/shared/LoadError.svelte";
  import LoadingState from "./lib/components/shared/LoadingState.svelte";
  import { m } from "./lib/i18n/index.js";

  let { onready }: { onready: () => void } = $props();
  let pending = $state(false);

  async function retry() {
    if (pending) return;
    pending = true;
    try {
      await restoreDesktopRemoteSelection();
    } catch {
      pending = false;
      return;
    }
    onready();
  }

  function useLocal() {
    if (pending) return;
    useLocalArchiveOnce();
    onready();
  }
</script>

<main>
  {#if pending}
    <LoadingState label={m.settings_loading()} align="center" />
  {:else}
    <LoadError
      label={m.app_remote_restore_failed()}
      message={m.app_remote_restore_help()}
      onRetry={retry}
    />
    <Button label={m.app_remote_use_local_once()} surface="outline" onclick={useLocal} />
  {/if}
</main>

<style>
  main {
    margin: auto;
    max-width: 36rem;
    padding: var(--space-6);
    overflow: auto;
  }
</style>
