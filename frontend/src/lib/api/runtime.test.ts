import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { getApiV1Version } from "./generated/metadata/metadata.js";
import {
  ApiError,
  TransportError,
  isLoopbackHostname,
  isTransient,
  orvalFetch,
  getServerUrl,
  responseTimingOf,
  SERVER_URL_CHANGE_EVENT,
  setAuthToken,
  setServerUrl,
  SERVER_URL_KEY,
} from "./runtime.js";
import { requestUrl } from "../test-support/request-url.js";
import { setRemoteSelection } from "./desktopRemote.js";

describe("orvalFetch", () => {
  afterEach(() => {
    localStorage.clear();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it("notifies this tab only when the selected server changes", () => {
    const servers: string[] = [];
    const listener = () => servers.push(getServerUrl());
    window.addEventListener(SERVER_URL_CHANGE_EVENT, listener);
    try {
      setServerUrl("https://example.com/remote");
      setServerUrl("https://example.com/remote");
      setServerUrl("");
      setServerUrl("");
      expect(servers).toEqual(["https://example.com/remote", ""]);
    } finally {
      window.removeEventListener(SERVER_URL_CHANGE_EVENT, listener);
    }
  });

  it("records when a JSON response was sent, answered, and read", async () => {
    vi.useFakeTimers({ toFake: ["performance"] });
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        vi.advanceTimersByTime(40);
        const response = new Response('{"ok":true}', {
          headers: { "Content-Type": "application/json" },
        });
        const text = response.text.bind(response);
        response.text = async () => {
          vi.advanceTimersByTime(15);
          return text();
        };
        return response;
      }),
    );
    const before = performance.now();

    const data = await orvalFetch<{ ok: boolean }>("/api/v1/usage/summary", {});

    expect(responseTimingOf(data)).toEqual({
      sentAt: before,
      headersAt: before + 40,
      bodyAt: before + 55,
    });
  });

  it("sends the selected server token with generated requests", async () => {
    localStorage.setItem("agentsview-server-url", "https://example.test");
    setAuthToken("secret");
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        new Response("{}", {
          headers: { "Content-Type": "application/json" },
        }),
    );
    vi.stubGlobal("fetch", fetchMock);

    await orvalFetch("/api/v1/usage/summary", {});

    const [input, init] = fetchMock.mock.calls[0]!;
    expect(requestUrl(input)).toBe("https://example.test/api/v1/usage/summary");
    expect(new Headers(init?.headers).get("Authorization")).toBe("Bearer secret");
  });
  it("tests a candidate server with only the supplied credentials", async () => {
    localStorage.setItem("agentsview-server-url", "https://selected.example.test");
    setAuthToken("selected-token");
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        new Response('{"version":"test"}', { headers: { "Content-Type": "application/json" } }),
    );
    vi.stubGlobal("fetch", fetchMock);
    await getApiV1Version({ baseUrl: "https://candidate.example.test" });
    await getApiV1Version({
      baseUrl: "https://candidate.example.test",
      headers: { Authorization: "Bearer candidate-token" },
    });
    expect(fetchMock.mock.calls.map(([input]) => input)).toEqual([
      "https://candidate.example.test/api/v1/version",
      "https://candidate.example.test/api/v1/version",
    ]);
    expect(new Headers(fetchMock.mock.calls[0]![1]?.headers).get("Authorization")).toBeNull();
    expect(new Headers(fetchMock.mock.calls[1]![1]?.headers).get("Authorization")).toBe(
      "Bearer candidate-token",
    );
  });
});

describe("API errors", () => {
  afterEach(() => {
    localStorage.clear();
    vi.unstubAllGlobals();
  });

  it("normalizes generated API error bodies and codes", async () => {
    localStorage.setItem("agentsview-server-url", "http://localhost");
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          JSON.stringify({
            code: "unknown_project_key",
            error: "unknown project key",
          }),
          { status: 400, headers: { "Content-Type": "application/json" } },
        ),
      ),
    );

    await expect(orvalFetch("/api/v1/usage/summary", {})).rejects.toMatchObject({
      name: "ApiError",
      status: 400,
      code: "unknown_project_key",
      message: "unknown project key",
    } satisfies Partial<ApiError>);
  });

  it("parses nested error.code, error.message, and Retry-After seconds on ApiError", async () => {
    localStorage.setItem("agentsview-server-url", "http://localhost");
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(
          JSON.stringify({
            error: {
              code: "data_preparing",
              message: "Usage data is still being prepared. Retry shortly.",
            },
          }),
          {
            status: 503,
            headers: {
              "Content-Type": "application/json",
              "Retry-After": "3",
            },
          },
        ),
      ),
    );

    await expect(orvalFetch("/api/v1/sessions/s1/usage", {})).rejects.toMatchObject({
      name: "ApiError",
      status: 503,
      code: "data_preparing",
      message: "Usage data is still being prepared. Retry shortly.",
      retryAfterMs: 3000,
    } satisfies Partial<ApiError>);
  });

  it("marks a fetch failure as transient", async () => {
    const cause = new TypeError("Failed to fetch");
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(cause));
    const error = await orvalFetch("/api/v1/search", {}).catch((err: unknown) => err);
    expect(error).toBeInstanceOf(TransportError);
    expect(error).toMatchObject({ message: cause.message, cause });
    expect(isTransient(error)).toBe(true);
  });

  it("classifies an invalid server address rejected by fetch as transient", async () => {
    setServerUrl("http://[");
    const error = await orvalFetch("/api/v1/search", {}).catch((err: unknown) => err);
    expect(error).toBeInstanceOf(TransportError);
    expect(isTransient(error)).toBe(true);
  });
});

describe("desktop remote selection", () => {
  afterEach(() => {
    localStorage.clear();
    vi.unstubAllGlobals();
  });

  it("writes the selected URL and token to desktop storage", () => {
    const invoke = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("__TAURI_INTERNALS__", { invoke });

    setRemoteSelection("https://remote.example.test", "desktop-token", setServerUrl, setAuthToken);

    expect(invoke).toHaveBeenLastCalledWith("persist_remote_selection", {
      selection: {
        serverUrl: "https://remote.example.test",
        token: "desktop-token",
      },
    });
    expect(localStorage.getItem(SERVER_URL_KEY)).toBe("https://remote.example.test");
    expect(localStorage.getItem("agentsview-auth-token::https://remote.example.test")).toBe(
      "desktop-token",
    );
  });

  it("clears the desktop file when the remote server is disconnected", () => {
    localStorage.setItem("agentsview-server-url", "https://remote.example.test");
    const invoke = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("__TAURI_INTERNALS__", { invoke });

    setRemoteSelection("", "", setServerUrl, setAuthToken);

    expect(invoke).toHaveBeenLastCalledWith("persist_remote_selection", {
      selection: { serverUrl: "", token: "" },
    });
    expect(localStorage.getItem(SERVER_URL_KEY)).toBeNull();
  });

  it("keeps browser storage when no Tauri bridge exists", () => {
    setServerUrl("https://remote.example.test");
    setAuthToken("browser-token");

    expect(localStorage.getItem(SERVER_URL_KEY)).toBe("https://remote.example.test");
    expect(localStorage.getItem("agentsview-auth-token::https://remote.example.test")).toBe(
      "browser-token",
    );
  });
});

describe("isLoopbackHostname", () => {
  it.each([
    "localhost",
    "LOCALHOST",
    "localhost.",
    "tauri.localhost",
    "127.0.0.1",
    "127.0.1.1",
    "::1",
    "[::1]",
  ])("recognizes %s as loopback", (hostname) => {
    expect(isLoopbackHostname(hostname)).toBe(true);
  });

  it.each([
    "",
    "192.0.2.10",
    "198.51.100.5",
    "agentsview.example.com",
    "127.0.0.1.example.com",
    "127.0.0.256",
    "localhost.example.com",
    "[2001:db8::1]",
  ])("treats %s as non-loopback", (hostname) => {
    expect(isLoopbackHostname(hostname)).toBe(false);
  });
});
