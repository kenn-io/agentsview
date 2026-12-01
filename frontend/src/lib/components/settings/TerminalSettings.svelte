<script lang="ts">
  import { Button, SegmentedControl, TextInput } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { settings } from "../../stores/settings.svelte.js";
  import {
    ConfigService,
    type TerminalConfigBody,
  } from "../../api/generated/index";

  const MODES = $derived([
    { value: "auto", label: m.settings_terminal_mode_auto() },
    { value: "custom", label: m.settings_terminal_mode_custom() },
    { value: "clipboard", label: m.settings_terminal_mode_clipboard() },
  ]);

  type Draft = { mode: string; bin: string; args: string };

  let saved = $derived({
    mode: settings.terminal.mode || "auto",
    bin: settings.terminal.custom_bin ?? "",
    args: settings.terminal.custom_args ?? "",
  });

  function equal(a: Draft, b: Draft): boolean {
    return a.mode === b.mode && a.bin === b.bin && a.args === b.args;
  }

  function takeDraft(): Draft | null {
    const { terminalDraft, ...rest } = (history.state ?? {}) as Record<string, unknown>;
    if (terminalDraft !== undefined) history.replaceState(Object.keys(rest).length ? rest : null, "");
    if (!terminalDraft || typeof terminalDraft !== "object") return null;
    const value = terminalDraft as Record<string, unknown>;
    if (
      typeof value.mode !== "string" || !["auto", "custom", "clipboard"].includes(value.mode) ||
      typeof value.bin !== "string" || typeof value.args !== "string"
    ) return null;
    const restored = { mode: value.mode, bin: value.bin, args: value.args };
    return equal(restored, saved) ? null : restored;
  }

  let draft = $state<Draft | null>(takeDraft());
  let shown = $derived(draft ?? saved);
  let dirty = $derived(draft !== null);

  function edit(patch: Partial<Draft>) {
    const next = { ...shown, ...patch };
    draft = equal(next, saved) ? null : next;
  }

  export function handOffDraft(): void {
    if (!draft) return;
    const base = history.state && typeof history.state === "object" ? history.state : {};
    history.replaceState({ ...base, terminalDraft: { mode: draft.mode, bin: draft.bin, args: draft.args } }, "");
  }

  let error: string | null = $state(null);

  async function saveTerminal() {
    if (settings.saving) return;
    error = null;
    try {
      await settings.runMutation(async () => {
        await ConfigService.postApiV1ConfigTerminal({
          mode: shown.mode as TerminalConfigBody["mode"],
          custom_bin: shown.bin || undefined,
          custom_args: shown.args || undefined,
        });
      });
      // Reload settings after the mutation so hydration sees the saved config.
      await settings.load();
      draft = null;
    } catch (e) {
      // Keep the edited values so the user can correct them and save again.
      error = e instanceof Error ? e.message : m.settings_save_failed();
    }
  }
</script>

<div class="terminal-settings">
  <div class="setting-row">
    <span class="setting-label">{m.settings_terminal_launch_mode()}</span>
    <SegmentedControl
      options={MODES}
      value={shown.mode}
      ariaLabel={m.settings_terminal_launch_mode()}
      onchange={(value) => edit({ mode: value })}
    />
  </div>

  {#if shown.mode === "custom"}
    <div class="setting-row">
      <label class="setting-label" for="terminal-bin">{m.settings_terminal_terminal_binary()}</label>
      <TextInput
        id="terminal-bin"
        class="setting-input"
        size="md"
        block
        type="text"
        placeholder="/usr/bin/kitty"
        bind:value={() => shown.bin, (value) => edit({ bin: value })}
      />
    </div>

    <div class="setting-row">
      <label class="setting-label" for="terminal-args">
        {m.settings_terminal_arguments()} <span class="hint">{m.settings_terminal_args_hint()}</span>
      </label>
      <TextInput
        id="terminal-args"
        class="setting-input"
        size="md"
        block
        type="text"
        placeholder="-- bash -c {"{cmd}"}"
        bind:value={() => shown.args, (value) => edit({ args: value })}
      />
    </div>
  {/if}

  {#if dirty}
    <div class="save-row control-offset">
      <Button
        tone="info"
        surface="solid"
        disabled={settings.saving}
        onclick={saveTerminal}
      >
        {settings.saving ? m.settings_terminal_saving() : m.settings_terminal_save()}
      </Button>
    </div>
  {/if}
  {#if error}
    <p class="msg error control-offset">{error}</p>
  {/if}
</div>

<style>
  .terminal-settings {
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
  }

  /* Rows use the shared settings grid from SettingsPage: label column,
     then the control. */
  .setting-label {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-secondary);
  }

  .hint {
    font-weight: 400;
    color: var(--text-muted);
  }

  :global(.setting-input.kit-text-input) {
    font-family: var(--font-mono, monospace);
  }

  .save-row {
    display: flex;
  }

  .msg {
    font-size: 11px;
    margin: 0;
  }

  .msg.error {
    color: var(--accent-red, #ef4444);
  }

  .control-offset {
    padding-left: calc(var(--setting-label-width, 222px) + 12px);
  }

  @media (max-width: 640px) {
    .control-offset {
      padding-left: 0;
    }
  }
</style>
