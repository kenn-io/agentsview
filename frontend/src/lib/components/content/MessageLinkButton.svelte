<script lang="ts">
  import { onDestroy } from "svelte";
  import { getServerUrl } from "../../api/runtime.js";
  import { IconButton } from "@kenn-io/kit-ui";
  import { CheckIcon, LinkIcon } from "../../icons.js";
  import { m } from "../../i18n/index.js";
  import { getBasePath, router } from "../../stores/router.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";
  import { copyToClipboard } from "../../utils/clipboard.js";

  let { sessionId, ordinal }: { sessionId: string; ordinal: number } = $props();
  let url = $derived.by(() => {
    const server = getServerUrl();
    const href = router.buildMessageHref(sessionId, ordinal);
    // A host app that embeds the page sets this only for the archive on this computer.
    const hostBase = (window as { __KIT_UI_HOST_APP_LINK_BASE__?: unknown })
      .__KIT_UI_HOST_APP_LINK_BASE__;
    return server
      ? server.replace(/\/+$/, "") + href.slice(getBasePath().length)
      : typeof hostBase === "string"
        ? hostBase + href.slice(getBasePath().length + 1)
        : sync.isDesktop
          ? `agentsview://sessions/${encodeURIComponent(sessionId)}?msg=${ordinal}`
          : window.location.origin + href;
  });

  // A link icon, not a copy icon: the button sits beside copy buttons in
  // message headers and tool rows, and two copy icons side by side read as
  // the same action twice.
  let copied = $state(false);
  let copiedTimer: ReturnType<typeof setTimeout> | undefined;
  async function copyLink() {
    if (!(await copyToClipboard(url))) return;
    clearTimeout(copiedTimer);
    copied = true;
    copiedTimer = setTimeout(() => {
      copied = false;
    }, 1500);
  }
  onDestroy(() => clearTimeout(copiedTimer));
</script>

<IconButton
  class="message-link-btn"
  size="sm"
  ariaLabel={copied ? m.message_content_copied() : m.message_content_copy_link()}
  onclick={copyLink}
>
  {#if copied}
    <CheckIcon size="14" strokeWidth="2.4" aria-hidden="true" />
  {:else}
    <LinkIcon size="14" strokeWidth="2" aria-hidden="true" />
  {/if}
</IconButton>

<style>
  /* Shown while its message or tool row is hovered; the parent reveals it. */
  :global(.message-link-btn) {
    opacity: 0;
    transition: opacity var(--transition-fast) var(--transition-ease, ease);
  }
  :global(.message-link-btn:focus-visible) {
    opacity: 1;
  }
  @media (hover: none) {
    :global(.message-link-btn) {
      opacity: 1;
    }
  }
</style>
