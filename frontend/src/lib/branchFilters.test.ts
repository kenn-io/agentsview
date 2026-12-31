import { describe, expect, it } from "vite-plus/test";
import {
  BRANCH_LIST_SEP,
  NO_BRANCH_FILTER_TOKEN,
  branchFilterToken,
  branchLabel,
  branchNameList,
  branchTokenLabel,
  branchPickerValues,
  reconcileBranchFilterValues,
} from "./branchFilters.js";

describe("branch filter compatibility", () => {
  it("normalizes legacy picker values and preserves no-branch selections", () => {
    expect(
      branchPickerValues([
        branchFilterToken("proj-a", "main"),
        branchFilterToken("proj-b", "main"),
        branchFilterToken("proj-a", ""),
      ]),
    ).toEqual(["main", NO_BRANCH_FILTER_TOKEN]);
  });

  it("preserves existing legacy values while adding plain picker values", () => {
    expect(
      reconcileBranchFilterValues(
        [branchFilterToken("proj-a", "main"), branchFilterToken("proj-b", "dev")],
        ["main", "feature"],
      ),
    ).toEqual([branchFilterToken("proj-a", "main"), "feature"]);
  });

  it("reconciles every qualified value selected by one plain branch", () => {
    const first = branchFilterToken("proj-a", "main");
    const second = branchFilterToken("proj-b", "main");

    expect(reconcileBranchFilterValues([first, second], ["main"])).toEqual([first, second]);
    expect(reconcileBranchFilterValues([second, first], ["main"])).toEqual([second, first]);
  });

  it("uses sentinel values that cannot collide with legal Git branch names", () => {
    // oxlint-disable-next-line no-control-regex -- intentional: the sentinels must contain a control character
    expect(NO_BRANCH_FILTER_TOKEN).toMatch(/[\u0000-\u001f]/);
    expect(
      branchPickerValues(["__agentsview_no_branch__", "__agentsview_no_branch_match__"]),
    ).toEqual(["__agentsview_no_branch__", "__agentsview_no_branch_match__"]);
  });

  it("reduces a stored list to distinct branch names", () => {
    const stored = [
      branchFilterToken("pl1:sha256:alpha", "main"),
      "main",
      branchFilterToken("beta", "dev"),
    ].join(BRANCH_LIST_SEP);

    expect(branchNameList(stored)).toBe(["main", "dev"].join(BRANCH_LIST_SEP));
    expect(branchNameList("")).toBe("");
  });
});

describe("branch filter labels", () => {
  it("keeps empty branch labels distinct from a real unknown branch", () => {
    const noBranch = "(no branch)";
    expect(branchLabel("proj", "", noBranch)).toBe("proj/(no branch)");
    expect(branchLabel("proj", "unknown", noBranch)).toBe("proj/unknown");
    expect(branchTokenLabel(branchFilterToken("proj", ""), noBranch)).toBe("proj/(no branch)");
    expect(branchTokenLabel(branchFilterToken("proj", ""), "No branch")).toBe("proj/No branch");
  });
});
