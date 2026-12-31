import { groupModelName } from "../utils/model.js";

/**
 * The [model_aliases] map the server sends with a session's usage. The session
 * page groups the model names it shows through it, the way Usage and Activity
 * do. Message and usage data keep the reported names, so the Resume command
 * and API callers still see the model the source recorded.
 */
class ModelAliasesStore {
  map: Record<string, string> = $state({});

  set(aliases: Record<string, string> | undefined): void {
    this.map = aliases ?? {};
  }

  /** Returns the model's group, or the name itself when it has none. */
  name(model: string): string {
    return groupModelName(this.map, model);
  }
}

export const modelAliases = new ModelAliasesStore();
