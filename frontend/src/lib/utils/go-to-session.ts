export type SessionId = string;

export type SessionIdResolution =
  | { kind: "resolved"; id: SessionId }
  | { kind: "empty" | "unknown" | "ambiguous" | "capped" };

export const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export function resolveSessionId(
  input: string,
  candidates: readonly string[],
  capped: boolean,
): SessionIdResolution {
  const value = input.trim();
  if (!value) return { kind: "empty" };
  if (capped) return { kind: "capped" };

  const normalizedUuid = UUID_PATTERN.test(value) ? value.toLowerCase() : null;
  const matches = [
    ...new Set(
      candidates.filter((candidate) => {
        if (candidate === value) return true;
        if (!normalizedUuid) return false;
        const normalizedCandidate = candidate.toLowerCase();
        return (
          normalizedCandidate === normalizedUuid ||
          normalizedCandidate.endsWith(`:${normalizedUuid}`) ||
          normalizedCandidate.endsWith(`~${normalizedUuid}`)
        );
      }),
    ),
  ];

  if (matches.length === 1) return { kind: "resolved", id: matches[0]! };
  if (matches.length > 1) return { kind: "ambiguous" };
  return { kind: "unknown" };
}

export function sessionLookupPartial(input: string): string {
  const value = input.trim();
  return UUID_PATTERN.test(value) ? value.toLowerCase() : value;
}

/**
 * Whether the raw-suffix fallback applies to the input: a UUID, a T3 link, or
 * an opaque T3 thread ID. Other text stays an unknown ID rather than matching
 * a session by its tail.
 */
export function isRawLookupInput(input: string): boolean {
  const value = input.trim();
  return UUID_PATTERN.test(value) || value.includes("://") || value.startsWith("thread:");
}

/**
 * Resolves a raw-suffix lookup of at most two IDs. The server matches by raw ID
 * suffix or through T3's thread-to-session mapping, so a unique result is the
 * answer even when it doesn't end in the input.
 */
export function resolveRawLookup(ids: readonly string[]): SessionIdResolution {
  if (ids.length === 1) return { kind: "resolved", id: ids[0]! };
  return { kind: ids.length > 1 ? "ambiguous" : "unknown" };
}
