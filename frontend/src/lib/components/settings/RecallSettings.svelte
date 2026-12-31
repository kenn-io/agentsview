<!-- Recall's model server, key, and model. Test lists the server's models,
     then checks the chosen one. The saved server shows only masked, and a
     saved key never comes back. -->
<script lang="ts">
  import {
    Button,
    Spinner,
    TextInput,
    Toggle,
    Typeahead,
    type TypeaheadOption,
  } from "@kenn-io/kit-ui";
  import { ConfigService } from "../../api/generated/index";
  import { generatedErrorMessage } from "../../api/runtime.js";
  import { m } from "../../i18n/index.js";
  import { settings, type RecallExtractSave } from "../../stores/settings.svelte.js";
  import { formatCount } from "../../utils/format.js";
  import RestartAction from "./RestartAction.svelte";

  const DEFAULT_SERVER = "http://localhost:11434/v1";

  const saved = $derived(settings.recallExtract);
  const unavailable = $derived(!saved?.available || settings.readOnly);

  let endpointInput = $state(settings.recallExtract?.endpoint ? "" : DEFAULT_SERVER);
  let keyInput = $state("");
  // Set when the user asks to drop the saved key; a typed key wins.
  let removeKey = $state(false);
  let model = $state(settings.recallExtract?.model ?? "");
  let models = $state<string[]>([]);
  // Set once a server lists no models, so the model's name is typed.
  let typeModel = $state(false);
  let testState = $state<"idle" | "testing" | "listed" | "works" | "failed">("idle");
  let testError = $state("");
  let saving = $state(false);
  let saveError = $state("");
  // Remounts the switch after a failed save, since it flips itself on click.
  let toggleRevision = $state(0);
  // Set while a save restarts the daemon itself, so the manual restart
  // notice stays hidden.
  let autoRestarting = $state(false);

  const busy = $derived(saving || settings.restarting || testState === "testing");
  const endpoint = $derived(endpointInput.trim());
  const canTest = $derived(!!endpoint || !!saved?.endpoint);
  // An omitted key keeps the saved one; an empty one removes it.
  const keyUpdate = $derived(keyInput ? { api_key: keyInput } : removeKey ? { api_key: "" } : {});
  // While Recall is on, any edit needs Save to take effect.
  const dirty = $derived(
    !!saved?.enabled &&
      (!!endpoint || !!keyInput || removeKey || (!!model && model !== saved.model)),
  );
  // Recall turns on, or a change saves, only once Test says the chosen model
  // works on this server and key. Turning back on with the saved setup
  // unchanged needs no Test, unless a Test has just failed.
  const canTurnOn = $derived(
    !!model &&
      (testState === "works" ||
        (testState !== "failed" && !endpoint && !keyInput && !removeKey && model === saved?.model)),
  );
  // A chosen model that Test hasn't checked is why the switch and Save wait.
  // The key's removal hint already says so while only the key is dropped.
  const needsTest = $derived(
    !!model &&
      (testState === "idle" || testState === "listed") &&
      !canTurnOn &&
      !(removeKey && !keyInput && !endpoint),
  );
  // Before a Test, the saved model is the only choice.
  const modelChoices = $derived(models.length > 0 ? models : saved?.model ? [saved.model] : []);
  const modelOptions: TypeaheadOption[] = $derived(
    modelChoices.map((name) => ({ name, label: name })),
  );
  const modelPlaceholder = $derived(
    models.length > 0 ? m.settings_recall_model_choose() : m.settings_recall_model_placeholder(),
  );

  function clearTest(): void {
    testState = "idle";
    testError = "";
  }

  // A model list from another server or key no longer applies.
  function editedServer(): void {
    clearTest();
    models = [];
    typeModel = false;
    model = saved?.model ?? "";
  }

  function chooseModel(name: string): void {
    model = name;
    if (testState !== "listed") clearTest();
    else testState = "idle";
  }

  async function test(): Promise<void> {
    if (!canTest || busy) return;
    // The first Test lists models; once one is picked, Test checks it.
    // Dropping the key changes nothing else, so Test checks the saved model.
    const keyRemovedOnly = removeKey && !endpoint && !keyInput && !!model && model === saved?.model;
    const checkModel = !!model && (models.length > 0 || typeModel || keyRemovedOnly);
    testState = "testing";
    testError = "";
    try {
      const res = await ConfigService.postApiV1ConfigRecallTest({
        ...(endpoint ? { endpoint } : {}),
        ...keyUpdate,
        ...(checkModel ? { model } : {}),
      });
      if (checkModel) {
        testState = "works";
        return;
      }
      models = res.models ?? [];
      typeModel = models.length === 0;
      if (!models.includes(model)) model = models.length === 1 ? models[0]! : "";
      testState = "listed";
    } catch (e) {
      testError = generatedErrorMessage(e) || m.settings_recall_test_failed();
      testState = "failed";
      if (!checkModel) typeModel = true;
    }
  }

  async function save(enabled: boolean): Promise<void> {
    if (saving || !saved) return;
    saving = true;
    saveError = "";
    const body: RecallExtractSave = enabled
      ? { enabled, model, ...(endpoint ? { endpoint } : {}), ...keyUpdate }
      : { enabled };
    const ok = await settings.save({ recall_extract: body });
    saving = false;
    if (!ok) {
      saveError = settings.saveError || m.settings_recall_save_failed();
      toggleRevision++;
      return;
    }
    if (enabled) {
      endpointInput = "";
      keyInput = "";
      removeKey = false;
      editedServer();
    }
    if (settings.restartRequired && settings.restartSupported) {
      autoRestarting = true;
      try {
        await settings.restartDaemon(null);
      } finally {
        autoRestarting = false;
      }
    }
  }
</script>

<div class="recall-settings">
  {#if !saved}
    <p class="setting-hint">{m.settings_recall_unavailable()}</p>
  {:else}
    {#if unavailable}
      <p class="setting-hint">{m.settings_recall_unavailable()}</p>
    {/if}
    <div class="setting-row">
      <span class="setting-label">{m.settings_recall_server_label()}</span>
      <div class="control-stack">
        <TextInput
          class="setting-input"
          size="md"
          type="url"
          block
          placeholder={saved.endpoint || DEFAULT_SERVER}
          ariaLabel={m.settings_recall_server_label()}
          disabled={unavailable || busy}
          bind:value={endpointInput}
          oninput={editedServer}
        />
        <p class="setting-hint">
          {saved.endpoint ? m.settings_recall_server_keep() : m.settings_recall_server_hint()}
        </p>
      </div>
    </div>

    <div class="setting-row">
      <span class="setting-label">{m.settings_recall_key_label()}</span>
      <div class="control-stack">
        <TextInput
          class="setting-input"
          size="md"
          type="password"
          block
          autocomplete="off"
          placeholder={m.settings_recall_key_placeholder()}
          ariaLabel={m.settings_recall_key_label()}
          disabled={unavailable || busy}
          bind:value={keyInput}
          oninput={editedServer}
        />
        <!-- A typed key or server replaces the saved key. -->
        {#if saved.api_key_source === "saved" && !keyInput && !endpoint}
          <p class="setting-hint">
            {#if !removeKey}
              {m.settings_recall_key_saved()}
            {:else if saved.enabled}
              {m.settings_recall_key_removing()}
            {:else}
              {m.settings_recall_key_removing_off()}
            {/if}
          </p>
          <Button
            disabled={unavailable || busy}
            onclick={() => {
              removeKey = !removeKey;
              editedServer();
            }}
          >
            {removeKey ? m.settings_recall_key_keep() : m.settings_recall_key_remove()}
          </Button>
        {:else if saved.api_key_source === "env"}
          <p class="setting-hint">{m.settings_recall_key_env()}</p>
        {/if}
      </div>
    </div>

    <div class="setting-row">
      <span class="setting-label">{m.settings_recall_model_label()}</span>
      <div class="control-stack">
        {#if typeModel}
          <TextInput
            class="setting-input model-input"
            size="md"
            block
            autocomplete="off"
            ariaLabel={m.settings_recall_model_label()}
            disabled={unavailable || busy}
            bind:value={model}
            oninput={clearTest}
          />
          <p class="setting-hint">{m.settings_recall_model_type_hint()}</p>
        {:else}
          <Typeahead
            options={modelOptions}
            value={model}
            disabled={unavailable || busy || modelChoices.length === 0}
            fallbackLabel={model || modelPlaceholder}
            placeholder={modelPlaceholder}
            title={m.settings_recall_model_label()}
            emptyLabel={m.settings_recall_model_none()}
            onselect={chooseModel}
          />
        {/if}
      </div>
    </div>

    <div class="setting-row test-setting-row">
      <span class="setting-label"></span>
      <div class="test-row" role="status" aria-live="polite">
        <Button disabled={unavailable || busy || !canTest} onclick={() => void test()}>
          {m.settings_recall_test()}
        </Button>
        {#if testState === "testing"}
          <Spinner size={14} label={m.settings_recall_testing()} />
        {:else if testState === "listed" && models.length === 0}
          <span class="test-warn">{m.settings_recall_test_none()}</span>
        {:else if testState === "listed"}
          <span class="test-ok">
            {m.settings_recall_test_found({
              count: models.length,
              countLabel: formatCount(models.length),
            })}
          </span>
        {:else if testState === "works"}
          <span class="test-ok">{m.settings_recall_test_works()}</span>
        {:else if testState === "failed"}
          <span class="setting-error">{testError}</span>
        {/if}
        {#if needsTest}
          <span class="setting-hint">{m.settings_recall_test_needed()}</span>
        {/if}
      </div>
    </div>

    <!-- Turning Recall on or off, or saving, restarts the daemon at once and
         reloads the page, so the warning shows before either control. -->
    {#if settings.restartSupported && !unavailable}
      <div class="setting-row restart-notice-row">
        <span class="setting-label"></span>
        <div class="control-stack">
          <p class="setting-hint">{m.settings_recall_restart_notice()}</p>
        </div>
      </div>
    {/if}

    <div class="setting-row toggle-row">
      <span class="setting-label">{m.settings_recall_toggle_label()}</span>
      {#key toggleRevision}
        <Toggle
          checked={saved.enabled}
          disabled={unavailable || busy || (!saved.enabled && !canTurnOn)}
          ariaLabel={m.settings_recall_toggle_label()}
          onchange={(on) => void save(on)}
        >
          {saved.enabled ? m.appearance_on() : m.appearance_off()}
        </Toggle>
      {/key}
    </div>

    {#if dirty || saveError}
      <div class="setting-row">
        <span class="setting-label"></span>
        <div class="control-stack">
          {#if dirty}
            <Button
              tone="info"
              surface="solid"
              disabled={unavailable || busy || !canTurnOn}
              onclick={() => void save(true)}
            >
              {saving ? m.settings_recall_saving() : m.settings_recall_save()}
            </Button>
          {/if}
          {#if saveError}
            <p class="setting-error" role="alert">{saveError}</p>
          {/if}
        </div>
      </div>
    {/if}

    {#if settings.restartRequired && !autoRestarting}
      <div class="setting-row">
        <span class="setting-label"></span>
        <RestartAction notice={m.settings_privacy_restart_notice()} />
      </div>
    {/if}
  {/if}
</div>

<style>
  /* Rows use the shared settings grid from SettingsPage. */
  .recall-settings {
    /* Every control uses the text fields' size: the page's 12px on desktop,
       and the larger touch size on phone. */
    --kit-control-font-size: var(--font-size-sm);
    --typeahead-control-font-size: var(--font-size-sm);
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
  }

  .setting-row:not(.toggle-row) > .setting-label,
  .control-stack {
    align-self: baseline;
  }

  /* Hints and errors wrap at the fields' right edge. */
  .control-stack,
  .test-row {
    max-width: 360px;
  }

  .control-stack {
    /* The model picker matches the text fields above it, text inset included. */
    --typeahead-min-width: 100%;
    --typeahead-max-width: 100%;
    --typeahead-control-padding: 0 var(--space-3);
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
    width: 100%;
    min-width: 0;
  }

  /* The typed model name keeps the picker's font, so switching between
     them doesn't change how the name looks. */
  .control-stack :global(.setting-input.kit-text-input:not(.model-input)) {
    font-family: var(--font-mono, monospace);
  }

  /* A placeholder reads as a hint, never as a typed value. */
  .control-stack :global(.setting-input.kit-text-input input::placeholder) {
    color: var(--text-muted);
    opacity: 0.7;
  }

  /* Test sits closer to the fields it checks than to the switch below. */
  .test-setting-row {
    margin-top: calc(var(--space-3) - var(--space-5));
  }

  /* The restart warning belongs to the switch below it. */
  .restart-notice-row {
    margin-bottom: calc(var(--space-3) - var(--space-5));
  }

  .toggle-row :global(.kit-toggle__label) {
    font-size: var(--kit-control-font-size);
  }

  .test-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
  }

  .setting-hint,
  .setting-error,
  .test-ok,
  .test-warn {
    margin: 0;
    font-size: 11px;
    line-height: 1.4;
  }

  .setting-hint {
    color: var(--text-muted);
  }

  .setting-error {
    color: var(--accent-red, #ef4444);
    overflow-wrap: anywhere;
  }

  /* A Test error of any length starts on its own line. */
  .test-row .setting-error {
    flex-basis: 100%;
  }

  .test-ok {
    color: var(--accent-green, #22c55e);
  }

  .test-warn {
    color: var(--accent-amber, #f59e0b);
  }
</style>
