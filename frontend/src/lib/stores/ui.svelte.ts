import { SettingsUpdateRequestZoomLevel as ZoomLevel } from "../api/generated/models/settingsUpdateRequestZoomLevel.js";
import {
  Setting,
  getHighContrast,
  getThemeMode,
  getThemeName,
  initTheme,
  isDark,
  MEDIA,
  setHighContrast,
  setThemeMode,
  setThemeName,
  type ThemeMode,
} from "@kenn-io/kit-ui";
import {
  SIDEBAR_WIDTH_DEFAULT,
  SIDEBAR_WIDTH_KEY,
  VITALS_WIDTH_DEFAULT,
  VITALS_WIDTH_KEY,
  clampStoredSidebarWidth,
  clampStoredVitalsWidth,
} from "../components/layout/sidebar-width.js";
import { flagCodec, oneOf } from "../utils/settings.js";
import {
  desktopPreference,
  desktopSetting,
  rememberPreference,
} from "../api/desktopPreferences.js";
import { isRecord } from "../utils/is-record.js";

type Theme = "light" | "dark";
export type MessageLayout = "default" | "compact" | "stream" | "skim";
/** How wide the transcript reading column is; see --reading-column in app.css. */
export type ReadingWidth = "default" | "wider" | "full";
export type TranscriptMode = "normal" | "focused";
export type PublishTarget =
  | { kind: "session"; id: string }
  | { kind: "insight"; id: number }
  | null;
type ModalType =
  | "about"
  | "commandPalette"
  | "goToSession"
  | "shortcuts"
  | "publish"
  | "resync"
  | "update"
  | "confirmDelete"
  | "toolImage"
  | null;

/** A tool call a jump expects at its target message; a rewrite can renumber messages, so the jump checks it. */
export interface ScrollCall {
  /** The call's position in its message; undefined when the jump targets the message itself. */
  index?: number;
  toolUseId: string;
  /** Without a tool ID, the transcript revision the link was made from, since position alone can't tell calls apart. */
  revision?: string;
  /** The call's tool name and input fingerprint, since some agents derive tool IDs from the call's position. */
  fingerprint?: string;
}

/** URL parameters that carry a ScrollCall in a message link. */
export function scrollCallParams(call: ScrollCall): Record<string, string> {
  const params: Record<string, string> = {};
  if (call.index !== undefined) params["call"] = String(call.index);
  if (call.toolUseId) params["tool_use_id"] = call.toolUseId;
  else if (call.revision) params["rev"] = call.revision;
  if (call.index !== undefined && call.fingerprint) params["fp"] = call.fingerprint;
  return params;
}

/** Read a ScrollCall back from message-link parameters; undefined when the link names no call or revision. */
export function parseScrollCall(
  index?: string,
  toolUseId?: string,
  revision?: string,
  fingerprint?: string,
): ScrollCall | undefined {
  const position = index !== undefined && /^\d+$/.test(index) ? Number(index) : undefined;
  if (position === undefined) return revision ? { toolUseId: "", revision } : undefined;
  let call: ScrollCall;
  if (toolUseId) call = { index: position, toolUseId };
  else if (revision) call = { index: position, toolUseId: "", revision };
  else call = { index: position, toolUseId: "" };
  if (fingerprint) call.fingerprint = fingerprint;
  return call;
}

/** Block types that can be toggled visible/hidden. */
export type BlockType = "user" | "assistant" | "thinking" | "tool" | "code" | "system" | "hook";

export const ALL_BLOCK_TYPES: BlockType[] = [
  "user",
  "assistant",
  "thinking",
  "tool",
  "code",
  "system",
  "hook",
];

const BLOCK_FILTER_KEY = "agentsview-block-filters";
const TRANSCRIPT_MODE_KEY = "agentsview-transcript-mode";
const ALWAYS_SHOW_YEAR_KEY = "agentsview-always-show-year";
const UNKNOWN_XML_PREFORMATTED_KEY = "agentsview-unknown-xml-preformatted";
const VITALS_KEY = "agentsview-session-vitals";
const VITALS_CALLS_EXPANDED_KEY = "agentsview-session-vitals-calls-expanded";
const SIGNAL_PANEL_KEY = "agentsview-signal-panel";
const FOLLOW_LATEST_KEY = "agentsview-follow-latest";

/** Resolves the visible block types from a stored filter payload. */
export function parseBlockFilters(raw: string | null): Set<BlockType> {
  const hidden = parseHiddenBlocks(raw);
  return new Set(ALL_BLOCK_TYPES.filter((type) => !hidden.has(type)));
}

/** Serializes the visible block types for storage. */
export function serializeBlockFilters(visible: Set<BlockType>): string {
  return JSON.stringify({
    hidden: ALL_BLOCK_TYPES.filter((type) => !visible.has(type)),
  });
}

function parseHiddenBlocks(raw: string | null): Set<BlockType> {
  if (!raw) return new Set();
  try {
    const parsed: unknown = JSON.parse(raw);
    if (isRecord(parsed) && Array.isArray(parsed.hidden)) {
      return new Set(knownBlockTypes(parsed.hidden));
    }
  } catch {
    // ignore
  }
  return new Set();
}

function knownBlockTypes(values: unknown[]): BlockType[] {
  return values.filter((value): value is BlockType => ALL_BLOCK_TYPES.includes(value as BlockType));
}

const LAYOUT_KEY = "agentsview-message-layout";
const READING_WIDTH_KEY = "agentsview-reading-width";
const ZOOM_KEY = "agentsview-zoom-level";
const VALID_TRANSCRIPT_MODES: TranscriptMode[] = ["normal", "focused"];

const IS_DESKTOP =
  typeof window !== "undefined" && new URLSearchParams(window.location.search).has("desktop");

export const ZOOM_STEPS = Object.values(ZoomLevel);

function isZoomLevel(level: number): level is ZoomLevel {
  return ZOOM_STEPS.some((step) => step === level);
}
const ZOOM_DEFAULT = 100;
const FONT_SCALE_KEY = "agentsview-font-scale";
const HIGH_CONTRAST_KEY = "agentsview-high-contrast";
const LEGACY_FONT_SCALE_STEPS = [90, 100, 110, 120, 130];
let zoomRequest = 0;
let nativeZoomQueue = Promise.resolve();
let confirmedNativeZoom = 1;

type DesktopTauriWebviewWindow = {
  setZoom(scaleFactor: number): Promise<void>;
};

type DesktopTauriBridge = {
  webviewWindow?: {
    getCurrentWebviewWindow?: () => DesktopTauriWebviewWindow;
  };
};

function currentDesktopWebviewWindow(): DesktopTauriWebviewWindow | undefined {
  if (!IS_DESKTOP || typeof window === "undefined") return;
  const tauri = (window as Window & { __TAURI__?: DesktopTauriBridge }).__TAURI__;
  return tauri?.webviewWindow?.getCurrentWebviewWindow?.();
}

function syncDesktopZoom(scaleFactor: number): Promise<void> | undefined {
  const webview = currentDesktopWebviewWindow();
  if (!webview) return;
  nativeZoomQueue = nativeZoomQueue
    .catch(() => {})
    .then(async () => {
      await webview.setZoom(scaleFactor);
      confirmedNativeZoom = scaleFactor;
    });
  return nativeZoomQueue;
}

function setCssZoom(factor: number): void {
  document.documentElement.style.setProperty("zoom", String(factor));
  document.documentElement.style.setProperty("--agentsview-zoom-compensation", String(1 / factor));
}

const VALID_LAYOUTS: MessageLayout[] = ["default", "compact", "stream", "skim"];
export const READING_WIDTHS: ReadingWidth[] = ["default", "wider", "full"];
// Theme state lives in kit-ui's theme store (mode/high-contrast persistence,
// root class management, and OS-preference tracking in "system" mode). Reuse
// the app's historical "theme" storage key — its stored "light"/"dark" values
// are valid kit-ui modes — and migrate the legacy high-contrast key to the
// derived key kit-ui persists under.
function migrateHighContrastKey(): void {
  try {
    if (
      typeof localStorage === "undefined" ||
      localStorage == null ||
      typeof localStorage.getItem !== "function"
    ) {
      return;
    }
    const legacy = localStorage.getItem(HIGH_CONTRAST_KEY);
    if (legacy !== null && localStorage.getItem("theme-high-contrast") === null) {
      localStorage.setItem("theme-high-contrast", legacy);
    }
  } catch {
    // Storage blocked — kit-ui falls back to in-memory state.
  }
}

migrateHighContrastKey();
initTheme({ storageKey: "theme" });
const desktopMode = desktopPreference("theme");
if (desktopMode === "dark" || desktopMode === "light" || desktopMode === "system") {
  setThemeMode(desktopMode);
}
const desktopTheme = desktopPreference("themeName");
if (desktopTheme !== undefined) setThemeName(desktopTheme || null);
const contrast = flagCodec.parse(desktopPreference("highContrast") ?? "");
if (contrast !== undefined) setHighContrast(contrast);

function persist<T>(setting: Pick<Setting<T>, "set">, value: () => T): void {
  $effect(() => {
    setting.set(value());
  });
}

class UIStore {
  kitTheme: string | null = $state(document.documentElement.getAttribute("data-kit-theme"));

  /** Resolved appearance from kit-ui's theme store; in "system" mode this
   * tracks the OS preference. Assigning pins an explicit mode. */
  get theme(): Theme {
    return isDark() ? "dark" : "light";
  }

  set theme(value: Theme) {
    setThemeMode(value);
  }

  /** The chosen appearance, including "system" (match the device). */
  get themeMode(): ThemeMode {
    return getThemeMode();
  }

  set themeMode(value: ThemeMode) {
    setThemeMode(value);
  }

  get highContrast(): boolean {
    return getHighContrast();
  }

  set highContrast(value: boolean) {
    setHighContrast(value);
  }

  sortNewestFirst: boolean = $state(false);
  private messageLayoutSetting = desktopSetting<MessageLayout>(
    "messageLayout",
    LAYOUT_KEY,
    "default",
    oneOf(VALID_LAYOUTS),
  );
  messageLayout: MessageLayout = $state(this.messageLayoutSetting.value);
  private readingWidthSetting = desktopSetting<ReadingWidth>(
    "readingWidth",
    READING_WIDTH_KEY,
    "default",
    oneOf(READING_WIDTHS),
  );
  readingWidth: ReadingWidth = $state(this.readingWidthSetting.value);
  private transcriptModeSetting = new Setting<TranscriptMode>(
    TRANSCRIPT_MODE_KEY,
    "normal",
    oneOf(VALID_TRANSCRIPT_MODES),
  );
  transcriptMode: TranscriptMode = $state(this.transcriptModeSetting.value);
  private sidebarWidthSetting = desktopSetting(
    "sidebarWidth",
    SIDEBAR_WIDTH_KEY,
    SIDEBAR_WIDTH_DEFAULT,
    { parse: clampStoredSidebarWidth },
  );
  sidebarWidth: number = $state(this.sidebarWidthSetting.value);
  private vitalsWidthSetting = new Setting<number>(VITALS_WIDTH_KEY, VITALS_WIDTH_DEFAULT, {
    parse: clampStoredVitalsWidth,
  });
  vitalsWidth: number = $state(this.vitalsWidthSetting.value);
  activeModal: ModalType = $state(null);
  importOpen = $state(false);
  importProvider: "chatgpt" | "claude-ai" | null = $state(null);
  openImport(provider: "chatgpt" | "claude-ai" | null = null) {
    this.importProvider = provider;
    this.importOpen = true;
  }
  /** Whether the next gist publish should be secret instead of public. */
  publishSecret: boolean = $state(false);
  /** A publish request can still answer; closing its dialog would hide the
   * link or error. */
  publishPending: boolean = $state(false);
  publishTarget: PublishTarget = $state(null);
  selectedOrdinal: number | null = $state(null);
  linkedMessage: { sessionId: string; ordinal: number } | null = $state(null);
  pendingScrollOrdinal: number | null = $state(null);
  pendingScrollSession: string | null = $state(null);
  /** The tool call a pending jump expects at its message; null when any message at the ordinal will do. */
  pendingScrollCall: ScrollCall | null = $state(null);

  private zoomSetting = new Setting<ZoomLevel | undefined>(ZOOM_KEY, undefined, {
    parse: (raw) => {
      const value = Number(raw);
      return isZoomLevel(value) ? value : undefined;
    },
  });
  private fontScaleSetting = new Setting<ZoomLevel | undefined>(FONT_SCALE_KEY, undefined, {
    parse: (raw) => {
      const value = Number(raw);
      return isZoomLevel(value) && LEGACY_FONT_SCALE_STEPS.includes(value) ? value : undefined;
    },
  });
  private localZoomLevel =
    this.zoomSetting.value === ZOOM_DEFAULT
      ? (this.fontScaleSetting.value ?? this.zoomSetting.value)
      : (this.zoomSetting.value ?? this.fontScaleSetting.value);
  zoomLevel: ZoomLevel = $state(this.localZoomLevel ?? ZOOM_DEFAULT);
  private alwaysShowYearSetting = new Setting<boolean>(ALWAYS_SHOW_YEAR_KEY, false, flagCodec);
  alwaysShowYear: boolean = $state(this.alwaysShowYearSetting.value);
  private renderUnknownXmlBlocksAsPreformattedSetting = new Setting<boolean>(
    UNKNOWN_XML_PREFORMATTED_KEY,
    false,
    flagCodec,
  );
  renderUnknownXmlBlocksAsPreformatted: boolean = $state(
    this.renderUnknownXmlBlocksAsPreformattedSetting.value,
  );

  sidebarOpen: boolean = $state(true);
  isMobileViewport: boolean = $state(false);
  private vitalsOpenSetting = new Setting<boolean>(VITALS_KEY, false, flagCodec);
  vitalsOpen: boolean = $state(this.vitalsOpenSetting.value);
  private vitalsCallsExpandedSetting = new Setting<boolean>(
    VITALS_CALLS_EXPANDED_KEY,
    true,
    flagCodec,
  );
  vitalsCallsExpanded: boolean = $state(this.vitalsCallsExpandedSetting.value);
  private signalPanelOpenSetting = new Setting<boolean>(SIGNAL_PANEL_KEY, false, flagCodec);
  signalPanelOpen: boolean = $state(this.signalPanelOpenSetting.value);
  private followLatestSetting = new Setting<boolean>(FOLLOW_LATEST_KEY, false, flagCodec);
  followLatest: boolean = $state(this.followLatestSetting.value);
  followLatestRequest: number = $state(0);

  /** Set of block types currently visible. */
  private visibleBlocksSetting = new Setting<Set<BlockType>>(
    BLOCK_FILTER_KEY,
    new Set(ALL_BLOCK_TYPES),
    { parse: parseBlockFilters, format: serializeBlockFilters },
  );
  visibleBlocks: Set<BlockType> = $state(this.visibleBlocksSetting.value);

  constructor() {
    const root = document.documentElement;
    new MutationObserver(() => {
      this.kitTheme = root.getAttribute("data-kit-theme");
    }).observe(root, { attributes: true, attributeFilter: ["data-kit-theme"] });
    if (this.localZoomLevel !== undefined) this.persistZoomPreference();
    $effect.root(() => {
      persist(this.messageLayoutSetting, () => this.messageLayout);
      persist(this.readingWidthSetting, () => this.readingWidth);
      persist(this.transcriptModeSetting, () => this.transcriptMode);
      persist(this.sidebarWidthSetting, () => this.sidebarWidth);
      persist(this.vitalsWidthSetting, () => this.vitalsWidth);
      persist(this.alwaysShowYearSetting, () => this.alwaysShowYear);
      persist(
        this.renderUnknownXmlBlocksAsPreformattedSetting,
        () => this.renderUnknownXmlBlocksAsPreformatted,
      );
      persist(this.vitalsOpenSetting, () => this.vitalsOpen);
      persist(this.vitalsCallsExpandedSetting, () => this.vitalsCallsExpanded);
      persist(this.signalPanelOpenSetting, () => this.signalPanelOpen);
      persist(this.followLatestSetting, () => this.followLatest);
      persist(this.visibleBlocksSetting, () => this.visibleBlocks);

      $effect(() => {
        rememberPreference("theme", getThemeMode());
        rememberPreference("themeName", getThemeName() ?? "");
        rememberPreference("highContrast", String(getHighContrast()));
      });

      // The root attribute selects the --reading-column width in app.css, so
      // the transcript, session header, find bar, and panels follow it.
      $effect(() => {
        const width = this.readingWidth;
        if (width === "default") {
          delete document.documentElement.dataset.readingWidth;
        } else {
          document.documentElement.dataset.readingWidth = width;
        }
      });

      $effect(() => {
        const factor = this.zoomLevel / 100;
        const request = ++zoomRequest;
        const nativeZoom = syncDesktopZoom(factor);
        if (nativeZoom) {
          document.documentElement.style.setProperty("zoom", "1");
          document.documentElement.style.setProperty("--agentsview-zoom-compensation", "1");
          void nativeZoom.then(
            () => {
              if (request === zoomRequest) {
                confirmedNativeZoom = factor;
                setCssZoom(1);
              }
            },
            () => {
              if (request !== zoomRequest) return;
              const reset = syncDesktopZoom(1);
              if (!reset) {
                setCssZoom(factor / confirmedNativeZoom);
                return;
              }
              void reset.then(
                () => {
                  if (request === zoomRequest) {
                    confirmedNativeZoom = 1;
                    setCssZoom(factor);
                  }
                },
                () => {
                  if (request === zoomRequest) setCssZoom(factor / confirmedNativeZoom);
                },
              );
            },
          );
        } else {
          setCssZoom(factor);
        }
      });

      $effect(() => {
        if (this.activeModal !== "publish") {
          this.publishTarget = null;
        }
      });

      // Initialize sidebar based on viewport width. MEDIA.medium is the same
      // 760px query the component CSS uses, so the store and stylesheets
      // agree on where mobile layout starts.
      if (typeof window !== "undefined" && typeof window.matchMedia === "function") {
        const mq = window.matchMedia(MEDIA.medium);
        this.sidebarOpen = !mq.matches;
        this.isMobileViewport = mq.matches;
        const onChange = (e: MediaQueryListEvent) => {
          this.sidebarOpen = !e.matches;
          this.isMobileViewport = e.matches;
        };
        if (mq.addEventListener) {
          mq.addEventListener("change", onChange);
        } else {
          mq.addListener(onChange);
        }
      }
    });

    // Allow parent windows to control theme via postMessage
    if (typeof window !== "undefined") {
      window.addEventListener("message", (event: MessageEvent<unknown>) => {
        const data = event.data;
        if (
          isRecord(data) &&
          data.type === "theme:set" &&
          (data.theme === "light" || data.theme === "dark")
        ) {
          this.theme = data.theme;
        }
      });
    }
  }

  /** Light, dark, then match device, the order kit-ui's ThemeToggle uses. */
  cycleTheme() {
    const next: Record<ThemeMode, ThemeMode> = { light: "dark", dark: "system", system: "light" };
    this.themeMode = next[this.themeMode];
  }

  isBlockVisible(type: BlockType): boolean {
    return this.visibleBlocks.has(type);
  }

  setBlockVisible(type: BlockType, visible: boolean) {
    if (this.visibleBlocks.has(type) !== visible) this.linkedMessage = null;
    const next = new Set(this.visibleBlocks);
    if (visible) {
      next.add(type);
    } else {
      next.delete(type);
    }
    this.visibleBlocks = next;
  }

  toggleBlock(type: BlockType) {
    this.linkedMessage = null;
    const next = new Set(this.visibleBlocks);
    if (next.has(type)) {
      next.delete(type);
    } else {
      next.add(type);
    }
    this.visibleBlocks = next;
  }

  showAllBlocks() {
    if (this.hasBlockFilters) this.linkedMessage = null;
    this.visibleBlocks = new Set(ALL_BLOCK_TYPES);
  }

  get hiddenBlockCount(): number {
    return ALL_BLOCK_TYPES.length - this.visibleBlocks.size;
  }

  /** Hidden block types in View menu order. */
  get hiddenBlocks(): BlockType[] {
    return ALL_BLOCK_TYPES.filter((type) => !this.visibleBlocks.has(type));
  }

  get hasBlockFilters(): boolean {
    return this.visibleBlocks.size < ALL_BLOCK_TYPES.length;
  }

  toggleSort() {
    this.sortNewestFirst = !this.sortNewestFirst;
  }

  cycleLayout() {
    const idx = VALID_LAYOUTS.indexOf(this.messageLayout);
    this.messageLayout = VALID_LAYOUTS[(idx + 1) % VALID_LAYOUTS.length]!;
  }

  setLayout(layout: MessageLayout) {
    this.messageLayout = layout;
  }

  setReadingWidth(width: ReadingWidth) {
    this.readingWidth = width;
  }

  setTranscriptMode(mode: TranscriptMode) {
    if (this.transcriptMode !== mode) this.linkedMessage = null;
    this.transcriptMode = mode;
  }

  toggleAlwaysShowYear() {
    this.alwaysShowYear = !this.alwaysShowYear;
  }

  toggleUnknownXmlBlocksAsPreformatted() {
    this.renderUnknownXmlBlocksAsPreformatted = !this.renderUnknownXmlBlocksAsPreformatted;
  }

  setSidebarWidth(width: number) {
    this.sidebarWidth = clampStoredSidebarWidth(width);
  }

  setVitalsWidth(width: number) {
    this.vitalsWidth = clampStoredVitalsWidth(width);
  }

  setPublishTarget(target: Exclude<PublishTarget, null>) {
    this.publishTarget = target;
  }

  clearPublishTarget() {
    this.publishTarget = null;
  }

  selectOrdinal(ordinal: number) {
    if (this.linkedMessage?.ordinal !== ordinal) this.linkedMessage = null;
    this.selectedOrdinal = ordinal;
  }

  clearSelection() {
    this.linkedMessage = null;
    this.selectedOrdinal = null;
  }

  clearScrollState() {
    this.linkedMessage = null;
    this.selectedOrdinal = null;
    this.pendingScrollOrdinal = null;
    this.pendingScrollSession = null;
    this.pendingScrollCall = null;
  }

  scrollToOrdinal(ordinal: number, sessionId?: string, call?: ScrollCall) {
    if (
      this.linkedMessage &&
      (this.linkedMessage.ordinal !== ordinal ||
        (sessionId && this.linkedMessage.sessionId !== sessionId))
    )
      this.linkedMessage = null;
    this.followLatest = false;
    this.selectedOrdinal = ordinal;
    this.pendingScrollOrdinal = ordinal;
    this.pendingScrollSession = sessionId ?? null;
    this.pendingScrollCall = call ?? null;
  }

  setFollowLatest(enabled: boolean) {
    this.followLatest = enabled;
    if (enabled) {
      this.linkedMessage = null;
      this.followLatestRequest += 1;
      this.selectedOrdinal = null;
      this.pendingScrollOrdinal = null;
      this.pendingScrollSession = null;
      this.pendingScrollCall = null;
    }
  }

  toggleFollowLatest() {
    this.setFollowLatest(!this.followLatest);
  }

  zoomIn() {
    const idx = ZOOM_STEPS.indexOf(this.zoomLevel);
    if (idx < ZOOM_STEPS.length - 1) {
      this.setZoomLevel(ZOOM_STEPS[idx + 1]!);
    }
  }

  zoomOut() {
    const idx = ZOOM_STEPS.indexOf(this.zoomLevel);
    if (idx > 0) {
      this.setZoomLevel(ZOOM_STEPS[idx - 1]!);
    }
  }

  resetZoom() {
    this.setZoomLevel(ZOOM_DEFAULT);
  }

  setZoomLevel(level: number) {
    if (!isZoomLevel(level)) return;
    this.localZoomLevel = level;
    this.zoomLevel = level;
    this.persistZoomPreference();
  }

  applyZoomDefault(level?: number) {
    this.zoomLevel =
      this.localZoomLevel ?? (level !== undefined && isZoomLevel(level) ? level : ZOOM_DEFAULT);
  }

  private persistZoomPreference() {
    if (this.zoomSetting.set(this.zoomLevel)) this.fontScaleSetting.reset();
  }

  toggleHighContrast() {
    this.highContrast = !this.highContrast;
  }

  toggleSidebar() {
    this.sidebarOpen = !this.sidebarOpen;
  }

  closeSidebar() {
    this.sidebarOpen = false;
  }

  toggleVitals() {
    this.vitalsOpen = !this.vitalsOpen;
  }

  closeVitals() {
    this.vitalsOpen = false;
  }

  toggleVitalsCalls() {
    this.vitalsCallsExpanded = !this.vitalsCallsExpanded;
  }

  toggleSignalPanel() {
    this.signalPanelOpen = !this.signalPanelOpen;
  }

  closeAll() {
    this.activeModal = null;
  }
}

export const ui = new UIStore();
