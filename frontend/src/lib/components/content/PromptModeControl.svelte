<!-- ABOUTME: The Raw / Formatted switch for a typed prompt. -->
<!-- ABOUTME: Looks the same in the transcript and on a pin; callers only place it. -->
<script lang="ts">
  import { SegmentedControl } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { outputModeOptions, type OutputMode } from "./output-mode-options.js";

  let { value, onchange }: { value: OutputMode; onchange: (next: OutputMode) => void } = $props();
</script>

<SegmentedControl
  class="prompt-mode"
  options={outputModeOptions()}
  {value}
  ariaLabel={m.message_content_prompt_mode()}
  onchange={(next) => onchange(next as OutputMode)}
/>

<style>
  /* Bare like the icon buttons beside it, not kit-ui's filled track. */
  :global(div.kit-segmented.prompt-mode) {
    --kit-control-height: 22px;
    --kit-control-font-size: 12px;
    background: transparent;
    box-shadow: none;
    padding: 0;
    flex-shrink: 0;
  }
  :global(.kit-segmented.prompt-mode .kit-segmented__btn) {
    position: relative;
    min-height: 22px;
    padding: 0 8px;
  }
  :global(.kit-segmented.prompt-mode .kit-segmented__btn.active) {
    background: var(--bg-surface-hover);
    box-shadow: none;
  }
  /* A phone gets 32px touch targets without a taller switch. */
  @media (max-width: 640px) {
    :global(.kit-segmented.prompt-mode .kit-segmented__btn::before) {
      content: "";
      position: absolute;
      inset: -5px 0;
    }
  }
</style>
