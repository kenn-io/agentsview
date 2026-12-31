// Keep these in sync with internal/db branch token separators.
export const BRANCH_TOKEN_SEP = "\u001f";
export const BRANCH_LIST_SEP = "\u001e";
export const NO_BRANCH_FILTER_TOKEN = "\u001dno_branch";

export function branchFilterToken(project: string, branch: string): string {
  return project + BRANCH_TOKEN_SEP + branch;
}

export function splitBranchFilterToken(token: string): {
  project: string;
  branch: string;
} {
  const i = token.indexOf(BRANCH_TOKEN_SEP);
  return i < 0
    ? { project: "", branch: token }
    : { project: token.slice(0, i), branch: token.slice(i + 1) };
}

export function branchLabel(project: string, branch: string, noBranchLabel: string): string {
  const label = branch || noBranchLabel;
  return project ? `${project}/${label}` : label;
}

export function branchTokenLabel(token: string, noBranchLabel: string): string {
  if (token === NO_BRANCH_FILTER_TOKEN) return noBranchLabel;
  const { project, branch } = splitBranchFilterToken(token);
  return branchLabel(project, branch, noBranchLabel);
}

export function branchFilterValue(value: string): string {
  const name = branchName(value);
  return name === "" ? NO_BRANCH_FILTER_TOKEN : name;
}

function branchName(value: string): string {
  if (value === NO_BRANCH_FILTER_TOKEN) return "";
  return splitBranchFilterToken(value).branch;
}

export function branchPickerValues(values: string[]): string[] {
  return [...new Set(values.map(branchFilterValue))];
}

// A separator-joined list reduced to distinct branch names. Project-qualified
// values lose their project, which is how the name-only pickers read them.
export function branchNameList(list: string): string {
  return branchPickerValues(list ? list.split(BRANCH_LIST_SEP).filter(Boolean) : []).join(
    BRANCH_LIST_SEP,
  );
}

export function reconcileBranchFilterValues(current: string[], pickerValues: string[]): string[] {
  const selected = new Set(pickerValues.map(branchFilterValue));
  const next: string[] = [];
  const seen = new Set<string>();
  const represented = new Set<string>();
  for (const value of current) {
    const name = branchFilterValue(value);
    if (!selected.has(name) || seen.has(value)) continue;
    seen.add(value);
    represented.add(name);
    next.push(value);
  }
  for (const value of pickerValues) {
    const name = branchFilterValue(value);
    if (represented.has(name) || seen.has(name)) continue;
    seen.add(name);
    represented.add(name);
    next.push(name);
  }
  return next;
}
