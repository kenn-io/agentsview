<script lang="ts">
  import { formatCount } from "../../utils/format.js";
  import { errorTelemetry } from "../../utils/error-telemetry.js";
  import type { ErrorKind } from "../../utils/telemetry.js";
  import { Button, overlayScrollbars, type ChipTone } from "@kenn-io/kit-ui";
  import { SvelteSet } from "svelte/reactivity";
  import type {
    DbSessionTiming,
    SessionToolSequence,
    SessionToolSequenceCall,
    SessionToolSequencesResponse,
  } from "../../api/generated/index.js";
  import { m } from "../../i18n/index.js";
  import { ChevronRightIcon, InfoIcon, WorkflowIcon } from "../../icons.js";
  import { type ScrollCall } from "../../stores/ui.svelte.js";
  import { TOOL_OUTCOMES, outcomeLabel, type ToolOutcome } from "../../utils/tool-outcomes.js";
  import { summarizeToolInputPreview } from "../../utils/tool-summary.js";
  import ToolCallRow from "./ToolCallRow.svelte";
  import ToolOutcomeDot from "./ToolOutcomeDot.svelte";

  interface Props {
    data: SessionToolSequencesResponse | null;
    sessionId: string;
    loading: boolean;
    failed: boolean;
    unavailable?: boolean;
    errorTelemetryKind: ErrorKind;
    onretry?: (() => void) | undefined;
    /** Drops the panel's own background and scroll so a page section can host it. */
    embedded?: boolean;
    /** The session's live timing, the same snapshot the timing view shows. */
    timing?: DbSessionTiming | null;
  }

  let {
    data,
    sessionId,
    loading,
    failed,
    unavailable = false,
    errorTelemetryKind,
    onretry = undefined,
    embedded = false,
    timing = null,
  }: Props = $props();

  type Ending = SessionToolSequence["ending"];

  const uid = $props.id();
  const ENDING_TONES: Record<Ending, ChipTone> = {
    recovered: "success",
    abandoned: "danger",
    open: "warning",
    unknown: "neutral",
  };

  // Timing carries each call's stored call_index, falling back to its list position for legacy callers, so skipped indexes match their exact duration even when tool IDs repeat or are blank.
  const timingByPosition = $derived(
    new Map(
      (timing?.turns ?? []).flatMap((turn) =>
        turn.calls.map((call, index) => {
          const callIndex =
            call.call_index !== undefined && call.call_index > index ? call.call_index : index;
          return [`${turn.ordinal}:${callIndex}`, call] as const;
        }),
      ),
    ),
  );

  function durationOf(call: SessionToolSequenceCall): number | null {
    const timed = timingByPosition.get(`${call.ordinal}:${call.call_index}`);
    // Timing can lag or lead the sequences by a sync, so a call whose ID disagrees stays unmeasured.
    if (!timed || (timed.tool_use_id ?? "") !== (call.tool_use_id ?? "")) return null;
    return timed.duration_ms;
  }

  const openSequences = new SvelteSet<string>();
  const openCalls = new SvelteSet<string>();

  function countArgs(count: number) {
    return { count, countLabel: formatCount(count) };
  }

  function toggle(set: SvelteSet<string>, key: string) {
    if (set.has(key)) set.delete(key);
    else set.add(key);
  }

  function endingLabel(ending: Ending): string {
    switch (ending) {
      case "recovered":
        return m.tool_sequences_ending_recovered();
      case "abandoned":
        return m.tool_sequences_ending_abandoned();
      case "open":
        return m.tool_sequences_ending_open();
      case "unknown":
        return m.tool_sequences_ending_unknown();
    }
  }

  function endingExplanation(ending: Ending): string {
    switch (ending) {
      case "recovered":
        return m.tool_sequences_recovered_explanation();
      case "abandoned":
        return m.tool_sequences_abandoned_explanation();
      case "open":
        return m.tool_sequences_open_explanation();
      case "unknown":
        return m.tool_sequences_unknown_explanation();
    }
  }

  function callTag(call: SessionToolSequenceCall): { label: string; title?: string } | null {
    if (call.repeat === "identical") return { label: m.tool_sequences_repeat_identical() };
    if (call.repeat === "near_identical") {
      return {
        label: m.tool_sequences_repeat_near_identical(),
        title: m.tool_sequences_repeat_near_identical_title(),
      };
    }
    if (call.tool_changed) return { label: m.tool_sequences_tool_changed() };
    return null;
  }

  function sequenceFlags(sequence: SessionToolSequence): string[] {
    const flags: string[] = [];
    if (sequence.identical) flags.push(m.tool_sequences_flag_identical());
    if (sequence.near_identical) flags.push(m.tool_sequences_flag_near_identical());
    if (sequence.tool_changed) flags.push(m.tool_sequences_flag_tool_switch());
    return flags;
  }

  type Step = { tool: string; outcome: ToolOutcome; count: number } | { more: number };

  // The server keeps the first calls and the last one, so omitted calls sit before the last shown call.
  function hiddenBefore(sequence: SessionToolSequence): number {
    return sequence.omitted_calls > 0 && sequence.calls.length > 1 ? sequence.calls.length - 1 : -1;
  }

  // Back-to-back calls with the same tool and outcome collapse into one step with a count.
  function steps(sequence: SessionToolSequence): Step[] {
    const out: Step[] = [];
    const gap = hiddenBefore(sequence);
    sequence.calls.forEach((call, index) => {
      if (index === gap) out.push({ more: sequence.omitted_calls });
      const last = out.at(-1);
      if (last && "tool" in last && last.tool === call.tool_name && last.outcome === call.outcome)
        last.count++;
      else out.push({ tool: call.tool_name, outcome: call.outcome, count: 1 });
    });
    if (sequence.omitted_calls > 0 && gap < 0) out.push({ more: sequence.omitted_calls });
    return out;
  }

  function messageRange(sequence: SessionToolSequence): string {
    const first = sequence.calls[0]?.ordinal;
    const last = sequence.calls.at(-1)?.ordinal;
    if (first === undefined || last === undefined) return "";
    if (first === last) return m.tool_sequences_message({ ordinal: first });
    return m.tool_sequences_messages_range({ first, last });
  }

  function previewNote(total: number, omitted: number) {
    return m.tool_sequences_preview_shows({
      ...countArgs(total),
      shownLabel: formatCount(total - omitted),
    });
  }

  // The row's link names the call so the transcript can refuse a message that no longer holds it.
  // A call with no tool ID also carries the revision, since its position alone can't identify it.
  // Some agents derive tool IDs from position, so the call's fingerprint rides along too.
  function scrollCall(call: SessionToolSequenceCall): ScrollCall {
    const revision = data?.transcript_revision;
    const fingerprint = call.call_fingerprint;
    return call.tool_use_id || !revision
      ? { index: call.call_index, toolUseId: call.tool_use_id, fingerprint }
      : { index: call.call_index, toolUseId: "", revision, fingerprint };
  }

  // A sequence keeps its first call across refreshes, so that call keeps its expanded state.
  function sequenceKey(sequence: SessionToolSequence): string {
    const first = sequence.calls[0];
    return `${sessionId}-${first?.ordinal}-${first?.call_index}`;
  }
</script>

<section
  class="tool-sequences-panel"
  class:embedded
  aria-labelledby="{uid}-title"
  aria-busy={loading}
  {@attach !embedded ? overlayScrollbars({ axis: "both" }) : undefined}
>
  <header class="panel-head">
    <div class="panel-title-block">
      <div class="panel-heading">
        <WorkflowIcon size={14} aria-hidden="true" />
        <h2 id="{uid}-title">{m.tool_sequences_title()}</h2>
        {#if data && !failed && data.total_tool_calls > 0}
          <span
            class="count"
            title={m.tool_sequences_sequence_count(countArgs(data.total_sequences))}
          >
            <span aria-hidden="true">{formatCount(data.total_sequences)}</span>
            <span class="kit-sr-only">
              {m.tool_sequences_sequence_count(countArgs(data.total_sequences))}
            </span>
          </span>
        {/if}
      </div>
      {#if loading && !data}
        <p class="panel-sub">{m.tool_sequences_loading()}</p>
      {:else if data && !failed && data.total_tool_calls > 0}
        <p class="panel-sub">
          {m.tool_sequences_sequence_calls(countArgs(data.total_sequence_calls))} ·
          {m.tool_sequences_session_calls(countArgs(data.total_tool_calls))}
        </p>
      {/if}
    </div>
    {#if data && !failed && data.sequences.length > 0}
      <ul class="legend" aria-label={m.tool_sequences_legend()}>
        {#each TOOL_OUTCOMES as outcome (outcome)}
          <li><ToolOutcomeDot {outcome} />{outcomeLabel(outcome)}</li>
        {/each}
      </ul>
    {/if}
  </header>

  {#if loading && !data}
    <div class="box skeleton" aria-hidden="true">
      <div class="skel"></div>
      <div class="skel"></div>
      <div class="skel"></div>
    </div>
  {:else if unavailable && !data}
    <p class="state">{m.tool_sequences_unavailable()}</p>
  {:else if failed && !data}
    <div
      class="state state-error"
      data-kit-tone="danger"
      role="alert"
      {@attach errorTelemetry(errorTelemetryKind)}
    >
      <span>{m.tool_sequences_error()}</span>
      {#if onretry}
        <Button
          size="sm"
          tone="neutral"
          surface="outline"
          label={m.tool_sequences_retry()}
          onclick={onretry}
        />
      {/if}
    </div>
  {:else if data}
    {#if data.total_tool_calls === 0}
      <p class="state">{m.tool_sequences_none_recorded()}</p>
    {:else if data.total_sequences === 0}
      <p class="state">{m.tool_sequences_no_sequences()}</p>
    {:else}
      <div class="box">
        {#each data.sequences as sequence, index (sequenceKey(sequence))}
          {@const key = sequenceKey(sequence)}
          {@const open = openSequences.has(key)}
          {@const flags = sequenceFlags(sequence)}
          {@const gap = hiddenBefore(sequence)}
          <div class="sequence" class:open>
            <button
              type="button"
              class="sequence-row"
              aria-expanded={open}
              aria-controls={open ? `${uid}-seq-${index}` : undefined}
              onclick={() => toggle(openSequences, key)}
            >
              <ChevronRightIcon class="chev" size={12} aria-hidden="true" />
              <span class="flow">
                {#each steps(sequence) as step, stepIndex (stepIndex)}
                  {#if stepIndex > 0}<span class="arrow" aria-hidden="true">→</span>{/if}
                  {#if "more" in step}
                    <span class="step more">
                      {m.tool_sequences_more_calls(countArgs(step.more))}
                    </span>
                  {:else}
                    <span class="step">
                      <ToolOutcomeDot outcome={step.outcome} />{step.tool}<span class="kit-sr-only">
                        , {outcomeLabel(step.outcome)}
                      </span>{#if step.count > 1}<span class="times">×{step.count}</span>{/if}
                    </span>
                  {/if}
                {/each}
              </span>
              {#if flags.length > 0}
                <span class="facts">{flags.join(" · ")}</span>
              {/if}
              <span class="where">{messageRange(sequence)}</span>
              <span class="ending" title={endingExplanation(sequence.ending)}>
                <i
                  class="ending-dot"
                  class:hollow={sequence.ending === "unknown"}
                  data-kit-tone={ENDING_TONES[sequence.ending]}
                  aria-hidden="true"
                ></i>
                {endingLabel(sequence.ending)}
              </span>
            </button>
            {#if open}
              <div class="calls" id="{uid}-seq-{index}">
                {#each
                  sequence.calls as call, callIndex (`${call.ordinal}-${call.call_index}-${call.tool_use_id}`)
                }
                  {@const callKey = `${key}-${call.ordinal}-${call.call_index}`}
                  {@const callOpen = openCalls.has(callKey)}
                  {#if callIndex === gap}
                    <p class="omit">
                      <InfoIcon size={12} aria-hidden="true" />
                      {m.tool_sequences_calls_hidden_between({
                        ...countArgs(sequence.omitted_calls),
                        from: sequence.calls[callIndex - 1]!.ordinal,
                        to: call.ordinal,
                      })}
                    </p>
                  {/if}
                  <ToolCallRow
                    {sessionId}
                    ordinal={call.ordinal}
                    tool={call.tool_name}
                    input={
                      call.input_preview
                        ? summarizeToolInputPreview(call.input_preview)
                        : m.tool_sequences_no_input()
                    }
                    inputTitle={call.input_preview}
                    outcome={call.outcome}
                    tag={callTag(call)}
                    resultBytes={call.result_bytes}
                    durationMs={durationOf(call)}
                    call={scrollCall(call)}
                    expanded={callOpen}
                    detailId="{uid}-call-{index}-{callIndex}"
                    ontoggle={() => toggle(openCalls, callKey)}
                  >
                    <div class="detail" id="{uid}-call-{index}-{callIndex}">
                      <dl class="evidence">
                        <div class="ev">
                          <dt>{m.tool_sequences_input()}</dt>
                          <dd>
                            {#if call.input_preview}
                              <!-- svelte-ignore a11y_no_noninteractive_tabindex (scrollable preview needs keyboard access) -->
                              <pre
                                tabindex="0"
                                role="region"
                                aria-label={m.tool_sequences_input()}
                                {@attach overlayScrollbars({ axis: "both" })}
                                >{call.input_preview}</pre>
                            {:else}
                              <p class="none">{m.tool_sequences_no_input()}</p>
                            {/if}
                            {#if call.input_preview && call.input_omitted_bytes > 0}
                              <p class="note">
                                {previewNote(call.input_bytes, call.input_omitted_bytes)}
                                <span class="cut">
                                  {m.tool_sequences_full_input_in_message({
                                    ordinal: call.ordinal,
                                  })}
                                </span>
                              </p>
                            {/if}
                          </dd>
                        </div>
                        <div class="ev">
                          <dt>{m.tool_sequences_result()}</dt>
                          <dd>
                            {#if call.result_content_unknown && call.outcome === "unknown"}
                              <p class="none">{m.tool_sequences_result_unknown()}</p>
                            {/if}
                            {#if call.result_preview}
                              <!-- svelte-ignore a11y_no_noninteractive_tabindex (scrollable preview needs keyboard access) -->
                              <pre
                                tabindex="0"
                                role="region"
                                aria-label={m.tool_sequences_result()}
                                {@attach overlayScrollbars({ axis: "both" })}
                                >{call.result_preview}</pre>
                            {:else if call.result_bytes !== null && call.result_bytes > 0}
                              <p class="none">
                                {m.tool_sequences_result_unavailable(countArgs(call.result_bytes))}
                              </p>
                            {:else if call.result_bytes === 0}
                              <p class="none">{m.tool_sequences_result_empty()}</p>
                            {:else if !(call.result_content_unknown && call.outcome === "unknown")}
                              <p class="none">{m.tool_sequences_result_size_unknown()}</p>
                            {/if}
                            {#if
                              call.result_preview &&
                              call.result_bytes !== null &&
                              call.result_omitted_bytes !== null &&
                              call.result_omitted_bytes > 0
                            }
                              <p class="note">
                                {previewNote(call.result_bytes, call.result_omitted_bytes)}
                                <span class="cut">
                                  {m.tool_sequences_full_result_in_message({
                                    ordinal: call.ordinal,
                                  })}
                                </span>
                              </p>
                            {/if}
                          </dd>
                        </div>
                      </dl>
                      <p class="idline">
                        {call.tool_use_id || m.tool_sequences_missing_identity()}
                      </p>
                    </div>
                  </ToolCallRow>
                {/each}
                {#if sequence.omitted_calls > 0 && gap < 0}
                  <p class="omit">
                    <InfoIcon size={12} aria-hidden="true" />
                    {m.tool_sequences_calls_not_shown(countArgs(sequence.omitted_calls))}
                  </p>
                {/if}
                <p class="explain">
                  <b>{endingLabel(sequence.ending)}.</b>
                  {endingExplanation(sequence.ending)}
                  {#if sequence.total_calls > 1}
                    {m.tool_sequences_calls_in_row(countArgs(sequence.total_calls))}
                  {/if}
                </p>
              </div>
            {/if}
          </div>
        {/each}
      </div>
      {#if data.omitted_sequences > 0 || data.omitted_calls > 0}
        <p class="omit">
          <InfoIcon size={12} aria-hidden="true" />
          <span>
            {#if data.omitted_sequences > 0}
              {m.tool_sequences_showing_sequences({
                ...countArgs(data.total_sequences),
                shownLabel: formatCount(data.sequences.length),
              })}
            {/if}
            {#if data.omitted_calls > 0}
              {m.tool_sequences_calls_not_shown(countArgs(data.omitted_calls))}
            {/if}
          </span>
        </p>
      {/if}
    {/if}
  {/if}
</section>

<style>
  /* Named, since each call row is a container too and would otherwise answer the queries for its detail. */
  .tool-sequences-panel {
    container: tool-sequences / inline-size;
    max-height: clamp(10rem, 34vh, 24rem);
    min-width: 0;
    overflow: auto;
    /* The panel sits on the transcript's shared reading column, under
       SignalPanel; its fill and bottom rule span the column, not the pane. */
    margin-inline: max(12px, calc((100% - var(--reading-column)) / 2));
    padding: 10px 12px var(--space-5);
    background: var(--bg-inset);
    border-bottom: 1px solid var(--border-default);
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }

  /* Dark: the same raised band as SignalPanel, which this panel continues. */
  :global(:root.dark) .tool-sequences-panel:not(.embedded) {
    background: color-mix(in srgb, var(--text-primary) 4%, var(--bg-surface));
  }

  .tool-sequences-panel.embedded {
    max-height: none;
    overflow: visible;
    margin-inline: 0;
    padding: 0;
    background: none;
    border-bottom: 0;
  }

  .panel-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: var(--space-2) var(--space-6);
    margin-bottom: var(--space-4);
  }

  .panel-heading {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    color: var(--text-muted);
  }

  h2 {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-md);
    font-weight: 600;
  }

  .count {
    padding: 0 5px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-family: var(--font-mono);
    font-size: var(--font-size-2xs);
  }

  .panel-sub {
    margin: 2px 0 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
  }

  .legend {
    display: inline-flex;
    flex-wrap: wrap;
    gap: var(--space-4);
    margin: 0;
    padding: 0;
    list-style: none;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .legend li {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
  }

  /* A sequence's ending uses the same status idiom as the legend and the
     transcript's tool status: a small dot in the status tone (a hollow
     ring for unknown) beside a sentence-case label, with no filled pill. */
  .ending {
    display: inline-flex;
    flex-shrink: 0;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    white-space: nowrap;
  }

  .ending-dot {
    display: inline-block;
    flex-shrink: 0;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--kit-tone, var(--text-muted));
  }

  .ending-dot.hollow {
    width: 7px;
    height: 7px;
    border: 1.5px solid var(--text-muted);
    background: transparent;
  }

  .box {
    min-width: 0;
    overflow: hidden;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
  }

  .sequence + .sequence {
    border-top: 1px solid var(--border-muted);
  }

  button {
    font: inherit;
    color: inherit;
    text-align: left;
    background: none;
    border: 0;
    cursor: pointer;
  }

  .sequence-row {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    width: 100%;
    min-width: 0;
    padding: 7px 10px;
    font-size: var(--font-size-sm);
  }

  .sequence-row:hover {
    background: var(--bg-surface-hover);
  }

  .sequence-row:focus-visible,
  pre:focus-visible {
    outline: var(--focus-ring);
    outline-offset: -2px;
    border-radius: var(--radius-sm);
  }

  .sequence-row :global(.chev) {
    flex-shrink: 0;
    color: var(--text-muted);
    transition: transform 0.18s ease;
  }

  .open > .sequence-row :global(.chev) {
    transform: rotate(90deg);
  }

  .flow {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    flex: 1;
    gap: var(--space-2);
    min-width: 0;
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
  }

  .step {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    min-width: 0;
    padding: 1px var(--space-3);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    background: var(--bg-primary);
    color: var(--text-secondary);
    overflow-wrap: anywhere;
  }

  .step .times {
    color: var(--text-muted);
    font-family: var(--font-sans);
  }

  .step.more {
    border-style: dashed;
    color: var(--text-muted);
    font-family: var(--font-sans);
  }

  .arrow {
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
  }

  .facts,
  .where {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
  }

  .facts {
    min-width: 0;
    overflow-wrap: anywhere;
  }

  .where {
    white-space: nowrap;
  }

  .calls {
    display: grid;
    gap: var(--space-1);
    padding: 0 10px var(--space-4) 30px;
  }

  .detail,
  .evidence {
    display: grid;
    gap: var(--space-3);
    margin: 0;
  }

  .detail {
    padding: var(--space-1) var(--space-4) var(--space-4) 28px;
  }

  .ev {
    display: grid;
    grid-template-columns: 3.5rem minmax(0, 1fr);
    gap: var(--space-4);
    font-size: var(--font-size-xs);
  }

  dt {
    padding-top: var(--space-2);
    color: var(--text-muted);
  }

  dd {
    min-width: 0;
    margin: 0;
  }

  pre {
    max-height: 9.5em;
    margin: 0;
    padding: 5px var(--space-4);
    overflow: auto;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    background: var(--tool-bg);
    color: var(--text-primary);
    font: 11px/1.45 var(--font-mono);
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  .note {
    margin: 3px 0 0;
    color: var(--text-muted);
  }

  .cut {
    color: color-mix(in srgb, var(--accent-amber) 72%, var(--text-primary));
  }

  .none {
    margin: 0;
    padding-top: var(--space-2);
    color: var(--text-muted);
    font-style: italic;
  }

  .idline {
    margin: 0;
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: var(--font-size-2xs);
    overflow-wrap: anywhere;
  }

  .explain {
    margin: 0;
    padding: var(--space-2) var(--space-1) 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .explain b {
    color: var(--text-secondary);
    font-weight: 600;
  }

  .omit {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    margin: var(--space-4) 0 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .calls .omit {
    margin: var(--space-1) 0;
  }

  .state {
    margin: 0;
    padding: 14px var(--space-5);
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    text-align: center;
  }

  .state-error {
    display: flex;
    align-items: center;
    justify-content: center;
    flex-wrap: wrap;
    gap: var(--space-4);
    border-style: solid;
    border-color: var(--kit-tone-border);
    background: var(--kit-tone-band-bg);
    color: var(--kit-tone-ink);
  }

  .skel {
    height: 30px;
    background: linear-gradient(
      90deg,
      var(--bg-surface) 0%,
      var(--bg-surface-hover) 50%,
      var(--bg-surface) 100%
    );
    background-size: 200% 100%;
    animation: skeleton-sweep 1.2s linear infinite;
  }

  .skel + .skel {
    border-top: 2px solid var(--bg-inset);
  }

  @keyframes skeleton-sweep {
    to {
      background-position: -200% 0;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .skel {
      animation: none;
    }

    .sequence-row :global(.chev) {
      transition: none;
    }
  }

  @container tool-sequences (max-width: 520px) {
    .legend {
      display: none;
    }

    .sequence-row {
      flex-wrap: wrap;
      row-gap: var(--space-2);
    }

    .flow {
      flex-basis: calc(100% - 22px);
    }

    .facts,
    .where {
      margin-left: 22px;
    }

    .facts + .where {
      margin-left: 0;
    }

    .sequence-row .ending {
      margin-left: auto;
    }

    .calls {
      padding-left: 10px;
    }

    .detail {
      padding-left: var(--space-4);
    }

    .ev {
      grid-template-columns: minmax(0, 1fr);
      gap: var(--space-1);
    }
  }
</style>
