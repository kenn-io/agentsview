import type { SegmentedControlOption } from "@kenn-io/kit-ui";
import { m } from "../../i18n/index.js";

export type OutputMode = "raw" | "formatted";

/** The Raw / Formatted choice tool output and typed prompts share. */
export function outputModeOptions(): SegmentedControlOption[] {
  return [
    { value: "raw", label: m.tool_block_raw() },
    { value: "formatted", label: m.tool_block_formatted() },
  ];
}
