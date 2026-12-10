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

const T3_LINK_PATTERN = /^[a-z][a-z0-9+.-]*:\/\/[^/\s]+\/threads\/[^/\s]+\/[^/\s]+\/?$/i;

/** A T3 Code thread link or a delegated `thread:` ID, which only the server can map to a session. */
export function isT3ThreadRef(input: string): boolean {
  const value = input.trim();
  return T3_LINK_PATTERN.test(value) || value.startsWith("thread:");
}

/** Whether the raw-suffix lookup can find a session that the substring lookup missed. */
export function isRawLookupRef(input: string): boolean {
  return UUID_PATTERN.test(input.trim()) || isT3ThreadRef(input);
}

/**
 * Resolves a raw-suffix lookup of at most two IDs. The server matches a T3 ref
 * through T3's thread-to-session mapping, so its IDs never share the input as
 * a suffix and the single match is the answer; other input is filtered as usual.
 */
export function resolveRawLookup(input: string, ids: readonly string[]): SessionIdResolution {
  if (!isT3ThreadRef(input)) return resolveSessionId(input, ids, ids.length >= 2);
  const unique = [...new Set(ids)];
  if (unique.length === 1) return { kind: "resolved", id: unique[0]! };
  return { kind: unique.length > 1 ? "ambiguous" : "unknown" };
}
