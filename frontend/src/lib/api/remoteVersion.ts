export const LIVE_SESSION_API_VERSION = 28;

export function supportsLiveSessionUpdates(apiVersion: number): boolean {
  return Number.isInteger(apiVersion) && apiVersion >= LIVE_SESSION_API_VERSION;
}

export const LOCAL_DATE_SEARCH_API_VERSION = 79;

/** True when a server of this API version filters search dates by the sent timezone. */
export function supportsLocalDateSearch(apiVersion: number): boolean {
  return Number.isInteger(apiVersion) && apiVersion >= LOCAL_DATE_SEARCH_API_VERSION;
}
