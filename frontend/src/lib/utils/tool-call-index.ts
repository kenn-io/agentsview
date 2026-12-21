export function resolvedToolCallIndex(position: number, tc: { call_index?: number }): number {
  return tc.call_index !== undefined && tc.call_index > position ? tc.call_index : position;
}

export function findToolCallByIndex<T extends { call_index?: number }>(
  calls: T[] | undefined,
  callIndex: number,
): T | undefined {
  if (!calls || callIndex < 0) return undefined;
  const direct = calls[callIndex];
  if (direct !== undefined && resolvedToolCallIndex(callIndex, direct) === callIndex) {
    return direct;
  }
  return calls.find((item, position) => resolvedToolCallIndex(position, item) === callIndex);
}

