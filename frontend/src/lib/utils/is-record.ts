/** Reports whether a decoded JSON value is an object whose fields can be read. */
export function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object";
}
