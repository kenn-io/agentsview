// @vitest-environment jsdom
import { reportErrorShown } from "../../utils/telemetry.js";
vi.mock("../../utils/telemetry.js", () => ({ reportErrorShown: vi.fn() }));
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { Virtualizer, type VirtualizerOptions } from "@tanstack/virtual-core";
import { controlFrames } from "../../test/frames.js";
import { realVirtualizer } from "../../test/virtualizer.js";
import { SessionsService, type DbMessage as Message } from "../../api/generated/index.js";
import { ApiError } from "../../api/runtime.js";
import { inSessionSearch } from "../../stores/inSessionSearch.svelte.js";
import { messages } from "../../stores/messages.svelte.js";
import { readProgress } from "../../stores/read-progress.svelte.js";
import { sessions } from "../../stores/sessions.svelte.js";
import { ui, type ScrollCall } from "../../stores/ui.svelte.js";
import { toolCallFingerprint } from "../../utils/tool-call-fingerprint.js";
import { setLocale } from "../../i18n/index.js";

const virtualizerMock = vi.hoisted(() => ({
  real: undefined as Virtualizer<HTMLElement, HTMLElement> | undefined,
  options: { count: 0, getItemKey: (_index: number): string | number | bigint => "row-0" },
  scrollOffset: 0,
  notify: () => {},
  scrollRect: { height: 200 },
  getVirtualItems: vi.fn<
    () => Array<{
      index: number;
      key: string;
      start: number;
      end: number;
    }>
  >(() => []),
  getTotalSize: vi.fn(() => 120),
  measureElement: vi.fn(),
  scrollToIndex: vi.fn(),
  cancelScroll: vi.fn(),
  scrollToOffset: vi.fn(),
  getOffsetForIndex: vi.fn(),
}));

vi.mock("../../virtual/createVirtualizer.svelte.js", async (importOriginal) => {
  const original =
    await importOriginal<typeof import("../../virtual/createVirtualizer.svelte.js")>();
  const { createSubscriber } = await import("svelte/reactivity");
  return {
    ...original,
    createVirtualizer: (optsFn: Parameters<typeof original.createVirtualizer>[0]) => {
      if (virtualizerMock.real) {
        const instance = virtualizerMock.real;
        const {
          getScrollElement,
          observeElementRect,
          observeElementOffset,
          scrollToFn,
          measureElement,
        } = instance.options;
        return original.createVirtualizer(() => ({
          ...optsFn(),
          getScrollElement,
          observeElementRect,
          observeElementOffset,
          scrollToFn,
          measureElement,
        }));
      }
      const subscribe = createSubscriber((update) => {
        virtualizerMock.notify = update;
      });
      return {
        get instance() {
          subscribe();
          virtualizerMock.options.count = optsFn().count;
          return new Proxy(virtualizerMock, {
            get(target, property) {
              if (property === "getVirtualItems")
                return () =>
                  target
                    .getVirtualItems()
                    .map((row) => ({ ...row, key: optsFn().getItemKey?.(row.index) ?? row.key }));
              return Reflect.get(target, property);
            },
          });
        },
      };
    },
  };
});

vi.mock("@tanstack/virtual-core", async (importOriginal) => {
  const original = await importOriginal<typeof import("@tanstack/virtual-core")>();
  return {
    ...original,
    Virtualizer: class extends original.Virtualizer<HTMLElement, HTMLElement> {
      constructor(options: VirtualizerOptions<HTMLElement, HTMLElement>) {
        super(options);
        if (virtualizerMock.real) {
          // Let the component own the same real instance whose scroll element the test observes.
          virtualizerMock.real.setOptions(options);
          return virtualizerMock.real;
        }
      }
    },
  };
});

// @ts-ignore
import MessageList from "./MessageList.svelte";

function makeMessage(ordinal: number): Message {
  return {
    id: ordinal + 1,
    session_id: "s1",
    ordinal,
    role: ordinal % 2 === 0 ? "user" : "assistant",
    content: `msg ${ordinal}`,
    timestamp: new Date(ordinal * 1000).toISOString(),
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    content_length: 6,
    model: "",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    has_context_tokens: false,
    has_output_tokens: false,
    is_system: false,
  };
}

function deferred<T>() {
  let resolve!: (value: T | PromiseLike<T>) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function setVirtualRows(count: number) {
  virtualizerMock.getVirtualItems.mockReturnValue(
    Array.from({ length: count }, (_, index) => ({
      index,
      key: `row-${index}`,
      start: index * 100,
      end: index * 100 + 100,
    })),
  );
}

function realJumpScroll() {
  const fixture = realVirtualizer(Virtualizer, {
    count: messages.messages.length,
    onChange: () => virtualizerMock.notify(),
  });
  virtualizerMock.real = fixture.instance;
  return fixture;
}

async function flushScrollUpdates() {
  await tick();
  if (vi.isFakeTimers()) await vi.advanceTimersByTimeAsync(0);
  else await new Promise((resolve) => setTimeout(resolve, 0));
  await tick();
}

describe("MessageList follow cancellation", () => {
  let component: ReturnType<typeof mount> | undefined;
  let rafSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.clearAllMocks();
    virtualizerMock.getOffsetForIndex.mockReset();
    virtualizerMock.scrollOffset = 0;
    virtualizerMock.scrollToIndex.mockReset();
    virtualizerMock.scrollRect.height = 200;
    inSessionSearch.close();
    inSessionSearch.clearQuery();
    messages.clear();
    sessions.activeSessionNotFound = false;
    sessions.activeSessionId = "s1";
    messages.sessionId = "s1";
    messages.messages = [makeMessage(10)];
    messages.messageCount = 11;
    messages.activeSessionToken = "current";
    messages.hasOlder = true;
    ui.followLatest = true;
    ui.followLatestRequest = 1;
    ui.sortNewestFirst = false;
    ui.showAllBlocks();
    ui.setTranscriptMode("normal");
    ui.selectedOrdinal = null;
    ui.pendingScrollOrdinal = null;
    ui.pendingScrollSession = null;
    readProgress.reset();
    setVirtualRows(1);
    rafSpy = vi
      .spyOn(window, "requestAnimationFrame")
      .mockImplementation((cb: FrameRequestCallback) => {
        window.setTimeout(() => cb(performance.now()), 0);
        return 1;
      });
  });

  afterEach(async () => {
    setLocale("en");
    if (component) {
      await unmount(component);
      component = undefined;
    }
    virtualizerMock.real?._didMount()();
    virtualizerMock.real = undefined;
    vi.useRealTimers();
    rafSpy.mockRestore();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    inSessionSearch.close();
    inSessionSearch.clearQuery();
    messages.clear();
    sessions.activeSessionId = null;
    ui.followLatest = false;
    ui.linkedMessage = null;
    readProgress.reset();
    document.body.innerHTML = "";
  });

  it("loads older messages on scroll intent at the edge", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    component = mount(MessageList, { target: document.body });
    await tick();
    const list = document.querySelector<HTMLElement>(".message-list-scroll")!;

    list.dispatchEvent(new KeyboardEvent("keydown", { key: " ", shiftKey: true, bubbles: true }));
    list.dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    expect(loadOlder).toHaveBeenCalledTimes(2);
  });

  it("cancels follow latest without loading older messages on pointerdown", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    component = mount(MessageList, { target: document.body });
    await tick();
    document
      .querySelector<HTMLElement>(".message-list-scroll")!
      .dispatchEvent(new Event("pointerdown", { bubbles: true }));
    expect(ui.followLatest).toBe(false);
    expect(loadOlder).not.toHaveBeenCalled();
  });

  it("does not load older messages when Space is pressed on a transcript button", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    component = mount(MessageList, { target: document.body });
    await tick();
    const list = document.querySelector<HTMLElement>(".message-list-scroll")!;
    const button = document.createElement("button");
    list.appendChild(button);
    button.dispatchEvent(new KeyboardEvent("keydown", { key: " ", bubbles: true }));
    expect(loadOlder).not.toHaveBeenCalled();
  });

  it("cancels follow latest when PageUp is pressed on a transcript button", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    component = mount(MessageList, { target: document.body });
    await tick();
    const list = document.querySelector<HTMLElement>(".message-list-scroll")!;
    const button = document.createElement("button");
    list.appendChild(button);
    button.dispatchEvent(new KeyboardEvent("keydown", { key: "PageUp", bubbles: true }));
    expect(loadOlder).toHaveBeenCalledOnce();
    expect(ui.followLatest).toBe(false);
  });

  it("loads older messages when the scrollbar is pressed at the top", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    component = mount(MessageList, { target: document.body });
    await tick();
    document
      .querySelector<HTMLElement>('[data-kit-scrollbar="y"]')!
      .dispatchEvent(new MouseEvent("pointerdown", { button: 0, bubbles: true }));
    expect(loadOlder).toHaveBeenCalledOnce();
  });

  it("loads older messages when filters leave no rows", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    ui.setBlockVisible("user", false);
    setVirtualRows(0);
    component = mount(MessageList, { target: document.body });
    await tick();
    document
      .querySelector<HTMLElement>(".message-list-scroll")!
      .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    expect(loadOlder).toHaveBeenCalledOnce();
  });

  it("asks for a failed older page again only once the reader scrolls", async () => {
    const loadOlder = vi.spyOn(messages, "loadOlder").mockResolvedValue();
    messages.loadError = "request timed out";
    component = mount(MessageList, { target: document.body });
    await tick();
    const list = document.querySelector<HTMLElement>(".message-list-scroll")!;

    list.dispatchEvent(new Event("scroll"));
    await flushScrollUpdates();
    expect(loadOlder).not.toHaveBeenCalled();

    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 40, key: "row-40", start: 4000, end: 4100 },
    ]);
    list.dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    expect(loadOlder).not.toHaveBeenCalled();
    setVirtualRows(1);
    list.dispatchEvent(new Event("scroll"));
    await flushScrollUpdates();
    expect(loadOlder).toHaveBeenCalledOnce();
    list.dispatchEvent(new Event("scroll"));
    await flushScrollUpdates();
    expect(loadOlder).toHaveBeenCalledOnce();
  });

  // Opens a long transcript whose second older read fails. The first waits for release().
  async function openFailingHistory(matchHeight = 40, matchContent = "msg 3998", pageSize = 3) {
    ui.followLatest = false;
    vi.spyOn(SessionsService, "getApiV1SessionsById").mockResolvedValue({
      id: "s1",
      message_count: 4000,
    } as Awaited<ReturnType<typeof SessionsService.getApiV1SessionsById>>);
    const older = deferred<void>();
    let olderPages = 0;
    vi.spyOn(SessionsService, "getApiV1SessionsByIdMessages").mockImplementation(((
      _path: unknown,
      params: { from?: number },
    ) => {
      const newest = params.from ?? 3999;
      const rows = Array.from({ length: pageSize }, (_, index) => newest - index).map((ordinal) =>
        ordinal === 3998
          ? { ...makeMessage(ordinal), content: matchContent }
          : makeMessage(ordinal),
      );
      const page = { messages: rows, count: rows.length };
      if (params.from === undefined) return Promise.resolve(page);
      const read = olderPages++;
      if (read === 1) return Promise.reject(new Error("request timed out"));
      return read === 0 ? older.promise.then(() => page) : Promise.resolve(page);
    }) as unknown as typeof SessionsService.getApiV1SessionsByIdMessages);
    messages.clear();
    const { element, instance, measureRow } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await messages.loadSession("s1");
    await flushScrollUpdates();
    // The fixture owns geometry; give find the viewport and row positions to aim by.
    const list = document.querySelector<HTMLElement>(".message-list-scroll")!;
    Object.defineProperty(list, "scrollTop", { get: () => element.scrollTop });
    Object.defineProperty(list, "clientHeight", { value: 100 });
    Object.defineProperty(list, "clientWidth", { value: 100 });
    Object.defineProperty(list, "scrollHeight", { get: () => element.scrollHeight });
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      const row = this.closest<HTMLElement>(".virtual-row");
      const start = Number(row?.style.transform.match(/translateY\((\d+)px\)/)?.[1]);
      const top = row ? start - element.scrollTop : 0;
      const height = row?.textContent?.includes("msg 3998") ? matchHeight : 40;
      return new DOMRect(0, top, 100, row ? height : 100);
    });
    // Where a message sits below the top of the viewport, or above it when negative.
    const position = (ordinal: number) => {
      const row = [...document.querySelectorAll<HTMLElement>(".virtual-row")].find((node) =>
        node.textContent?.includes(`msg ${ordinal}`),
      );
      return Number(row?.style.transform.match(/translateY\((\d+)px\)/)?.[1]) - element.scrollTop;
    };
    const onScreen = (ordinal: number) => position(ordinal) >= 0 && position(ordinal) < 100;
    const release = () => older.resolve();
    return { element, instance, measureRow, list, position, onScreen, release };
  }

  async function find(query: string) {
    inSessionSearch.query = query;
    inSessionSearch.open();
    await vi.waitFor(() => expect(inSessionSearch.isActive).toBe(true));
  }

  const settle = () => new Promise((resolve) => setTimeout(resolve, 100));

  it("keeps the reader's place as find fails and they scroll for more", async () => {
    const { element, list, position, onScreen, release } = await openFailingHistory();
    await find("msg 3998");
    await settle();
    element.scrollTop = 100;
    await flushScrollUpdates();
    expect(position(3998)).toBe(0);
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    // The match was on screen, so find shows it again.
    expect(onScreen(3998)).toBe(true);

    element.scrollTop = 0;
    await flushScrollUpdates();
    expect(position(3995)).toBe(0);
    list.dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    await vi.waitFor(() => expect(messages.messages[0]!.ordinal).toBe(3993));
    await settle();
    expect(position(3995)).toBe(0);
  });

  it("keeps the find match on screen when older rows settle at other heights", async () => {
    const { element, instance, measureRow, position, onScreen, release } =
      await openFailingHistory();
    await find("msg 3998");
    await settle();
    // The message above the match is the top one on screen.
    element.scrollTop = 50;
    await flushScrollUpdates();
    expect(position(3998)).toBe(50);
    // As in a long transcript, heights change after the single place-keeping scroll.
    instance.shouldAdjustScrollPositionOnItemSizeChange = () => false;
    const prepend = messages.beforePrepend!;
    messages.beforePrepend = () => {
      prepend();
      void tick().then(() => measureRow(0, 300));
    };
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    expect(onScreen(3998)).toBe(true);
  });

  it("keeps the reader's place when they have scrolled past the match in a tall message", async () => {
    // jsdom has no text geometry: the matched word is the message's first line.
    Object.defineProperty(Range.prototype, "getBoundingClientRect", {
      configurable: true,
      value(this: Range) {
        const block = this.startContainer.parentElement!;
        return new DOMRect(0, block.getBoundingClientRect().top, 100, 10);
      },
    });
    onTestFinished(() => {
      delete (Range.prototype as Partial<Range>).getBoundingClientRect;
    });
    const { element, measureRow, position, release } = await openFailingHistory(1000);
    measureRow(1, 1000);
    await find("msg 3998");
    await settle();
    element.scrollTop = 300;
    await flushScrollUpdates();
    expect(position(3998)).toBe(-200);
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    expect(position(3998)).toBe(-200);
  });

  it("keeps the reader's place when they have scrolled a code block away from the match", async () => {
    // jsdom has no text geometry: put the matched word left of the code block's visible part.
    Object.defineProperty(Range.prototype, "getBoundingClientRect", {
      configurable: true,
      value(this: Range) {
        const block = this.startContainer.parentElement!;
        return new DOMRect(10, block.getBoundingClientRect().top, 10, 10);
      },
    });
    onTestFinished(() => {
      delete (Range.prototype as Partial<Range>).getBoundingClientRect;
    });
    const { element, position, release } = await openFailingHistory(40, "```\nmsg 3998\n```");
    await find("msg 3998");
    await settle();
    element.scrollTop = 50;
    await flushScrollUpdates();
    const code = document.querySelector<HTMLElement>("pre[data-search-current]")!;
    code.style.overflowX = "auto";
    Object.defineProperties(code, {
      clientWidth: { value: 60 },
      clientHeight: { value: 40 },
      scrollWidth: { value: 500 },
      scrollLeft: { value: 200, writable: true },
      getBoundingClientRect: {
        value: () => {
          const row = code.closest<HTMLElement>(".virtual-row")!;
          const start = Number(row.style.transform.match(/translateY\((\d+)px\)/)?.[1]);
          return new DOMRect(30, start - element.scrollTop, 60, 40);
        },
      },
    });
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    expect(code.scrollLeft).toBe(200);
    expect(position(3998)).toBe(50);
  });

  // The message at the top of the viewport and where its row starts.
  function topMessage(element: HTMLElement) {
    return [...document.querySelectorAll<HTMLElement>(".virtual-row")]
      .map((row) => ({
        text: row.textContent?.match(/msg \d+/)?.[0],
        offset: Number(row.style.transform.match(/translateY\((\d+)px\)/)?.[1]) - element.scrollTop,
      }))
      .sort((a, b) => a.offset - b.offset)
      .find((row) => row.offset + 100 > 0)!;
  }

  // Hundreds of older rows land at once, far more than the rows on the page.
  it("keeps the find match on screen when a long stretch of older messages lands", async () => {
    const { element, onScreen, release } = await openFailingHistory(40, "msg 3998", 500);
    await find("msg 3998");
    await settle();
    expect(onScreen(3998)).toBe(true);
    // The list moves a row while it settles, so it draws a different set of rows.
    const prepend = messages.beforePrepend!;
    messages.beforePrepend = () => {
      prepend();
      void tick().then(() => (element.scrollTop += 100));
    };
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    expect(onScreen(3998)).toBe(true);
  });

  it("shows the find match when older messages land as find scrolls to it", async () => {
    const { element, position, release } = await openFailingHistory(1000, "msg 3998", 500);
    await find("msg 3998");
    await settle();
    const found = position(3998);
    element.scrollTop -= 4000;
    await settle();
    // Hold find's next frame so the older messages land before it gets to the match.
    const frames: FrameRequestCallback[] = [];
    const runFrame = rafSpy.getMockImplementation()!;
    rafSpy.mockImplementation((frame: FrameRequestCallback) => frames.push(frame));
    inSessionSearch.next();
    await tick();
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    rafSpy.mockImplementation(runFrame);
    frames.forEach((frame) => runFrame(frame));
    await settle();
    expect(position(3998)).toBe(found);
  });

  it("keeps a reader far from the match in place when a long stretch of older messages lands", async () => {
    const { element, instance, measureRow, release } = await openFailingHistory(
      40,
      "msg 3998",
      500,
    );
    await find("msg 3998");
    await settle();
    element.scrollTop -= 4000;
    await settle();
    // A browser has measured the rows on screen by now.
    for (const row of instance.getVirtualItems()) measureRow(row.index, 100);
    await settle();
    element.scrollTop += 1;
    await settle();
    const before = topMessage(element);
    // A height above the reader changes after the first place-keeping scroll.
    instance.shouldAdjustScrollPositionOnItemSizeChange = () => false;
    const prepend = messages.beforePrepend!;
    messages.beforePrepend = () => {
      prepend();
      void tick().then(() => measureRow(0, 300));
    };
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    expect(topMessage(element)).toEqual(before);
  });

  // Records every position the list is scrolled to.
  function scrollPositions(element: HTMLElement) {
    const tops: number[] = [];
    element.addEventListener("scroll", () => tops.push(element.scrollTop));
    return tops;
  }

  it("stays on a jump's target once older rows have loaded for it", async () => {
    const { element, position, release } = await openFailingHistory(40, "msg 3998", 500);
    const tops = scrollPositions(element);
    component!.scrollToOrdinal(3200);
    release();
    await vi.waitFor(() => expect(messages.messages[0]!.ordinal).toBeLessThan(3200));
    await settle();
    expect(position(3200)).toBe(0);
    // The target is near 24,000 and the reader's old place near 60,000.
    const moved = tops.findIndex((top) => top < 30_000);
    expect(tops.slice(moved).filter((top) => top > 30_000)).toEqual([]);
  });

  it("leaves a failed older page alone when the only scrolling was during the load", async () => {
    const { element, list, release } = await openFailingHistory(40, "msg 3998", 500);
    release();
    await messages.loadOlder();
    await settle();
    // The second read fails; the reader turns the wheel while it is still running.
    const failing = messages.loadOlder();
    list.dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    await failing;
    expect(messages.loadError).not.toBeNull();
    const held = messages.messages.length;

    element.scrollTop = 0;
    await settle();
    list.dispatchEvent(new Event("scroll"));
    await settle();
    expect(messages.messages).toHaveLength(held);
  });

  it("returns to the find match when the view mode or block filters change", async () => {
    const { element, onScreen, release } = await openFailingHistory();
    await find("msg 3998");
    release();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).not.toBeNull());
    await settle();
    expect(onScreen(3998)).toBe(true);

    element.scrollTop = 0;
    ui.setTranscriptMode("focused");
    await vi.waitFor(() => expect(onScreen(3998)).toBe(true));
    await settle();

    element.scrollTop = 0;
    ui.setBlockVisible("assistant", false);
    await vi.waitFor(() => expect(onScreen(3998)).toBe(true));
  });

  it("keeps the visible row in place after an older page lands", async () => {
    ui.followLatest = false;
    virtualizerMock.scrollOffset = 25;
    virtualizerMock.getOffsetForIndex.mockReturnValue([100, "start"]);
    vi.spyOn(messages, "loadOlder").mockImplementation(async () => {
      messages.beforePrepend?.();
      messages.messages = [makeMessage(9), makeMessage(10)];
    });
    component = mount(MessageList, { target: document.body });
    await tick();
    virtualizerMock.scrollToOffset.mockClear();
    document
      .querySelector<HTMLElement>(".message-list-scroll")!
      .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    await flushScrollUpdates();
    expect(virtualizerMock.getOffsetForIndex).toHaveBeenCalledWith(1, "start");
    expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(125);
  });

  it("keeps a tool group in place when an older page extends it", async () => {
    ui.followLatest = false;
    const tool = (ordinal: number) => ({
      ...makeMessage(ordinal),
      role: "assistant",
      content: "",
      has_tool_use: true,
      tool_calls: [{ call_index: 0, category: "", tool_name: "Read" }],
    });
    messages.messages = [tool(10)];
    virtualizerMock.getOffsetForIndex.mockReturnValue([0, "start"]);
    vi.spyOn(messages, "loadOlder").mockImplementation(async () => {
      messages.beforePrepend?.();
      messages.messages = [tool(9), tool(10)];
    });
    component = mount(MessageList, { target: document.body });
    await tick();
    virtualizerMock.scrollToOffset.mockClear();
    document
      .querySelector<HTMLElement>(".message-list-scroll")!
      .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    await flushScrollUpdates();
    expect(virtualizerMock.getOffsetForIndex).toHaveBeenCalledWith(0, "start");
    expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(0);
  });

  it("keeps the first visible call in place when older calls extend its group", async () => {
    ui.followLatest = false;
    const tool = (ordinal: number) => ({
      ...makeMessage(ordinal),
      role: "assistant",
      content: "",
      has_tool_use: true,
      tool_calls: [{ call_index: 0, category: "", tool_name: "Read" }],
    });
    messages.messages = [tool(10), tool(11)];
    virtualizerMock.scrollOffset = 40;
    virtualizerMock.getOffsetForIndex.mockReturnValue([0, "start"]);
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (
      this: HTMLElement,
    ) {
      let top = 0;
      let bottom = 200;
      if (this.matches(".virtual-row")) top = -40;
      if (this.dataset.messageOrdinal !== undefined) {
        top =
          -40 +
          (Number(this.dataset.messageOrdinal) - (messages.messages.length === 2 ? 10 : 9)) * 40;
        bottom = top + 40;
      }
      return {
        top,
        bottom,
        left: 0,
        right: 100,
        width: 100,
        height: bottom - top,
        x: 0,
        y: top,
        toJSON: () => ({}),
      };
    });
    vi.spyOn(messages, "loadOlder").mockImplementation(async () => {
      messages.beforePrepend?.();
      messages.messages = [tool(9), tool(10), tool(11)];
    });
    component = mount(MessageList, { target: document.body });
    await tick();
    virtualizerMock.scrollToOffset.mockClear();
    document
      .querySelector<HTMLElement>(".message-list-scroll")!
      .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    await flushScrollUpdates();
    expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(80);
  });

  it("does not restore the previous session's position after loading older messages", async () => {
    ui.followLatest = false;
    const pending = deferred<void>();
    const loadOlder = vi.spyOn(messages, "loadOlder").mockImplementation(() => {
      messages.beforePrepend?.();
      messages.messages = [makeMessage(9), makeMessage(10)];
      return pending.promise;
    });
    virtualizerMock.getOffsetForIndex.mockReturnValue([100, "start"]);
    component = mount(MessageList, { target: document.body });
    await tick();
    const list = document.querySelector<HTMLElement>(".message-list-scroll")!;
    list.dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    expect(loadOlder).toHaveBeenCalledOnce();

    messages.sessionId = "s2";
    sessions.activeSessionId = "s2";
    messages.messages = [{ ...makeMessage(10), session_id: "s2" }];
    await tick();
    virtualizerMock.scrollToOffset.mockClear();
    pending.resolve();
    await flushScrollUpdates();
    expect(virtualizerMock.scrollToOffset).not.toHaveBeenCalled();
  });

  it("restores the reader position when the page lands after scrolling", async () => {
    const pending = deferred<void>();
    vi.spyOn(messages, "loadOlder").mockReturnValue(pending.promise);
    virtualizerMock.getOffsetForIndex.mockReturnValue([100, "start"]);
    component = mount(MessageList, { target: document.body });
    await tick();
    document
      .querySelector<HTMLElement>(".message-list-scroll")!
      .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
    virtualizerMock.scrollOffset = 50;
    messages.beforePrepend?.();
    messages.messages = [makeMessage(9), makeMessage(10)];
    virtualizerMock.scrollToOffset.mockClear();
    pending.resolve();
    await flushScrollUpdates();
    expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(150);
  });

  it("draws only rows that exist when the view moves before older rows are counted", async () => {
    ui.followLatest = false;
    const rows = (from: number, to: number) =>
      Array.from({ length: to - from }, (_, index) => makeMessage(from + index));
    messages.messages = rows(100, 150);
    const { instance, element } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();

    // As the store does: hold the reader's rows, then add the older ones above them.
    messages.beforePrepend!();
    messages.messages = rows(0, 150);
    element.scrollTop = 2000;

    expect(instance.getVirtualItems()).not.toContain(undefined);
    await flushScrollUpdates();
  });

  it("restores the visible message after retrying an older page", async () => {
    ui.followLatest = false;
    messages.loadError = "Failed to load older messages";
    vi.spyOn(messages, "retryLoad").mockImplementation(async () => {
      messages.loadError = null;
      messages.beforePrepend?.();
      messages.messages = [makeMessage(9), makeMessage(10)];
    });
    virtualizerMock.getOffsetForIndex.mockReturnValue([100, "start"]);
    component = mount(MessageList, { target: document.body });
    await tick();
    virtualizerMock.scrollToOffset.mockClear();
    const retry = [...document.querySelectorAll("button")].find((button) =>
      button.textContent?.includes("Retry"),
    )!;
    retry.click();
    await flushScrollUpdates();
    expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(100);
  });

  it("keeps row positions matched to message heights when sort order changes", async () => {
    ui.followLatest = false;
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2), makeMessage(3)];
    const { instance } = realJumpScroll();
    instance.setOptions({
      ...instance.options,
      measureElement: (row) => (row.querySelector(".is-user") ? 320 : 80),
    });
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();

    instance.measure();
    await flushScrollUpdates();
    expect(
      [...document.querySelectorAll<HTMLElement>(".virtual-row")].map((row) => row.style.transform),
    ).toEqual(["translateY(0px)", "translateY(320px)", "translateY(400px)", "translateY(720px)"]);

    ui.sortNewestFirst = true;
    await flushScrollUpdates();

    const rows = [...document.querySelectorAll<HTMLElement>(".virtual-row")];
    expect(rows.map((row) => row.querySelector(".role-label")?.textContent)).toEqual([
      "Assistant",
      "User",
      "Assistant",
      "User",
    ]);
    expect(rows.map((row) => row.style.transform)).toEqual([
      "translateY(0px)",
      "translateY(80px)",
      "translateY(400px)",
      "translateY(480px)",
    ]);

    ui.sortNewestFirst = false;
    await flushScrollUpdates();

    expect(
      [...document.querySelectorAll<HTMLElement>(".virtual-row")].map((row) => row.style.transform),
    ).toEqual(["translateY(0px)", "translateY(320px)", "translateY(400px)", "translateY(720px)"]);
  });

  it("opens a collapsed empty row when a jump targets a message inside it", async () => {
    ui.followLatest = false;
    const empty = (ordinal: number) => ({
      ...makeMessage(ordinal),
      content: "",
      content_length: 0,
    });
    messages.messages = [makeMessage(10), empty(11), empty(12), makeMessage(13)];
    setVirtualRows(3);
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    const row = document.querySelector<HTMLDetailsElement>("details.empty-run")!;
    expect(row.open).toBe(false);
    expect(row.querySelectorAll(".role-label")).toHaveLength(0);

    component.scrollToOrdinal(12);
    await flushScrollUpdates();

    expect(row.open).toBe(true);
    expect([...row.querySelectorAll(".role-label")].map((el) => el.textContent)).toEqual([
      "Assistant",
      "User",
    ]);
  });

  it("selects the clicked card inside an open empty row", async () => {
    ui.followLatest = false;
    const empty = (ordinal: number, role: string) => ({
      ...makeMessage(ordinal),
      role,
      content: "",
      content_length: 0,
    });
    messages.messages = [makeMessage(10), empty(11, "assistant"), empty(12, "user")];
    setVirtualRows(2);
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    component.scrollToOrdinal(11);
    await flushScrollUpdates();

    const userCard = document.querySelector<HTMLElement>('[data-message-ordinal="12"]')!;
    userCard.querySelector<HTMLElement>(".role-label")!.click();
    expect(ui.selectedOrdinal).toBe(12);
  });

  it.each(["empty-group", "tool-group"])("lands a jump on a member of a %s", async (kind) => {
    ui.followLatest = false;
    const member = (ordinal: number) => ({
      ...makeMessage(ordinal),
      content: "",
      content_length: 0,
      ...(kind === "tool-group"
        ? {
            role: "assistant",
            has_tool_use: true,
            tool_calls: [{ call_index: 0, category: "", tool_name: "Read" }],
          }
        : {}),
    });
    messages.messages = [makeMessage(10), member(11), member(12)];
    setVirtualRows(2);
    virtualizerMock.getOffsetForIndex.mockReturnValue([100, "start"]);
    vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (
      this: Element,
    ) {
      const top = this.matches('[data-message-ordinal="12"]')
        ? 260
        : this.matches(".virtual-row")
          ? 40
          : 0;
      return DOMRect.fromRect({ x: 0, y: top, width: 400, height: 100 });
    });
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    component.scrollToOrdinal(12);
    await vi.waitFor(() => expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(320));
  });

  describe("long tool groups", () => {
    const toolMember = (ordinal: number) => ({
      ...makeMessage(ordinal),
      role: "assistant",
      content: "",
      content_length: 0,
      has_tool_use: true,
      tool_calls: [{ call_index: 0, category: "", tool_name: "Read" }],
    });
    const shown = () =>
      [...document.querySelectorAll<HTMLElement>(".tool-group [data-message-ordinal]")].map((el) =>
        Number(el.dataset.messageOrdinal),
      );
    const footerButtons = () =>
      [...document.querySelectorAll<HTMLButtonElement>(".group-more button")].map((button) =>
        button.textContent!.trim(),
      );
    const clickFooter = (label: string) =>
      [...document.querySelectorAll<HTMLButtonElement>(".group-more button")]
        .find((button) => button.textContent!.trim() === label)!
        .click();

    beforeEach(() => {
      ui.followLatest = false;
      // One user message, then a run of twelve single-call tool messages.
      messages.messages = [
        makeMessage(10),
        ...Array.from({ length: 12 }, (_, i) => toolMember(11 + i)),
      ];
      setVirtualRows(2);
    });

    it("keeps the reader in place when only the footer is visible and older calls extend the group", async () => {
      messages.messages = Array.from({ length: 12 }, (_, index) => toolMember(11 + index));
      setVirtualRows(1);
      virtualizerMock.getVirtualItems.mockReturnValue([
        { index: 0, key: "row-0", start: 0, end: 520 },
      ]);
      virtualizerMock.scrollOffset = 400;
      virtualizerMock.getOffsetForIndex.mockReturnValue([0, "start"]);
      messages.hasOlder = true;
      vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (
        this: Element,
      ) {
        if (this.matches(".message-list-scroll")) return DOMRect.fromRect({ y: 0, height: 200 });
        if (this.matches(".virtual-row")) return DOMRect.fromRect({ y: -400 });
        if (this.matches("[data-message-ordinal]")) {
          const ordinal = Number((this as HTMLElement).dataset.messageOrdinal);
          return DOMRect.fromRect({
            y: -400 + (ordinal - messages.messages[0]!.ordinal) * 40,
            height: 40,
          });
        }
        if (this.matches(".group-more")) return DOMRect.fromRect({ y: 150 });
        return DOMRect.fromRect();
      });
      vi.spyOn(messages, "loadOlder").mockImplementation(async () => {
        messages.beforePrepend?.();
        messages.messages = Array.from({ length: 14 }, (_, index) => toolMember(9 + index));
      });
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      virtualizerMock.scrollToOffset.mockClear();
      document
        .querySelector<HTMLElement>(".message-list-scroll")!
        .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
      await flushScrollUpdates();
      expect(virtualizerMock.scrollToOffset).toHaveBeenCalledWith(480);
    });

    it("keeps the initially visible calls shown when older calls extend the group", async () => {
      messages.messages = [toolMember(20), makeMessage(21)];
      vi.spyOn(messages, "loadOlder").mockImplementation(async () => {
        messages.beforePrepend?.();
        messages.messages = [
          ...Array.from({ length: 10 }, (_, index) => toolMember(10 + index)),
          ...messages.messages,
        ];
      });
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      expect(shown()).toContain(20);
      document
        .querySelector<HTMLElement>(".message-list-scroll")!
        .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
      await flushScrollUpdates();
      expect(shown()).toContain(20);
    });

    it("keeps an expanded tool block mounted while a page is prepended", async () => {
      messages.messages = [toolMember(10), makeMessage(11)];
      const { instance } = realJumpScroll();
      vi.spyOn(messages, "loadOlder").mockImplementation(async () => {
        messages.beforePrepend?.();
        messages.messages = [
          ...Array.from({ length: 20 }, (_, index) => makeMessage(index - 20)),
          ...messages.messages,
        ];
      });
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      instance.measure();
      await flushScrollUpdates();
      const header = document.querySelector<HTMLElement>(".tool-group .tool-header")!;
      header.click();
      await flushScrollUpdates();
      const block = header.closest(".tool-block")!;
      expect(header.getAttribute("aria-expanded")).toBe("true");
      document
        .querySelector<HTMLElement>(".message-list-scroll")!
        .dispatchEvent(new WheelEvent("wheel", { bubbles: true }));
      await flushScrollUpdates();
      expect(document.querySelector(".tool-group .tool-block")).toBe(block);
      expect(instance.scrollOffset).toBeGreaterThan(0);
      expect(document.querySelector(".tool-group .tool-header")).toBe(header);
      expect(header.getAttribute("aria-expanded")).toBe("true");
    });

    it.each([false, true])(
      "keeps an expanded call mounted when older calls join its group (following: %s)",
      async (following) => {
        ui.followLatest = following;
        messages.messages = [toolMember(20), makeMessage(21)];
        component = mount(MessageList, { target: document.body });
        await flushScrollUpdates();
        const header = document.querySelector<HTMLElement>(
          '[data-message-ordinal="20"] .tool-header',
        )!;
        header.click();
        await flushScrollUpdates();
        for (const start of [15, 10]) {
          messages.beforePrepend?.();
          messages.messages = [
            ...Array.from({ length: 5 }, (_, index) => toolMember(start + index)),
            ...messages.messages,
          ];
          await flushScrollUpdates();
          expect(document.querySelector('[data-message-ordinal="20"] .tool-header')).toBe(header);
          expect(header.getAttribute("aria-expanded")).toBe("true");
        }
        clickFooter("show fewer");
        await flushScrollUpdates();
        expect(shown()).toEqual([10, 11, 12, 13, 14, 15, 16, 17]);
        ui.sortNewestFirst = true;
        await flushScrollUpdates();
        expect(shown()).toEqual([20, 19, 18, 17, 16, 15, 14, 13]);
        ui.sortNewestFirst = false;
        await flushScrollUpdates();
        clickFooter("show 3 more calls");
        await flushScrollUpdates();
        expect(shown()).toHaveLength(11);
      },
    );

    it("keeps an opened group open after the virtual row unmounts", async () => {
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      expect(shown()).toHaveLength(8);
      clickFooter("show all 12 calls");
      await flushScrollUpdates();
      expect(shown()).toHaveLength(12);

      setVirtualRows(1);
      virtualizerMock.notify();
      await flushScrollUpdates();
      expect(document.querySelector(".tool-group")).toBeNull();
      setVirtualRows(2);
      virtualizerMock.notify();
      await flushScrollUpdates();
      expect(shown()).toHaveLength(12);
    });

    it("selects the clicked call's message, not the group's first", async () => {
      ui.selectedOrdinal = 20;
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      expect(shown()).toContain(20);
      document.querySelector<HTMLElement>('[data-message-ordinal="20"] .tool-header')!.click();
      await flushScrollUpdates();
      expect(ui.selectedOrdinal).toBe(20);
      expect(shown()).toContain(20);
    });

    it("leaves the selection alone when paging", async () => {
      ui.selectedOrdinal = 10;
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      clickFooter("show 4 more calls");
      await flushScrollUpdates();
      expect(ui.selectedOrdinal).toBe(10);
      expect(shown()).toHaveLength(12);
    });

    it("selects the newest call for a header click in newest-first order", async () => {
      ui.sortNewestFirst = true;
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      document.querySelector<HTMLElement>(".tool-group .group-label")!.click();
      await flushScrollUpdates();
      expect(ui.selectedOrdinal).toBe(22);
      expect(shown()).toEqual([22, 21, 20, 19, 18, 17, 16, 15]);
    });

    it("stops following when the last group is collapsed", async () => {
      ui.followLatest = true;
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      expect(shown()).toHaveLength(12);
      // A keyboard press fires click without the pointerdown that would
      // otherwise stop following.
      clickFooter("show fewer");
      await flushScrollUpdates();
      expect(ui.followLatest).toBe(false);
      expect(shown()).toHaveLength(8);
    });

    it("keeps new calls on the first page while following in newest-first order", async () => {
      // Newest first puts the latest calls at the top of the group, so the
      // followed group stays paged and still shows each call as it arrives.
      ui.sortNewestFirst = true;
      ui.followLatest = true;
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      expect(shown()).toEqual([22, 21, 20, 19, 18, 17, 16, 15]);
      messages.messages = [...messages.messages, toolMember(23)];
      await flushScrollUpdates();
      expect(shown()).toEqual([23, 22, 21, 20, 19, 18, 17, 16]);
      expect(footerButtons()).toEqual(["show 5 more calls", "show all 13 calls"]);
    });

    function readGeometry(offscreenOrdinal?: number) {
      vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (
        this: Element,
      ) {
        if (this.matches(".message-list-scroll")) {
          return DOMRect.fromRect({ x: 0, y: 0, width: 400, height: 200 });
        }
        if (this.matches(".group-more"))
          return DOMRect.fromRect({ x: 0, y: 150, width: 400, height: 20 });
        const top =
          offscreenOrdinal !== undefined &&
          this.matches(`[data-message-ordinal="${offscreenOrdinal}"]`)
            ? 260
            : 40;
        return DOMRect.fromRect({ x: 0, y: top, width: 400, height: 20 });
      });
    }

    it("counts the calls a visible footer hides as read", async () => {
      messages.messageCount = 23;
      virtualizerMock.getVirtualItems.mockReturnValue([
        { index: 0, key: "row-0", start: 0, end: 30 },
        { index: 1, key: "row-1", start: 30, end: 190 },
      ]);
      readProgress.baseline("s1", "previous", 10);
      readGeometry();
      component = mount(MessageList, { target: document.body });
      await tick();
      await new Promise((resolve) => window.setTimeout(resolve, 20));
      // Ordinal 22 is the latest message and sits behind the footer.
      expect(shown()).not.toContain(22);
      expect(readProgress.get("s1")?.token).toBe("current");
    });

    it("leaves a rendered call below the screen unread when the footer is visible", async () => {
      messages.messageCount = 23;
      virtualizerMock.getVirtualItems.mockReturnValue([
        { index: 0, key: "row-0", start: 0, end: 30 },
        { index: 1, key: "row-1", start: 30, end: 190 },
      ]);
      readProgress.baseline("s1", "previous", 10);
      readGeometry(22);
      // The group is open, so its footer holds only "show fewer" and hides nothing.
      ui.selectedOrdinal = 22;
      component = mount(MessageList, { target: document.body });
      await tick();
      await new Promise((resolve) => window.setTimeout(resolve, 20));
      expect(shown()).toContain(22);
      expect(readProgress.get("s1")?.token).toBe("previous");
    });
  });

  it("refreshes Docbank when the same transcript is remounted", async () => {
    const { fileReferences } = await import("../../stores/file-references.svelte.js");
    fileReferences.enabled = true;
    await fileReferences.track(null, null);
    messages.loadedRevision = "revision-1";
    docbankLookup.mockResolvedValue({
      integration: "enabled",
      transcript_revision: "revision-1",
      occurrences: [],
    });
    onTestFinished(() => {
      fileReferences.enabled = false;
    });
    component = mount(MessageList, { target: document.body });
    await tick();
    await vi.waitFor(() => expect(docbankLookup).toHaveBeenCalledTimes(1));
    await unmount(component);
    component = undefined;
    component = mount(MessageList, { target: document.body });
    await tick();
    await vi.waitFor(() => expect(docbankLookup).toHaveBeenCalledTimes(2));
  });

  it("keeps an ordinal jump on its message through an older load past five seconds", async () => {
    const { flushFrames } = controlFrames();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    let now = 0;
    vi.spyOn(performance, "now").mockImplementation(() => now);
    ui.followLatest = false;
    messages.messages = [makeMessage(10), makeMessage(11)];
    const { element } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();

    component.scrollToOrdinal(11);
    expect(element.scrollTop).toBe(120);
    flushFrames();
    await flushScrollUpdates();
    messages.loadingOlder = true;
    await flushScrollUpdates();
    now = 6000;
    await vi.advanceTimersByTimeAsync(6000);
    messages.messages = [makeMessage(8), makeMessage(9), ...messages.messages];
    messages.loadingOlder = false;
    await flushScrollUpdates();

    flushFrames();
    await flushScrollUpdates();
    expect(element.scrollTop).toBe(300);
  });

  it.each([false, true])(
    "corrects an upward ordinal jump when an already measured preceding row grows with loadingOlder=%s",
    async (loadingOlder) => {
      const { flushFrames } = controlFrames();
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      ui.followLatest = false;
      messages.messages = Array.from({ length: 10 }, (_, index) => makeMessage(index));
      const { instance, element, measureRow } = realJumpScroll();
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      measureRow(0, 110);
      element.scrollTop = 500;
      await vi.advanceTimersByTimeAsync(0);
      await flushScrollUpdates();
      component.scrollToOrdinal(1);
      flushFrames();
      await flushScrollUpdates();
      flushFrames();
      expect(element.scrollTop).toBe(110);
      expect(instance.scrollDirection).toBe("backward");

      messages.loadingOlder = loadingOlder;
      await flushScrollUpdates();
      measureRow(0, 300);
      instance.getVirtualItems();
      await flushScrollUpdates();

      expect(element.scrollTop).toBe(300);
    },
  );

  it.each([125, 450])(
    "ends the hold when scrolling to %s without a preceding input event",
    async (offset) => {
      const { flushFrames } = controlFrames();
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      ui.followLatest = false;
      messages.hasOlder = false;
      messages.messages = Array.from({ length: 10 }, (_, index) => makeMessage(index));
      const { instance, element, measureRow } = realJumpScroll();
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      // The fixture owns geometry; forward its scrolling to the component's real event handler.
      const container = document.querySelector<HTMLElement>(".message-list-scroll")!;
      Object.defineProperty(container, "scrollTop", { get: () => element.scrollTop });
      element.addEventListener("scroll", () => container.dispatchEvent(new Event("scroll")));
      component.scrollToOrdinal(1);
      flushFrames();
      await flushScrollUpdates();
      flushFrames();
      await flushScrollUpdates();
      expect(element.scrollTop).toBe(100);

      element.scrollTop = offset;
      await flushScrollUpdates();
      flushFrames();
      expect(element.scrollTop).toBe(offset);

      // Isolate the expired hold from TanStack's normal compensation for row growth.
      instance.shouldAdjustScrollPositionOnItemSizeChange = () => false;
      measureRow(0, 300);
      instance.getVirtualItems();
      await flushScrollUpdates();
      flushFrames();
      expect(element.scrollTop).toBe(offset);
    },
  );

  it("cancels reconciliation when the jump expires between newest-first appends", async () => {
    const { flushFrames } = controlFrames();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    let now = 0;
    vi.spyOn(performance, "now").mockImplementation(() => now);
    ui.followLatest = false;
    ui.sortNewestFirst = true;
    messages.messages = [makeMessage(10), makeMessage(11), makeMessage(12), makeMessage(13)];
    const { instance, element, measureRow } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    measureRow(0, 200);
    measureRow(1, 300);
    measureRow(2, 100);
    measureRow(3, 150);
    component.scrollToOrdinal(11);
    flushFrames();
    await flushScrollUpdates();
    flushFrames();
    expect(element.scrollTop).toBe(500);

    now = 4999;
    await vi.advanceTimersByTimeAsync(4999);
    messages.messages = [...messages.messages, makeMessage(14)];
    await flushScrollUpdates();
    measureRow(0, 300);
    await flushScrollUpdates();
    expect(element.scrollTop).toBe(800);
    now = 5000;
    await vi.advanceTimersByTimeAsync(1);
    messages.messages = [...messages.messages, makeMessage(15)];
    await flushScrollUpdates();
    instance.getVirtualItems();
    flushFrames();
    await flushScrollUpdates();
    flushFrames();

    // The new top row renders at the fixture's 100px instead of the 120px
    // estimate, and TanStack keeps the view steady by scrolling up 20px.
    // A jump still reconciling would land on ordinal 11 at 900.
    expect(element.scrollTop).toBe(780);
  });

  it.each(["search closes", "match disappears", "ordinal target is hidden"])(
    "ends scrolling when the %s",
    async (change) => {
      const { frames, flushFrames } = controlFrames();
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      ui.followLatest = false;
      messages.hasOlder = false;
      const ordinalJump = change === "ordinal target is hidden";
      const ordinal = ordinalJump ? 4 : 11;
      const offset = ordinalJump ? 400 : 1200;
      messages.messages = Array.from({ length: ordinalJump ? 12 : 40 }, (_, index) => ({
        ...makeMessage(index),
        content: index === 11 ? "needle" : `msg ${index}`,
      }));
      const { instance, element, measureRow } = realJumpScroll();
      const scrollSpy = vi.spyOn(instance, "scrollToIndex");
      const offsetSpy = vi.spyOn(instance, "scrollToOffset");
      component = mount(MessageList, { target: document.body });
      await flushScrollUpdates();
      if (ordinalJump) {
        ui.selectedOrdinal = ordinal;
        component.scrollToOrdinal(ordinal);
      } else {
        measureRow(0, 200);
        inSessionSearch.open();
        inSessionSearch.query = "needle";
        await vi.advanceTimersByTimeAsync(200);
        expect(inSessionSearch.resolvedCurrent?.ordinal).toBe(ordinal);
      }
      await flushScrollUpdates();
      expect(element.scrollTop).toBe(offset);
      expect(frames.size).toBeGreaterThan(0);
      expect(ui.selectedOrdinal).toBe(ordinal);

      if (change === "search closes") inSessionSearch.close();
      else ui.setBlockVisible(ordinalJump ? "user" : "assistant", false);
      await flushScrollUpdates();
      scrollSpy.mockClear();
      offsetSpy.mockClear();
      // Isolate queued index correction from ordinary size anchoring.
      instance.shouldAdjustScrollPositionOnItemSizeChange = () => false;
      measureRow(0, ordinalJump ? 300 : 500);
      instance.getVirtualItems();
      flushFrames();
      await flushScrollUpdates();
      flushFrames();
      if (change === "search closes") {
        await vi.advanceTimersByTimeAsync(100);
        expect(scrollSpy).not.toHaveBeenCalled();
        expect(offsetSpy).not.toHaveBeenCalled();
      }

      expect(element.scrollTop).toBe(offset);
      expect(ui.selectedOrdinal).toBe(ordinal);
    },
  );

  it("counts a missing session once through a failed Retry, then again after recovery", async () => {
    const previousSessions = sessions.sessions;
    onTestFinished(() => {
      sessions.sessions = previousSessions;
    });
    const session = { id: "s1" } as NonNullable<typeof sessions.activeSession>;
    sessions.sessions = [session];
    const request = vi
      .spyOn(SessionsService, "getApiV1SessionsById")
      .mockRejectedValue(new ApiError(404, "Missing"));
    await sessions.refreshActiveSession();
    component = mount(MessageList, { target: document.body });
    await tick();
    expect(reportErrorShown).not.toHaveBeenCalled();
    messages.messages = [];
    messages.loading = true;
    await tick();
    expect(reportErrorShown).not.toHaveBeenCalled();
    messages.loading = false;
    await tick();
    expect(reportErrorShown).toHaveBeenCalledExactlyOnceWith("session");
    document.querySelector<HTMLButtonElement>("button")!.click();
    await tick();
    await tick();
    expect(reportErrorShown).toHaveBeenCalledTimes(1);
    request.mockResolvedValueOnce(session);
    document.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => expect(document.querySelector("button")).toBeNull());
    await sessions.refreshActiveSession();
    await tick();
    expect(reportErrorShown).toHaveBeenCalledTimes(2);
  });

  it("shows a failed transcript load with Retry instead of an empty transcript", async () => {
    vi.spyOn(SessionsService, "getApiV1SessionsById").mockResolvedValue({
      id: "s1",
      message_count: 1,
    } as Awaited<ReturnType<typeof SessionsService.getApiV1SessionsById>>);
    const page = vi
      .spyOn(SessionsService, "getApiV1SessionsByIdMessages")
      .mockRejectedValueOnce(new Error("database is locked"));
    messages.messages = [];

    component = mount(MessageList, { target: document.body });
    await messages.loadSession("s1");
    const alert = await vi.waitFor(() => {
      const el = document.querySelector('[role="alert"]');
      expect(el).not.toBeNull();
      return el!;
    });

    expect(alert.textContent).toContain("Failed to load");
    expect(alert.textContent).toContain("database is locked");
    expect(reportErrorShown).toHaveBeenCalledWith("session");

    page.mockResolvedValueOnce({ messages: [makeMessage(0)], count: 1 } as Awaited<
      ReturnType<typeof SessionsService.getApiV1SessionsByIdMessages>
    >);
    alert.querySelector<HTMLButtonElement>("button")!.click();
    await vi.waitFor(() => expect(document.querySelector('[role="alert"]')).toBeNull());
    expect(messages.messages.map((message) => message.content)).toEqual(["msg 0"]);
  });

  it("renders empty and loading states in Simplified Chinese", async () => {
    setLocale("zh-CN");
    sessions.activeSessionId = null;
    messages.clear();

    component = mount(MessageList, { target: document.body });
    await tick();

    expect(document.body.textContent).toContain("选择一个会话查看消息");

    unmount(component);
    component = undefined;
    document.body.innerHTML = "";

    sessions.activeSessionId = "s1";
    messages.sessionId = "s1";
    messages.messages = [];
    messages.loading = true;

    component = mount(MessageList, { target: document.body });
    await tick();

    expect(document.body.textContent).toContain("正在加载消息...");
  });

  it("keeps delayed ordinal navigation alive after follow latest is disabled", async () => {
    const loaded = deferred<void>();
    const ensureSpy = vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      await loaded.promise;
      messages.messages = [makeMessage(0), makeMessage(10)];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    (
      component as ReturnType<typeof mount> & {
        scrollToOrdinal: (ordinal: number) => void;
      }
    ).scrollToOrdinal(0);
    await tick();

    loaded.resolve();
    await tick();
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalled();
    });

    expect(ensureSpy).toHaveBeenCalledWith(0);
    expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, {
      align: "start",
    });
  });

  function withCall(message: Message, toolUseId: string, inputJson?: string): Message {
    return {
      ...message,
      tool_calls: [
        { tool_name: "Grep", category: "Search", tool_use_id: toolUseId, input_json: inputJson },
      ],
    } as Message;
  }

  type JumpList = ReturnType<typeof mount> & {
    scrollToOrdinal: (ordinal: number, call?: ScrollCall) => void;
  };

  it("cancels a queued jump before the first frame of a new session", async () => {
    const { frames, flushFrames } = controlFrames();
    ui.followLatest = false;
    messages.messages = Array.from({ length: 40 }, (_, index) => makeMessage(index));
    const { instance, element, measureRow } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    expect(instance.getVirtualItems().some((item) => item.index === 30)).toBe(false);
    ui.selectedOrdinal = 30;
    component.scrollToOrdinal(30);
    expect(element.scrollTop).toBeGreaterThan(0);
    expect(frames.size).toBeGreaterThan(0);

    sessions.activeSessionId = "s2";
    messages.sessionId = "s2";
    messages.messages = Array.from({ length: 40 }, (_, index) => ({
      ...makeMessage(index),
      session_id: "s2",
    }));
    await flushScrollUpdates();
    expect(element.scrollTop).toBe(0);
    expect(instance.options.getItemKey(30)).toBe("s2-m-30");
    measureRow(0, 300);
    instance.getVirtualItems();
    flushFrames();
    // Check before the staged jump's promise resumes and can cancel itself.
    expect(element.scrollTop).toBe(0);
    await flushScrollUpdates();
    flushFrames();
    expect(element.scrollTop).toBe(0);
    expect(ui.selectedOrdinal).toBe(30);
  });

  it("keeps following latest when the previous tool target is rewritten", async () => {
    const { flushFrames } = controlFrames();
    ui.followLatest = false;
    messages.messages = [makeMessage(10), withCall(makeMessage(11), "grep-call"), makeMessage(12)];
    const { instance, element, measureRow } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    component.scrollToOrdinal(11, { index: 0, toolUseId: "grep-call" });
    await flushScrollUpdates();
    expect(element.scrollTop).toBe(100);

    component.scrollToLatest();
    messages.messages = [makeMessage(10), withCall(makeMessage(11), "other-call"), makeMessage(12)];
    await flushScrollUpdates();
    measureRow(0, 300);
    instance.getVirtualItems();
    await flushScrollUpdates();
    flushFrames();
    await flushScrollUpdates();
    flushFrames();

    expect(element.scrollTop).toBe(400);
  });

  it.each([
    "tool rewrite",
    "manual scroll",
    "new ordinal request",
    "tool rewrite with newer selection",
    "tool rewrite between estimate frames",
  ])("cancels a queued jump after a %s", async (change) => {
    const { frames, flushFrames } = controlFrames();
    // Advance the staged wait while leaving TanStack's earlier reconciliation queued.
    const flushEstimateFrame = () => {
      const [id, callback] = [...frames.entries()].at(-1)!;
      frames.delete(id);
      callback(0);
    };
    ui.followLatest = false;
    messages.messages = [makeMessage(10), withCall(makeMessage(11), "grep-call")];
    const { instance, element, measureRow } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();

    if (change === "tool rewrite between estimate frames") {
      instance.setOptions({ ...instance.options, overscan: 0 });
      expect(instance.getVirtualItems().some((item) => item.index === 1)).toBe(false);
    }
    ui.selectedOrdinal = 11;
    component.scrollToOrdinal(11, { index: 0, toolUseId: "grep-call" });
    await flushScrollUpdates();
    expect(element.scrollTop).toBe(change === "tool rewrite between estimate frames" ? 120 : 100);

    if (change === "tool rewrite between estimate frames") {
      flushEstimateFrame();
      await flushScrollUpdates();
    }
    const loaded = deferred<void>();
    if (change.startsWith("tool rewrite")) {
      if (change === "tool rewrite with newer selection") ui.selectedOrdinal = 10;
      messages.messages = [makeMessage(10), withCall(makeMessage(11), "other-call")];
    } else if (change === "manual scroll") {
      document
        .querySelector<HTMLElement>(".message-list-scroll")!
        .dispatchEvent(new Event("wheel"));
    } else {
      vi.spyOn(messages, "ensureOrdinalLoaded").mockReturnValue(loaded.promise);
      component.scrollToOrdinal(0);
      expect(messages.ensureOrdinalLoaded).toHaveBeenCalledWith(0);
    }
    await flushScrollUpdates();
    if (change === "tool rewrite between estimate frames") {
      flushEstimateFrame();
      await flushScrollUpdates();
    }
    // At the top, default size anchoring cannot mask a stale index reconcile.
    instance.options.scrollToFn(0, {}, instance);
    measureRow(0, 300);
    instance.getVirtualItems();
    await flushScrollUpdates();
    flushFrames();
    await flushScrollUpdates();
    flushFrames();

    expect(element.scrollTop).toBe(0);
    expect(ui.selectedOrdinal).toBe(
      change.startsWith("tool rewrite")
        ? change === "tool rewrite with newer selection"
          ? 10
          : null
        : 11,
    );
    loaded.resolve();
    await flushScrollUpdates();
    flushFrames();
    await flushScrollUpdates();
    flushFrames();
    await flushScrollUpdates();
  });

  it.each([
    { newestFirst: false, align: "end" },
    { newestFirst: true, align: "start" },
  ])("follows the latest row with newest-first=$newestFirst", async ({ newestFirst, align }) => {
    const { flushFrames } = controlFrames();
    ui.sortNewestFirst = newestFirst;
    messages.messages = [makeMessage(10), makeMessage(11), makeMessage(12), makeMessage(13)];
    const { instance } = realJumpScroll();
    const scrollSpy = vi.spyOn(instance, "scrollToIndex");
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    flushFrames();
    await flushScrollUpdates();
    flushFrames();
    await flushScrollUpdates();

    expect(scrollSpy.mock.lastCall?.[1]?.align).toBe(align);
  });

  it("drops a jump to a tool call once its ordinal holds a different message", async () => {
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      // A resync renumbered the transcript, so ordinal 0 now holds another call.
      messages.messages = [withCall(makeMessage(0), "other-call"), makeMessage(10)];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 0, toolUseId: "grep-call" });
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBeNull());
    expect(virtualizerMock.scrollToIndex).not.toHaveBeenCalled();
  });

  // Roo Code builds tool IDs from the tool name and message ordinal, so a rewrite can reuse one for another call.
  it("drops a jump when a rewrite reuses the tool ID for a call with other input", async () => {
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [
        withCall(makeMessage(0), "roocode:Grep:0", '{"pattern":"other"}'),
        makeMessage(10),
      ];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, {
      index: 0,
      toolUseId: "roocode:Grep:0",
      fingerprint: toolCallFingerprint("Grep", '{"pattern":"config"}'),
    });
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBeNull());
    expect(virtualizerMock.scrollToIndex).not.toHaveBeenCalled();
  });

  it("keeps a fingerprinted jump to the same call after messages are appended", async () => {
    messages.loadedRevision = "r2";
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [
        withCall(makeMessage(0), "roocode:Grep:0", '{"pattern":"config"}'),
        makeMessage(10),
      ];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, {
      index: 0,
      toolUseId: "roocode:Grep:0",
      fingerprint: toolCallFingerprint("Grep", '{"pattern":"config"}'),
    });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);
  });

  it("drops a jump to a call with no tool ID once a rewrite moves the transcript revision", async () => {
    messages.loadedRevision = "r1";
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      // A resync replaced the call at this position with another one that also has no tool ID.
      messages.messages = [withCall(makeMessage(0), ""), makeMessage(10)];
      messages.loadedRevision = "r2";
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 0, toolUseId: "", revision: "r1" });
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBeNull());
    expect(virtualizerMock.scrollToIndex).not.toHaveBeenCalled();
  });

  it("drops a jump to a whole message once a rewrite moves the transcript revision", async () => {
    messages.loadedRevision = "r1";
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [makeMessage(0), makeMessage(10)];
      messages.loadedRevision = "r2";
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { toolUseId: "", revision: "r1" });
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBeNull());
    expect(virtualizerMock.scrollToIndex).not.toHaveBeenCalled();
  });

  it("keeps a jump to a whole message while the revision still matches", async () => {
    messages.loadedRevision = "r1";
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [makeMessage(0), makeMessage(10)];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { toolUseId: "", revision: "r1" });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);
  });

  it("keeps a jump to a call with no tool ID while the revision still matches", async () => {
    messages.loadedRevision = "r1";
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [withCall(makeMessage(0), ""), makeMessage(10)];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 0, toolUseId: "", revision: "r1" });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);
  });

  it("keeps a jump to a tool call when new messages arrive under it", async () => {
    messages.loadedRevision = "r1";
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [withCall(makeMessage(0), "grep-call"), makeMessage(10)];
      // A sync appends a message while the list re-renders the loaded page.
      requestAnimationFrame(() => {
        messages.messages = [...messages.messages, makeMessage(11)];
        messages.loadedRevision = "r2";
      });
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 0, toolUseId: "grep-call" });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);
  });

  it("jumps to tool calls matched by skipped call_index values and drops unowned gaps", async () => {
    const gappedMessage = {
      ...makeMessage(0),
      role: "assistant" as const,
      has_tool_use: true,
      tool_calls: [
        {
          call_index: 1,
          tool_name: "Grep",
          category: "Grep",
          tool_use_id: "first",
          input_json: '{"pattern":"one"}',
        },
        {
          call_index: 3,
          tool_name: "Read",
          category: "Read",
          tool_use_id: "second",
          input_json: '{"file_path":"two.go"}',
        },
      ],
    };
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [gappedMessage, makeMessage(10)];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, {
      index: 1,
      toolUseId: "first",
      fingerprint: toolCallFingerprint("Grep", '{"pattern":"one"}'),
    });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);

    virtualizerMock.scrollToIndex.mockClear();
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, {
      index: 3,
      toolUseId: "second",
      fingerprint: toolCallFingerprint("Read", '{"file_path":"two.go"}'),
    });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);

    virtualizerMock.scrollToIndex.mockClear();
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 0, toolUseId: "first" });
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBeNull());
    expect(virtualizerMock.scrollToIndex).not.toHaveBeenCalled();

    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 1, toolUseId: "second" });
    await vi.waitFor(() => expect(ui.selectedOrdinal).toBeNull());
    expect(virtualizerMock.scrollToIndex).not.toHaveBeenCalled();
  });

  it("resolves legacy zero-indexed tool calls by position during jumps", async () => {
    const legacyMessage = {
      ...makeMessage(0),
      role: "assistant" as const,
      has_tool_use: true,
      tool_calls: [
        { call_index: 0, tool_name: "Grep", category: "Grep", tool_use_id: "c0" },
        { call_index: 0, tool_name: "Read", category: "Read", tool_use_id: "c1" },
      ],
    };
    vi.spyOn(messages, "ensureOrdinalLoaded").mockImplementation(async () => {
      messages.messages = [legacyMessage, makeMessage(10)];
    });

    component = mount(MessageList, { target: document.body });
    await tick();

    ui.setFollowLatest(false);
    ui.selectedOrdinal = 0;
    (component as JumpList).scrollToOrdinal(0, { index: 1, toolUseId: "c1" });
    await vi.waitFor(() => {
      expect(virtualizerMock.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
    });
    expect(ui.selectedOrdinal).toBe(0);
  });

  it("renders an unknown revision divider at the earliest message", async () => {
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2), makeMessage(3)];
    messages.messageCount = 4;
    messages.activeSessionToken = "current";
    setVirtualRows(4);
    readProgress.baseline("s1", "previous", 1);

    component = mount(MessageList, { target: document.body });
    await tick();

    const divider = document.querySelector(".read-progress-divider");
    expect(divider?.textContent).toContain("New messages");
    expect(divider?.closest(".virtual-row")?.getAttribute("data-index")).toBe("0");
  });

  it("suppresses the newest-first divider when no read history exists", async () => {
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2), makeMessage(3)];
    messages.messageCount = 4;
    messages.activeSessionToken = "current";
    ui.sortNewestFirst = true;
    setVirtualRows(4);
    readProgress.baseline("s1", "previous", 1);

    component = mount(MessageList, { target: document.body });
    await tick();

    const divider = document.querySelector(".read-progress-divider");
    expect(divider).toBeNull();
  });

  it("does not mark newest-first updates read while only older rows are visible", async () => {
    messages.messages = [
      makeMessage(0),
      makeMessage(1),
      makeMessage(2),
      makeMessage(3),
      makeMessage(4),
    ];
    messages.messageCount = 5;
    messages.activeSessionToken = "current";
    ui.sortNewestFirst = true;
    setVirtualRows(5);
    virtualizerMock.scrollOffset = 300;
    readProgress.baseline("s1", "previous", 1);

    component = mount(MessageList, { target: document.body });
    await tick();
    document.querySelector<HTMLElement>(".message-list-scroll")?.dispatchEvent(new Event("scroll"));

    await new Promise((resolve) => window.setTimeout(resolve, 20));
    expect(readProgress.get("s1")?.token).toBe("previous");
  });

  it("requires conservative unread endpoints after a direct boundary jump", async () => {
    messages.messages = [
      makeMessage(0),
      makeMessage(1),
      makeMessage(2),
      makeMessage(3),
      makeMessage(4),
    ];
    messages.messageCount = 5;
    messages.activeSessionToken = "current";
    ui.sortNewestFirst = true;
    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 2, key: "row-2", start: 0, end: 100 },
    ]);
    readProgress.baseline("s1", "previous", 1);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("previous");

    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 0, key: "row-0", start: 0, end: 100 },
      { index: 4, key: "row-4", start: 100, end: 200 },
    ]);
    document.querySelector<HTMLElement>(".message-list-scroll")?.dispatchEvent(new Event("scroll"));
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("acknowledges focused-mode traversal when the raw boundary is hidden", async () => {
    messages.messages = [
      { ...makeMessage(0), role: "user" },
      { ...makeMessage(1), role: "assistant" },
      { ...makeMessage(2), role: "assistant" },
      { ...makeMessage(3), role: "user" },
      { ...makeMessage(4), role: "assistant" },
    ];
    messages.messageCount = 5;
    messages.activeSessionToken = "current";
    ui.sortNewestFirst = true;
    ui.setTranscriptMode("focused");
    setVirtualRows(4);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("previous");

    virtualizerMock.scrollOffset = 200;
    document.querySelector<HTMLElement>(".message-list-scroll")?.dispatchEvent(new Event("scroll"));
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("hides system boundary cards when the system block is filtered out", async () => {
    messages.messages = [
      {
        ...makeMessage(0),
        role: "user",
        content: "<task-notification>\n<status>completed</status>\n</task-notification>",
        is_system: true,
        source_subtype: "task_notification",
      },
      {
        ...makeMessage(1),
        role: "user",
        content:
          "[Message] timestamp=2026-12-02T20:40:34Z sender=agent priority=MESSAGE_PRIORITY_HIGH content=hello",
        is_system: true,
      },
    ];
    messages.messageCount = 2;
    setVirtualRows(2);

    component = mount(MessageList, { target: document.body });
    await tick();
    const cards = document.querySelectorAll(".system-boundary");
    expect(cards).toHaveLength(2);
    expect(cards[1]?.querySelector(".label")?.textContent?.trim()).toBe(
      "Message from another session",
    );

    ui.setBlockVisible("system", false);
    await tick();

    expect(document.querySelector(".system-boundary")).toBeNull();
  });

  it("shows a standalone skill invocation row as a collapsed skill block with its own label", async () => {
    messages.messages = [
      {
        ...makeMessage(0),
        role: "user",
        content: "[Skill: review]\nReferences are relative to /skills/review.\n[/Skill]",
        is_system: true,
        source_type: "system",
        source_subtype: "skill_invocation",
      },
      { ...makeMessage(1), role: "assistant", content: "reviewing" },
    ];
    messages.messageCount = 2;
    setVirtualRows(2);

    component = mount(MessageList, { target: document.body });
    await tick();

    const rows = document.querySelectorAll(".message");
    expect(rows).toHaveLength(2);
    const skillRow = rows[0]!;
    expect(skillRow.querySelector(".skill-label")?.textContent?.trim()).toBe("Skill: review");
    expect(skillRow.querySelector(".skill-header")?.getAttribute("aria-expanded")).toBe("false");
    expect(skillRow.querySelector(".skill-content")).toBeNull();
    expect(skillRow.querySelector(".role-label")).toBeNull();
    expect(skillRow.classList.contains("is-user")).toBe(false);
    expect(document.querySelector(".system-boundary")).toBeNull();

    ui.setBlockVisible("system", false);
    await tick();
    expect(document.querySelectorAll(".message")).toHaveLength(1);
  });

  it("attaches a skill invocation to the user prompt that follows it", async () => {
    messages.messages = [
      {
        ...makeMessage(0),
        role: "user",
        content: "[Skill: review]\nReferences are relative to /skills/review.\n[/Skill]",
        is_system: true,
        source_type: "system",
        source_subtype: "skill_invocation",
      },
      { ...makeMessage(1), role: "user", content: "check the diff" },
    ];
    messages.messageCount = 2;
    setVirtualRows(1);

    component = mount(MessageList, { target: document.body });
    await tick();

    const rows = document.querySelectorAll(".message");
    expect(rows).toHaveLength(1);
    const row = rows[0]!;
    expect(row.querySelector(".role-label")?.textContent?.trim()).toBe("User");
    expect(row.querySelector(".skill-label")?.textContent?.trim()).toBe("Skill: review");
    expect(row.querySelector(".skill-header")?.getAttribute("aria-expanded")).toBe("false");
    expect(row.textContent).toContain("check the diff");

    ui.setBlockVisible("system", false);
    await tick();
    const after = document.querySelectorAll(".message");
    expect(after).toHaveLength(1);
    expect(after[0]!.querySelector(".skill-label")).toBeNull();
    expect(after[0]!.textContent).toContain("check the diff");
  });

  it("shows the whole skill body when it contains a literal closing marker", async () => {
    messages.messages = [
      {
        ...makeMessage(0),
        role: "user",
        content: "[Skill: review]\nUse this:\n\n```\n[/Skill]\n```\n\nAfter the example.\n[/Skill]",
        is_system: true,
        source_type: "system",
        source_subtype: "skill_invocation",
      },
      { ...makeMessage(1), role: "assistant", content: "ok" },
    ];
    messages.messageCount = 2;
    setVirtualRows(2);

    component = mount(MessageList, { target: document.body });
    await tick();

    document.querySelector<HTMLButtonElement>(".skill-header")!.click();
    await tick();
    expect(document.querySelector(".skill-content")?.textContent).toContain("After the example.");
  });

  it("marks a transcript read when an appended skill row ends in a merged card", async () => {
    messages.messages = [
      makeMessage(0),
      {
        ...makeMessage(1),
        role: "user",
        content: "[Skill: review]\nbody\n[/Skill]",
        is_system: true,
        source_type: "system",
        source_subtype: "skill_invocation",
      },
      { ...makeMessage(2), role: "user", content: "check the diff" },
    ];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    messages.activeSessionUnreadOrdinal = 1;
    setVirtualRows(2);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("keeps hiding system rows with an unknown subtype", async () => {
    messages.messages = [
      {
        ...makeMessage(0),
        role: "user",
        content: "internal bookkeeping",
        is_system: true,
        source_subtype: "mystery_subtype",
      },
      makeMessage(1),
    ];
    messages.messageCount = 2;
    setVirtualRows(2);

    component = mount(MessageList, { target: document.body });
    await tick();

    expect(document.body.textContent).not.toContain("internal bookkeeping");
    expect(document.querySelector(".skill-block")).toBeNull();
  });

  it("keeps a code-only message visible as a collapsed placeholder when Code is filtered", async () => {
    const content = ["```latex", "\\subsection{Deployment Considerations}", "```"].join("\n");
    messages.messages = [
      {
        ...makeMessage(0),
        role: "assistant",
        content,
        content_length: content.length,
      },
    ];
    messages.messageCount = 1;
    ui.setBlockVisible("code", false);
    setVirtualRows(1);

    component = mount(MessageList, { target: document.body });
    await tick();

    const toggle = document.querySelector<HTMLButtonElement>(".code-fence-toggle");
    expect(toggle).not.toBeNull();
    expect(toggle?.textContent?.replace(/\s+/g, " ").trim()).toBe(
      "Code block collapsed · latex · Expand",
    );
    expect(document.querySelector(".code-content")).toBeNull();
  });

  it("opens a ?msg link on a message the saved filters hide without changing them", async () => {
    ui.setBlockVisible("assistant", false);
    ui.followLatest = false;
    ui.linkedMessage = { sessionId: "s1", ordinal: 1 };
    const linked = { ...makeMessage(1), content: "linked answer", content_length: 13 };
    messages.messages = [makeMessage(0), linked, makeMessage(2), makeMessage(3)];
    messages.messageCount = 4;
    const { element } = realJumpScroll();
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();

    component.scrollToOrdinal(1);
    await flushScrollUpdates();

    const rows = [...document.querySelectorAll(".virtual-row .text-content")].map((el) =>
      el.textContent?.trim(),
    );
    expect(rows).toEqual(["msg 0", "linked answer", "msg 2"]);
    expect(element.scrollTop).toBe(100);
  });

  it("renders only the linked system message", async () => {
    ui.linkedMessage = { sessionId: "s1", ordinal: 1 };
    messages.messages = [
      makeMessage(0),
      { ...makeMessage(1), role: "user", is_system: true, content: "linked system message" },
      { ...makeMessage(2), role: "user", is_system: true, content: "other system message" },
      makeMessage(3),
    ];
    messages.messageCount = 4;
    setVirtualRows(3);
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    expect(document.body.textContent).toContain("linked system message");
    expect(document.body.textContent).not.toContain("other system message");
  });

  it("selects the neighboring message when leaving a revealed target", async () => {
    ui.setBlockVisible("assistant", false);
    ui.linkedMessage = { sessionId: "s1", ordinal: 1 };
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2)];
    messages.messageCount = 3;
    setVirtualRows(3);
    component = mount(MessageList, { target: document.body });
    await flushScrollUpdates();
    expect(document.body.textContent).toContain("msg 1");
    document.querySelector<HTMLElement>('.virtual-row[data-index="2"] .role-label')!.click();
    await flushScrollUpdates();
    expect(ui.selectedOrdinal).toBe(2);
    expect(document.body.textContent).not.toContain("msg 1");
  });

  it("acknowledges traversal when a block filter hides the raw boundary", async () => {
    messages.messages = [
      { ...makeMessage(0), role: "assistant" },
      { ...makeMessage(1), role: "user" },
      { ...makeMessage(2), role: "user" },
    ];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    ui.setBlockVisible("assistant", false);
    setVirtualRows(2);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("leaves cards of an open empty row unread until they are on screen", async () => {
    const empty = (ordinal: number, role: string) => ({
      ...makeMessage(ordinal),
      role,
      content: "",
      content_length: 0,
    });
    messages.messages = [makeMessage(0), empty(1, "assistant"), empty(2, "user")];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    ui.followLatest = false;
    const rows = (emptyRowStart: number) => [
      { index: 0, key: "row-0", start: 0, end: 100 },
      { index: 1, key: "row-1", start: emptyRowStart, end: emptyRowStart + 100 },
    ];
    // The empty row starts below the 200px viewport.
    virtualizerMock.getVirtualItems.mockReturnValue(rows(300));
    readProgress.baseline("s1", "previous", 0);
    vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (
      this: Element,
    ) {
      if (this.matches(".message-list-scroll")) {
        return DOMRect.fromRect({ x: 0, y: 0, width: 400, height: 200 });
      }
      const top = this.matches('[data-message-ordinal="1"]')
        ? 120
        : this.matches('[data-message-ordinal="2"]')
          ? 260
          : 0;
      return DOMRect.fromRect({ x: 0, y: top, width: 400, height: 60 });
    });

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));
    expect(readProgress.get("s1")?.token).toBe("previous");

    const row = document.querySelector<HTMLDetailsElement>("details.empty-run")!;
    row.querySelector("summary")!.click();
    await new Promise((resolve) => window.setTimeout(resolve, 0));
    await tick();
    expect(row.open).toBe(true);

    // Scroll so the open row's first card is on screen and its second is not.
    virtualizerMock.getVirtualItems.mockReturnValue(rows(100));
    document.querySelector(".message-list-scroll")!.dispatchEvent(new Event("scroll"));
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("previous");
  });

  it("rechecks visible progress when filters change after mounting", async () => {
    messages.messages = [
      { ...makeMessage(0), role: "user" },
      { ...makeMessage(1), role: "assistant" },
      { ...makeMessage(2), role: "user" },
    ];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    ui.sortNewestFirst = true;
    setVirtualRows(2);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));
    expect(readProgress.get("s1")?.token).toBe("previous");

    ui.setBlockVisible("assistant", false);
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("marks a short newest-first transcript read when its unread boundary is initially visible", async () => {
    messages.messages = [makeMessage(0), makeMessage(1)];
    messages.messageCount = 2;
    messages.activeSessionToken = "current";
    ui.sortNewestFirst = true;
    setVirtualRows(2);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("does not acknowledge an earlier edit from the unchanged newest row", async () => {
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2)];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    messages.activeSessionUnreadOrdinal = 0;
    ui.sortNewestFirst = true;
    setVirtualRows(1);
    readProgress.baseline("s1", "previous", 2);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("previous");

    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 2, key: "row-2", start: 0, end: 100 },
    ]);
    document.querySelector<HTMLElement>(".message-list-scroll")?.dispatchEvent(new Event("scroll"));
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("conservatively traverses history when a reopened revision also appends", async () => {
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2), makeMessage(3)];
    messages.messageCount = 4;
    messages.activeSessionToken = "current";
    messages.activeSessionUnreadOrdinal = null;
    ui.sortNewestFirst = true;
    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 0, key: "row-0", start: 0, end: 100 },
    ]);
    readProgress.baseline("s1", "previous", 2);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("previous");

    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 3, key: "row-3", start: 0, end: 100 },
    ]);
    document.querySelector<HTMLElement>(".message-list-scroll")?.dispatchEvent(new Event("scroll"));
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("keeps an appended unread boundary immutable before traversal", async () => {
    messages.messages = [
      makeMessage(0),
      makeMessage(1),
      makeMessage(2),
      makeMessage(3),
      makeMessage(4),
    ];
    messages.messageCount = 5;
    messages.activeSessionToken = "current";
    messages.activeSessionUnreadOrdinal = null;
    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 4, key: "row-4", start: 0, end: 100 },
    ]);
    readProgress.baseline("s1", "previous", 1);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")).toMatchObject({
      token: "previous",
      ordinal: 1,
    });
  });

  it("does not acknowledge a boundary hidden by a visible ordinal gap", async () => {
    messages.messages = [makeMessage(0), makeMessage(1), makeMessage(2)];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    messages.activeSessionUnreadOrdinal = 1;
    virtualizerMock.getVirtualItems.mockReturnValue([
      { index: 0, key: "row-0", start: 0, end: 100 },
      { index: 2, key: "row-2", start: 100, end: 200 },
    ]);
    readProgress.baseline("s1", "previous", 2);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("previous");
  });

  it("skips a hidden system ordinal when inferring an appended boundary", async () => {
    messages.messages = [makeMessage(0), { ...makeMessage(1), is_system: true }, makeMessage(2)];
    messages.messageCount = 3;
    messages.activeSessionToken = "current";
    messages.activeSessionUnreadOrdinal = null;
    setVirtualRows(2);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("acknowledges a revised transcript with only system messages", async () => {
    messages.messages = [{ ...makeMessage(0), is_system: true }];
    messages.messageCount = 1;
    messages.activeSessionToken = "current";
    setVirtualRows(0);
    readProgress.baseline("s1", "previous", 0);

    component = mount(MessageList, { target: document.body });
    await tick();
    await new Promise((resolve) => window.setTimeout(resolve, 20));

    expect(readProgress.get("s1")?.token).toBe("current");
  });

  it("cancels follow latest and keeps the chosen position when dragging the overlay scrollbar thumb", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    messages.messages = Array.from({ length: 20 }, (_, index) => makeMessage(index));
    messages.messageCount = 20;
    messages.hasOlder = false;
    ui.followLatest = true;
    ui.followLatestRequest = 1;

    component = mount(MessageList, { target: document.body });
    await tick();

    const scroller = document.querySelector<HTMLElement>(".message-list-scroll")!;
    const host = document.querySelector<HTMLElement>(".find-viewport")!;
    const track = host.querySelector<HTMLElement>('[data-kit-scrollbar="y"]')!;
    const thumb = host.querySelector<HTMLElement>('[data-kit-scrollbar-thumb="y"]')!;
    expect(track).not.toBeNull();
    expect(thumb).not.toBeNull();

    // Give the scroller real overflowing geometry so overlayScrollbars computes
    // thumb metrics and maps pointer drags to scrollTop offsets.
    scroller.style.overflowY = "auto";
    Object.defineProperty(scroller, "clientWidth", { configurable: true, value: 800 });
    Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
    Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 800 });
    Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 2000 });
    vi.spyOn(scroller, "getBoundingClientRect").mockReturnValue({
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: 800,
      bottom: 200,
      width: 800,
      height: 200,
      toJSON: () => ({}),
    });
    vi.spyOn(host, "getBoundingClientRect").mockReturnValue({
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: 800,
      bottom: 200,
      width: 800,
      height: 200,
      toJSON: () => ({}),
    });

    // Let the follow-latest settle loop snap to the bottom and keep following
    // through programmatic scroll updates.
    vi.advanceTimersByTime(150);
    await tick();
    expect(ui.followLatest).toBe(true);
    expect(scroller.scrollTop).toBe(2000);
    // Clamp scrollTop to real maxScroll (1800) as a browser would, then trigger
    // overlayScrollbars measurement so the thumb reflects the bottom offset.
    scroller.scrollTop = 1800;
    scroller.dispatchEvent(new Event("scroll"));
    vi.advanceTimersByTime(20);

    // Drag the overlay thumb upward by 100px from the bottom.
    const PointerEventCtor = typeof PointerEvent === "function" ? PointerEvent : MouseEvent;
    thumb.dispatchEvent(
      new PointerEventCtor("pointerdown", {
        bubbles: true,
        cancelable: true,
        button: 0,
        clientY: 180,
      }),
    );
    window.dispatchEvent(
      new PointerEventCtor("pointermove", {
        bubbles: true,
        cancelable: true,
        button: 0,
        clientY: 80,
      }),
    );
    window.dispatchEvent(
      new PointerEventCtor("pointerup", {
        bubbles: true,
        cancelable: true,
        button: 0,
        clientY: 80,
      }),
    );

    const draggedScrollTop = scroller.scrollTop;
    expect(draggedScrollTop).toBeLessThan(1800);

    // Advance past several 100ms follow-settle ticks; the dragged position must hold.
    vi.advanceTimersByTime(350);
    await tick();
    expect(ui.followLatest).toBe(false);
    expect(scroller.scrollTop).toBe(draggedScrollTop);
  });

  it("cancels follow latest when clicking the overlay scrollbar track", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    messages.messages = Array.from({ length: 20 }, (_, index) => makeMessage(index));
    messages.messageCount = 20;
    messages.hasOlder = false;
    ui.followLatest = true;
    ui.followLatestRequest = 1;

    component = mount(MessageList, { target: document.body });
    await tick();

    const scroller = document.querySelector<HTMLElement>(".message-list-scroll")!;
    const host = document.querySelector<HTMLElement>(".find-viewport")!;
    const track = host.querySelector<HTMLElement>('[data-kit-scrollbar="y"]')!;
    expect(track).not.toBeNull();

    scroller.style.overflowY = "auto";
    Object.defineProperty(scroller, "clientWidth", { configurable: true, value: 800 });
    Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
    Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 800 });
    Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 2000 });
    vi.spyOn(scroller, "getBoundingClientRect").mockReturnValue({
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: 800,
      bottom: 200,
      width: 800,
      height: 200,
      toJSON: () => ({}),
    });
    vi.spyOn(host, "getBoundingClientRect").mockReturnValue({
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: 800,
      bottom: 200,
      width: 800,
      height: 200,
      toJSON: () => ({}),
    });
    vi.spyOn(track, "getBoundingClientRect").mockReturnValue({
      x: 790,
      y: 2,
      top: 2,
      left: 790,
      right: 800,
      bottom: 198,
      width: 10,
      height: 196,
      toJSON: () => ({}),
    });

    vi.advanceTimersByTime(150);
    await tick();
    expect(ui.followLatest).toBe(true);
    scroller.scrollTop = 1800;
    scroller.dispatchEvent(new Event("scroll"));
    vi.advanceTimersByTime(20);

    const PointerEventCtor = typeof PointerEvent === "function" ? PointerEvent : MouseEvent;
    track.dispatchEvent(
      new PointerEventCtor("pointerdown", {
        bubbles: true,
        cancelable: true,
        button: 0,
        clientY: 20,
      }),
    );
    window.dispatchEvent(
      new PointerEventCtor("pointerup", {
        bubbles: true,
        cancelable: true,
        button: 0,
        clientY: 20,
      }),
    );

    const jumpedScrollTop = scroller.scrollTop;
    expect(jumpedScrollTop).toBeLessThan(1800);

    vi.advanceTimersByTime(350);
    await tick();
    expect(ui.followLatest).toBe(false);
    expect(scroller.scrollTop).toBe(jumpedScrollTop);
  });
});

const docbankLookup = vi.hoisted(() => vi.fn());
vi.mock("../../api/generated/sessions/sessions.js", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../api/generated/sessions/sessions.js")>()),
  getApiV1SessionsByIdFileReferences: docbankLookup,
}));
