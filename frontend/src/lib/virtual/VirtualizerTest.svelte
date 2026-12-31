<script lang="ts">
  import { createVirtualizer, createWindowVirtualizer } from "./createVirtualizer.svelte.js";

  // The options tests vary. The window virtualizer always scrolls the window,
  // so it ignores getScrollElement.
  interface HarnessOptions {
    count: number;
    estimateSize?: (index: number) => number;
    getScrollElement?: () => HTMLElement | null;
    initialOffset?: number;
    measureCacheKey?: unknown;
  }

  interface Props {
    type: "element" | "window";
    options: HarnessOptions;
    onInstanceChange: (inst: unknown) => void;
  }

  let { type, options, onInstanceChange }: Props = $props();

  // Test scaffolding: capture initial options into local state so
  // setOptions() can override from outside. The $effect below keeps
  // the local state in sync with prop changes.
  // svelte-ignore state_referenced_locally
  let currentOptions = $state(options);

  $effect(() => {
    currentOptions = options;
  });

  // Test scaffolding: type is selected once at mount; tests that need
  // to switch type remount the component.
  // svelte-ignore state_referenced_locally
  const virtualizer =
    type === "window"
      ? createWindowVirtualizer(() => {
          const { getScrollElement: _elementOnly, ...windowOptions } = currentOptions;
          return { estimateSize: () => 0, ...windowOptions };
        })
      : createVirtualizer(() => ({
          getScrollElement: () => null,
          estimateSize: () => 0,
          ...currentOptions,
        }));

  $effect(() => {
    onInstanceChange(virtualizer.instance);
  });

  export function getVirtualizer() {
    return virtualizer;
  }

  export function setOptions(opts: HarnessOptions) {
    currentOptions = opts;
  }
</script>
