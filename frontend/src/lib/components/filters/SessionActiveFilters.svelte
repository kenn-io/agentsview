<script lang="ts">
  import { m } from "../../i18n/index.js";
  import { sessions } from "../../stores/sessions.svelte.js";
  import { branchTokenLabel } from "../../branchFilters.js";
  import { router } from "../../stores/router.svelte.js";
  import { hasSessionRouteDateIntent } from "../../stores/sessionRouteParams.js";
  import {
    agentColor,
    agentLabel,
  } from "../../utils/agents.js";
  import { XIcon } from "../../icons.js";

  interface Props {
    projectFilters?: string[];
    modelFilters?: string[];
    onRemoveProject?: (project: string) => void;
    onClearProjects?: () => void;
    onRemoveModel?: (model: string) => void;
  }

  let {
    projectFilters = [],
    modelFilters = [],
    onRemoveProject,
    onClearProjects,
    onRemoveModel,
  }: Props = $props();

  const selectedAgents = $derived(
    sessions.filters.agent
      ? sessions.filters.agent.split(",")
      : [],
  );
  const selectedMachines = $derived(
    sessions.selectedMachines,
  );
  const selectedBranches = $derived(
    sessions.selectedBranches.map((token) => ({
      token,
      label: branchTokenLabel(token, m.shared_no_branch()),
    })),
  );

  // Label, pull request, and message count filters narrow only the session
  // list, so this bar (shown on the usage page) neither lists nor counts them.
  const hasFilters = $derived(
    !!sessions.filters.project ||
      sessions.hasSharedFilters ||
      projectFilters.length > 0 ||
    modelFilters.length > 0,
  );

  function removeMachineTitle(machine: string): string {
    return m.shared_active_filters_remove_machine({
      machine: sessions.machineLabel(machine),
    });
  }

  function removeAgentTitle(agent: string): string {
    return m.shared_active_filters_remove_agent({
      agent: agentLabel(agent),
    });
  }

  function removeProjectTitle(project: string): string {
    return m.shared_active_filters_remove_project({ project });
  }

  function removeModelTitle(model: string): string {
    return m.shared_active_filters_remove_model({ model });
  }

  function clearProject() {
    sessions.filters.project = "";
    sessions.activeSessionId = null;
    sessions.load();
  }

  function removeMachine(machine: string) {
    if (machine === sessions.filters.machine) {
      sessions.setMachineFilter(machine);
    } else {
      sessions.toggleMachineFilter(machine);
    }
  }

  function removeBranch(token: string) {
    sessions.toggleBranchFilter(token);
  }

  function removeBranchTitle(label: string): string {
    return m.shared_active_filters_remove_branch({ branch: label });
  }

  function removeAgent(agent: string) {
    sessions.toggleAgentFilter(agent);
  }

  function clearAll() {
    sessions.filters.project = "";
    sessions.clearSessionFilters({
      preserveLabelsAndPR: true,
      clearDateYoke: hasSessionRouteDateIntent(
        router.route,
        router.params,
      ),
    });
    onClearProjects?.();
  }
</script>

{#if hasFilters}
  <div class="active-filters">
    <span class="filters-label">{m.shared_active_filters_label()}</span>

    {#if sessions.filters.project}
      <button
        class="filter-chip"
        onclick={clearProject}
        title={m.shared_active_filters_clear_project()}
      >
        {sessions.filters.project}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/if}

    {#each selectedMachines as machine (machine)}
      <button
        class="filter-chip"
        onclick={() => removeMachine(machine)}
        title={removeMachineTitle(machine)}
      >
        {sessions.machineLabel(machine)}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/each}

    {#each selectedBranches as branch (branch.token)}
      <button
        class="filter-chip"
        onclick={() => removeBranch(branch.token)}
        title={removeBranchTitle(branch.label)}
      >
        {branch.label}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/each}

    {#each selectedAgents as agent (agent)}
      <button
        class="filter-chip"
        onclick={() => removeAgent(agent)}
        title={removeAgentTitle(agent)}
      >
        <span
          class="agent-chip-dot"
          style:background={agentColor(agent)}
        ></span>
        {agentLabel(agent)}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/each}

    {#if sessions.filters.minUserMessages > 0}
      <button
        class="filter-chip"
        onclick={() => sessions.setMinUserMessagesFilter(0)}
        title={m.shared_active_filters_clear_min_prompts()}
      >
        {m.shared_active_filters_min_prompts({ count: sessions.filters.minUserMessages })}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/if}

    {#if sessions.filters.recentlyActive}
      <button
        class="filter-chip"
        onclick={() => sessions.setRecentlyActiveFilter(false)}
        title={m.shared_active_filters_clear_recently_active()}
      >
        {m.shared_active_filters_active24h()}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/if}

    {#if sessions.filters.hideUnknownProject}
      <button
        class="filter-chip"
        onclick={() => sessions.setHideUnknownProjectFilter(false)}
        title={m.shared_active_filters_clear_hidden_unknown()}
      >
        {m.shared_active_filters_unknown_hidden()}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/if}

    {#each projectFilters as project (project)}
      <button
        class="filter-chip"
        onclick={() => onRemoveProject?.(project)}
        title={removeProjectTitle(project)}
      >
        {project}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/each}

    {#if !sessions.filters.includeOneShot}
      <button
        class="filter-chip"
        onclick={() => sessions.setIncludeOneShotFilter(true)}
        title={m.shared_active_filters_clear_single_turn()}
      >
        {m.shared_active_filters_single_turn_hidden()}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/if}

    {#if sessions.filters.includeAutomated}
      <button
        class="filter-chip"
        onclick={() => sessions.setIncludeAutomatedFilter(false)}
        title={m.shared_active_filters_clear_automated()}
      >
        {m.shared_active_filters_automated_included()}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/if}

    {#each modelFilters as model (model)}
      <button
        class="filter-chip"
        onclick={() => onRemoveModel?.(model)}
        title={removeModelTitle(model)}
      >
        {model}
        <span class="chip-x">
          <XIcon size="11" strokeWidth="2.4" aria-hidden="true" />
        </span>
      </button>
    {/each}

    <button
      class="clear-all"
      onclick={clearAll}
      title={m.shared_active_filters_clear_all()}
    >
      {m.shared_active_filters_clear_all_label()}
    </button>
  </div>
{/if}

<style>
  .active-filters {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 16px 6px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
    flex-wrap: wrap;
  }

  .filters-label {
    font-size: 10px;
    font-weight: 500;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.03em;
  }

  .filter-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    height: 22px;
    padding: 0 6px;
    font-size: 11px;
    font-weight: 500;
    color: var(--accent-blue);
    background: color-mix(
      in srgb, var(--accent-blue) 10%, transparent
    );
    border-radius: var(--radius-sm);
    cursor: pointer;
    transition: background 0.1s;
  }

  .filter-chip:hover {
    background: color-mix(
      in srgb, var(--accent-blue) 18%, transparent
    );
  }

  .agent-chip-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    flex-shrink: 0;
  }

  .chip-x {
    display: inline-flex;
    align-items: center;
    opacity: 0.65;
    flex-shrink: 0;
  }

  .clear-all {
    font-size: 11px;
    color: var(--text-muted);
    padding: 2px 6px;
    border-radius: var(--radius-sm);
    cursor: pointer;
  }

  .clear-all:hover {
    color: var(--text-primary);
    background: var(--bg-surface-hover);
  }
</style>
