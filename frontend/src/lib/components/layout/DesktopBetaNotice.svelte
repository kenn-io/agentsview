<script lang="ts">
  import { Notice } from "@kenn-io/kit-ui";
  import { onMount } from "svelte";
  import { orvalFetch } from "../../api/runtime.js";
  import { m } from "../../i18n/index.js";
  import { InfoIcon } from "../../icons.js";
  import { reportTelemetry } from "../../utils/telemetry.js";

  let notice = $state<{ text: string; url: string; address: string }>();

  async function claim() {
    try {
      // The server answers with the notice once per install, then with nothing.
      const claimed = await orvalFetch<{ text: string; url: string } | undefined>(
        "/api/v1/desktop-beta-notice/claim",
        { method: "POST" },
      );
      if (!claimed) return;
      // The visible address leaves out the source tag.
      notice = { ...claimed, address: claimed.url.replace(/\?[^#]*/, "") };
      reportTelemetry("beta_notice_shown");
    } catch {
      // The notice is optional.
    }
  }

  onMount(() => {
    // A background tab must not use up the notice before anyone sees it.
    const claimWhenVisible = () => {
      if (document.visibilityState === "hidden") return;
      document.removeEventListener("visibilitychange", claimWhenVisible);
      void claim();
    };
    document.addEventListener("visibilitychange", claimWhenVisible);
    claimWhenVisible();
    return () => document.removeEventListener("visibilitychange", claimWhenVisible);
  });
</script>

{#if notice}
  <Notice
    class="desktop-beta-notice"
    variant="inline"
    live={false}
    actionLabel={m.app_undo_dismiss()}
    onaction={() => (notice = undefined)}
  >
    {#snippet icon()}<InfoIcon />{/snippet}
    {notice.text}
    <a
      href={notice.url}
      target="_blank"
      rel="noreferrer"
      onclick={() => reportTelemetry("beta_notice_clicked")}
      onauxclick={(event) => {
        // A middle click opens the link without a click event.
        if (event.button === 1) reportTelemetry("beta_notice_clicked");
      }}
    >
      {notice.address}
    </a>
  </Notice>
{/if}

<style>
  /* The strip spans the window, so its corners are square. */
  :global(.kit-notice.desktop-beta-notice) {
    flex-shrink: 0;
    border-radius: 0;
  }
</style>
