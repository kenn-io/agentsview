import { isRecord } from "../utils/is-record.js";
import { desktopSettings } from "./browserHost.js";

export const SERVER_URL_KEY = "agentsview-server-url";
/** Dispatched on window when this tab changes the selected server. */
export const SERVER_URL_CHANGE_EVENT = "agentsview:server-url-change";
const AUTH_TOKEN_KEY = "agentsview-auth-token";
export const AUTH_TOKEN_CHANGE_EVENT = "agentsview:auth-token-change";

export function getGeneratedBase(): string {
  const server = getServerUrl();
  if (server) return server;
  const baseEl = document.querySelector("base[href]");
  if (baseEl) {
    return new URL(document.baseURI).pathname.replace(/\/$/, "");
  }
  return "";
}

interface RemoteSelection {
  serverUrl: string;
  token: string;
}

// Keep the desktop choice together in memory. Mirroring it in per-port storage
// could split the URL and token when the WebView runs out of space.
let desktopSelection: RemoteSelection | null = null;
let localTokenInMemory: string | undefined;

function stored(key: string): string {
  try {
    return localStorage.getItem(key) ?? "";
  } catch {
    return "";
  }
}

export function getServerUrl(): string {
  return desktopSelection?.serverUrl ?? stored(SERVER_URL_KEY);
}

export function setServerUrl(url: string): void {
  const previous = getServerUrl();
  if (url) {
    localStorage.setItem(SERVER_URL_KEY, url);
  } else {
    localStorage.removeItem(SERVER_URL_KEY);
  }
  if (url !== previous) {
    window.dispatchEvent(new Event(SERVER_URL_CHANGE_EVENT));
  }
}

function authTokenKey(server = getServerUrl()): string {
  return server ? `${AUTH_TOKEN_KEY}::${server}` : AUTH_TOKEN_KEY;
}

export function getAuthToken(server = getServerUrl()): string {
  if (!server && localTokenInMemory !== undefined) return localTokenInMemory;
  if (desktopSelection && server) {
    return desktopSelection.serverUrl === server ? desktopSelection.token : "";
  }
  return stored(authTokenKey(server));
}

function writeToken(server: string, token: string): void {
  const key = authTokenKey(server);
  if (token) {
    localStorage.setItem(key, token);
  } else {
    localStorage.removeItem(key);
  }
}

export function setAuthToken(token: string, requireStorage = false): void {
  const server = getServerUrl();
  try {
    writeToken(server, token);
    if (!server) localTokenInMemory = undefined;
  } catch (error) {
    // A local settings response can supply a token even before auth is enabled.
    // Keep that response usable, but never reload a manual login we couldn't save.
    if (server || requireStorage) throw error;
    localTokenInMemory = token;
  }
  window.dispatchEvent(new Event(AUTH_TOKEN_CHANGE_EVENT));
}

// Remove only the legacy origin's remote pair, never its local token.
function forgetLegacySelection(): void {
  try {
    const url = localStorage.getItem(SERVER_URL_KEY);
    if (url) {
      localStorage.removeItem(SERVER_URL_KEY);
      localStorage.removeItem(authTokenKey(url));
    }
  } catch {
    // The desktop record wins even when WebView storage is unavailable.
  }
}

/** Use the local archive for this page only, ignoring even a stale origin. */
export function useLocalArchiveOnce(): void {
  desktopSelection = { serverUrl: "", token: "" };
}

/** A failed read must stop startup. Only a missing file permits migration. */
export async function restoreDesktopRemoteSelection(): Promise<void> {
  desktopSelection = null;
  const host = desktopSettings();
  if (!host) return;
  desktopSelection = await host.invoke<RemoteSelection | null>("read_remote_selection");
  if (desktopSelection) {
    forgetLegacySelection();
    return;
  }

  // If migration cannot be saved, keep using this origin's existing choice.
  try {
    const serverUrl = localStorage.getItem(SERVER_URL_KEY);
    if (!serverUrl) return;
    const token = localStorage.getItem(authTokenKey(serverUrl)) ?? "";
    const selection = { serverUrl, token };
    await host.invoke("persist_remote_selection", { selection });
    desktopSelection = selection;
    forgetLegacySelection();
  } catch (error) {
    console.warn("Could not migrate the desktop remote server:", error);
  }
}

export async function commitRemoteSelection(selection: RemoteSelection): Promise<void> {
  const host = desktopSettings();
  const previous = getServerUrl();
  if (host) {
    await host.invoke("persist_remote_selection", { selection });
    desktopSelection = selection;
    forgetLegacySelection();
    if (previous !== selection.serverUrl) window.dispatchEvent(new Event(SERVER_URL_CHANGE_EVENT));
  } else if (selection.serverUrl) {
    // Publish the URL only after its token fits, including on older desktops.
    const oldToken = getAuthToken(selection.serverUrl);
    writeToken(selection.serverUrl, selection.token);
    if (previous !== selection.serverUrl) {
      try {
        setServerUrl(selection.serverUrl);
      } catch (error) {
        writeToken(selection.serverUrl, oldToken);
        throw error;
      }
    }
  } else if (previous) {
    writeToken(previous, "");
    setServerUrl("");
  }
  window.dispatchEvent(new Event(AUTH_TOKEN_CHANGE_EVENT));
}

export async function commitAuthToken(token: string): Promise<void> {
  const serverUrl = getServerUrl();
  if (serverUrl) return commitRemoteSelection({ serverUrl, token });
  setAuthToken(token, true);
}

export async function resetAuthentication(): Promise<void> {
  if (isRemoteConnection()) return commitRemoteSelection({ serverUrl: "", token: "" });
  setAuthToken("");
}

export function isRemoteConnection(): boolean {
  return getServerUrl() !== "";
}

function isIPv4LoopbackLiteral(hostname: string): boolean {
  const parts = hostname.split(".");
  if (parts.length !== 4 || parts[0] !== "127") return false;
  return parts.every((part) => {
    if (!/^\d+$/.test(part)) return false;
    const value = Number(part);
    return value >= 0 && value <= 255;
  });
}

/**
 * Reports whether a URL hostname refers to this computer (loopback or the
 * Windows Tauri webview origin). Non-loopback hostnames such as LAN IPs or
 * reverse-proxied domains return false.
 */
export function isLoopbackHostname(hostname: string): boolean {
  const normalized = hostname.trim().toLowerCase().replace(/\.+$/, "");
  const unbracketed =
    normalized.startsWith("[") && normalized.endsWith("]") ? normalized.slice(1, -1) : normalized;
  return (
    unbracketed === "localhost" ||
    unbracketed === "tauri.localhost" ||
    isIPv4LoopbackLiteral(unbracketed) ||
    unbracketed === "::1"
  );
}

export class ApiError extends Error {
  constructor(
    public readonly status: number,
    message: string,
    public readonly code?: string,
    public readonly retryAfterMs?: number,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

export class TransportError extends Error {
  constructor(cause: TypeError) {
    super(cause.message, { cause });
    this.name = "TransportError";
  }
}

/** What tells two failures with the same message apart: the HTTP status,
 * "network" when no response arrived, else null. */
export type FailureCode = number | "network" | null;

export function failureCode(error: unknown): FailureCode {
  if (error instanceof ApiError) return error.status;
  return error instanceof TransportError ? "network" : null;
}

function transportFailure(error: unknown): never {
  if (!isAbortError(error) && error instanceof TypeError) throw new TransportError(error);
  throw error;
}

function generatedHeaders(init?: HeadersInit): Headers {
  const headers = new Headers(init);
  const token = getAuthToken();
  if (token && !headers.has("Authorization")) {
    headers.set("Authorization", `Bearer ${token}`);
  }
  return headers;
}

export function generatedErrorMessage(err: unknown): string {
  if (err instanceof ApiError) return err.message;
  if (typeof err === "string") {
    return err.trim() || "API error";
  }
  if (isRecord(err) && "error" in err) {
    if (typeof err.error === "string" && err.error) {
      return err.error;
    }
    if (isRecord(err.error) && typeof err.error.message === "string" && err.error.message) {
      return err.error.message;
    }
  }
  return err instanceof Error ? err.message : "API error";
}

function generatedErrorCode(err: unknown): string | undefined {
  if (!isRecord(err)) return undefined;
  if (typeof err.code === "string" && err.code) {
    return err.code;
  }
  if (isRecord(err.error) && typeof err.error.code === "string" && err.error.code) {
    return err.error.code;
  }
  return undefined;
}

/** Returns a string field of a decoded JSON object, or undefined. */
export function stringField(value: unknown, key: string): string | undefined {
  const field = isRecord(value) ? value[key] : undefined;
  return typeof field === "string" ? field : undefined;
}

/**
 * Parses a JSON body that the daemon wrote for a response or stream event
 * whose shape the OpenAPI contract declares. The generated types come from
 * that contract, so this is the one place the client takes the daemon's
 * word for a payload's shape instead of checking it.
 */
export function parseContractJson<T>(text: string): T {
  return JSON.parse(text) as T;
}

export type ApiRequestOptions = RequestInit & {
  baseUrl?: string;
};

function parseRetryAfterMs(header: string | null): number | undefined {
  if (!header) return undefined;
  const trimmed = header.trim();
  if (/^\d+$/.test(trimmed)) {
    const seconds = Number(trimmed);
    if (Number.isFinite(seconds)) {
      return Math.max(0, seconds * 1000);
    }
  }
  const timestamp = Date.parse(trimmed);
  if (!Number.isNaN(timestamp)) {
    return Math.max(0, timestamp - Date.now());
  }
  return undefined;
}

export async function orvalRequest<T extends Response = Response>(
  url: string,
  options: ApiRequestOptions = {},
): Promise<T> {
  const { baseUrl, ...init } = options;
  const requestUrl = `${baseUrl ?? getGeneratedBase()}${url}`;
  const requestOptions = {
    ...init,
    headers: baseUrl === undefined ? generatedHeaders(init.headers) : init.headers,
  };
  const response = await fetch(requestUrl, requestOptions).catch(transportFailure);
  if (response.ok) return response as T;

  const body = await response.text().catch(() => "");
  let error: unknown = body;
  try {
    error = JSON.parse(body);
  } catch {
    // Plain-text error body.
  }
  throw new ApiError(
    response.status,
    body.trim() ? generatedErrorMessage(error) : `API ${response.status}`,
    generatedErrorCode(error),
    parseRetryAfterMs(response.headers?.get("Retry-After") ?? null),
  );
}

/**
 * When a generated request's phases happened, on the `performance.now()`
 * clock: request sent, response headers received (the server's share), and
 * response body read. Pages use it to draw request timelines.
 */
export interface ResponseTiming {
  sentAt: number;
  headersAt: number;
  bodyAt: number;
}

// Keyed by the parsed response object itself, so callers that only see the
// data can still look up how the request that produced it went.
const responseTimings = new WeakMap<object, ResponseTiming>();

export function attachResponseTiming(data: unknown, timing: ResponseTiming): void {
  if (typeof data === "object" && data !== null) responseTimings.set(data, timing);
}

export function responseTimingOf(data: unknown): ResponseTiming | undefined {
  return typeof data === "object" && data !== null ? responseTimings.get(data) : undefined;
}

export async function orvalFetch<T>(url: string, options: ApiRequestOptions): Promise<T> {
  const sentAt = performance.now();
  const response = await orvalRequest(url, options);
  const headersAt = performance.now();
  if ([204, 205, 304].includes(response.status)) return undefined as T;

  const body = await response.text().catch(transportFailure);
  const bodyAt = performance.now();
  if (!body) return undefined as T;
  if (response.headers.get("Content-Type")?.includes("json")) {
    const data = parseContractJson<T>(body);
    attachResponseTiming(data, { sentAt, headersAt, bodyAt });
    return data;
  }
  return body as T;
}

export function isNotFoundError(err: unknown): boolean {
  return err instanceof ApiError && err.status === 404;
}

export function isAbortError(err: unknown): boolean {
  if (err instanceof DOMException && err.name === "AbortError") {
    return true;
  }
  if (err === null || typeof err !== "object") {
    return false;
  }
  const candidate = err as {
    name?: unknown;
  };
  return candidate.name === "AbortError";
}

// A network failure or 5xx answer may succeed on a later try.
export function isTransient(err: unknown): boolean {
  return (
    err instanceof TransportError ||
    (err instanceof ApiError && err.status >= 500 && err.status < 600)
  );
}
