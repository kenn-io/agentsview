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
  import RemovableFilterChip from "./RemovableFilterChip.svelte";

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
  const selectedStatuses = $derived(
    sessions.filters.termination
      .split(",")
      .filter((s) => s.length > 0),
  );

  function statusLabel(status: string): string {
    switch (status) {
      case "active":
        return m.sidebar_active();
      case "stale":
        return m.sidebar_stale();
      case "unclean":
        return m.sidebar_unclean();
      default:
        return status;
    }
  }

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

  function removeStatusTitle(status: string): string {
    return m.analytics_filters_remove_status({ status: statusLabel(status) });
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
      <RemovableFilterChip
        onclick={clearProject}
        title={m.shared_active_filters_clear_project()}
      >
        {sessions.filters.project}
      </RemovableFilterChip>
    {/if}

    {#each selectedMachines as machine (machine)}
      <RemovableFilterChip
        onclick={() => removeMachine(machine)}
        title={removeMachineTitle(machine)}
      >
        {sessions.machineLabel(machine)}
      </RemovableFilterChip>
    {/each}

    {#each selectedBranches as branch (branch.token)}
      <RemovableFilterChip
        onclick={() => removeBranch(branch.token)}
        title={removeBranchTitle(branch.label)}
      >
        {branch.label}
      </RemovableFilterChip>
    {/each}

    {#each selectedAgents as agent (agent)}
      <RemovableFilterChip
        onclick={() => removeAgent(agent)}
        title={removeAgentTitle(agent)}
      >
        <span
          class="agent-chip-dot"
          style:background={agentColor(agent)}
        ></span>
        {agentLabel(agent)}
      </RemovableFilterChip>
    {/each}

    {#each selectedStatuses as status (status)}
      <RemovableFilterChip
        onclick={() => sessions.toggleTerminationStatus(status)}
        title={removeStatusTitle(status)}
      >
        {m.analytics_filters_status({ status: statusLabel(status) })}
      </RemovableFilterChip>
    {/each}

    {#if sessions.filters.minUserMessages > 0}
      <RemovableFilterChip
        onclick={() => sessions.setMinUserMessagesFilter(0)}
        title={m.shared_active_filters_clear_min_prompts()}
      >
        {m.shared_active_filters_min_prompts({ count: sessions.filters.minUserMessages })}
      </RemovableFilterChip>
    {/if}

    {#if sessions.filters.recentlyActive}
      <RemovableFilterChip
        onclick={() => sessions.setRecentlyActiveFilter(false)}
        title={m.shared_active_filters_clear_recently_active()}
      >
        {m.shared_active_filters_active24h()}
      </RemovableFilterChip>
    {/if}

    {#if sessions.filters.hideUnknownProject}
      <RemovableFilterChip
        onclick={() => sessions.setHideUnknownProjectFilter(false)}
        title={m.shared_active_filters_clear_hidden_unknown()}
      >
        {m.shared_active_filters_unknown_hidden()}
      </RemovableFilterChip>
    {/if}

    {#each projectFilters as project (project)}
      <RemovableFilterChip
        onclick={() => onRemoveProject?.(project)}
        title={removeProjectTitle(project)}
      >
        {project}
      </RemovableFilterChip>
    {/each}

    {#if !sessions.filters.includeOneShot}
      <RemovableFilterChip
        onclick={() => sessions.setIncludeOneShotFilter(true)}
        title={m.shared_active_filters_clear_single_turn()}
      >
        {m.shared_active_filters_single_turn_hidden()}
      </RemovableFilterChip>
    {/if}

    {#if sessions.filters.includeAutomated}
      <RemovableFilterChip
        onclick={() => sessions.setIncludeAutomatedFilter(false)}
        title={m.shared_active_filters_clear_automated()}
      >
        {m.shared_active_filters_automated_included()}
      </RemovableFilterChip>
    {/if}

    {#each modelFilters as model (model)}
      <RemovableFilterChip
        onclick={() => onRemoveModel?.(model)}
        title={removeModelTitle(model)}
      >
        {model}
      </RemovableFilterChip>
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

  .agent-chip-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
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
