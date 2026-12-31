import type { ServiceSessionDetail } from "../generated/index.js";

/** Session data with sidebar hydration state. */
export interface Session extends ServiceSessionDetail {
  is_teammate?: boolean;
  /** IDs the sidebar left out of this conversation, each run after a listed ID. */
  omitted_runs?: string[][];
  /** True until a sidebar index row has been hydrated. */
  is_index_only?: boolean;
}
