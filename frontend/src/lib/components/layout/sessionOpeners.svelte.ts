import type { Session } from "../../api/types.js";
import { SessionsService, type ResumeRequest } from "../../api/generated/index";
import { isAbortError } from "../../api/runtime.js";
import { m } from "../../i18n/index.js";
import { messages as messagesStore } from "../../stores/messages.svelte.js";
import { sync } from "../../stores/sync.svelte.js";
import { claudeCodeLink } from "../../utils/claude.js";
import { copyToClipboard } from "../../utils/clipboard.js";
import { codexDesktopLink } from "../../utils/codex.js";
import { LatestRead } from "../../utils/latest-read.js";
import {
  buildResumeCommand,
  formatResumeResponseCommand,
  canResumeSession,
  reportTranscriptGone,
} from "../../utils/resume.js";

interface SessionDirectoryResponse {
  path: string;
}

function resumeFallbackFailure(agent: string): string {
  return agent === "antigravity-cli"
    ? m.session_breadcrumb_failed()
    : m.session_breadcrumb_not_supported();
}

/**
 * State and actions behind the session header's Resume/Open menu: the
 * session's directory, copyable resume command, browser deep links, and the
 * feedback the trigger shows after an action. The header renders the menu in
 * one of two places depending on its width, so the state lives here rather
 * than in the menu component, and survives the move. Create it while a
 * component initializes; its reads stop when that component is destroyed.
 */
export class SessionOpeners {
  menuOpen = $state(false);
  feedback = $state("");
  feedbackKind = $state<"success" | "error">("success");
  sessionDir = $state<string | null>(null);

  private feedbackTimer: ReturnType<typeof setTimeout> | undefined;
  private readonly directoryRead = new LatestRead();
  private resolvedSessionDirId: string | null = null;
  private pendingSessionDirId: string | null = null;
  private readonly getSession: () => Session | undefined;

  constructor(getSession: () => Session | undefined) {
    this.getSession = getSession;
    $effect(() => this.readDirectory());
    $effect(() => () => {
      this.directoryRead.cancel();
    });
  }

  private readonly session = $derived.by(() => this.getSession());

  // Remote sessions have host-prefixed IDs (host~rawID).
  readonly isLocal = $derived(!this.session?.id.includes("~"));

  readonly codexLink = $derived(
    this.session ? codexDesktopLink(this.session.agent, this.session.id) : null,
  );

  readonly claudeLink = $derived(
    this.session?.agent === "claude" && this.isLocal ? claudeCodeLink(this.sessionDir) : null,
  );

  readonly canCopyCommand = $derived(this.session ? canResumeSession(this.session) : false);

  readonly showDropdown = $derived(
    sync.hostSessionActionsAvailable &&
      (this.canCopyCommand ||
        (this.codexLink ?? this.claudeLink) !== null ||
        (this.isLocal && this.sessionDir !== null && !!this.session?.file_path)),
  );

  toggleMenu() {
    this.menuOpen = !this.menuOpen;
  }

  private readDirectory() {
    const session = this.getSession();
    if (!session) {
      this.directoryRead.cancel();
      this.sessionDir = null;
      this.resolvedSessionDirId = null;
      this.pendingSessionDirId = null;
      return;
    }
    const id = session.id;
    if (id === this.resolvedSessionDirId || id === this.pendingSessionDirId) return;
    const signal = this.directoryRead.begin();
    this.pendingSessionDirId = id;
    this.sessionDir = null;
    SessionsService.getApiV1SessionsByIdDirectory({ id }, { signal })
      .then(({ path }) => {
        if (this.getSession()?.id === id && this.directoryRead.isCurrent(signal)) {
          this.sessionDir = (path as SessionDirectoryResponse["path"]) || null;
          this.resolvedSessionDirId = id;
        }
      })
      .catch((e) => {
        if (isAbortError(e)) return;
        // Don't cache the ID on failure so the next
        // session refresh retries the lookup.
      })
      .finally(() => {
        if (this.directoryRead.finish(signal) && this.pendingSessionDirId === id) {
          this.pendingSessionDirId = null;
        }
      });
  }

  private showFeedback(msg: string, kind: "success" | "error" = "success") {
    this.feedback = msg;
    this.feedbackKind = kind;
    clearTimeout(this.feedbackTimer);
    this.feedbackTimer = setTimeout(() => {
      this.feedback = "";
    }, 2000);
  }

  // Copies the resume command built in the browser, for when the server
  // could not return one. The model comes from the session the request was
  // for, even if another session opened while it ran.
  private async copyLocalResumeCommand(session: Session) {
    const cmd = buildResumeCommand(session.agent, session.id, {
      model: messagesStore.resumeModelFor(session.id),
    });
    if (cmd) {
      const ok = await copyToClipboard(cmd);
      this.showFeedback(
        ok ? m.session_breadcrumb_command_copied() : m.session_breadcrumb_failed(),
        ok ? "success" : "error",
      );
    } else {
      this.showFeedback(resumeFallbackFailure(session.agent), "error");
    }
  }

  async copyResumeCommand() {
    const session = this.getSession();
    if (!session) return;
    this.menuOpen = false;
    try {
      const resp = await SessionsService.postApiV1SessionsByIdResume(
        { id: session.id },
        {} satisfies ResumeRequest,
      );
      if (resp.command) {
        const cmd = formatResumeResponseCommand(session.agent, resp);
        const ok = cmd ? await copyToClipboard(cmd) : false;
        this.showFeedback(
          ok ? m.session_breadcrumb_command_copied() : m.session_breadcrumb_failed(),
          ok ? "success" : "error",
        );
        return;
      }
    } catch (error) {
      if (reportTranscriptGone(error)) return;
      // Fall back to local build.
    }
    await this.copyLocalResumeCommand(session);
  }

  async copyFilePath() {
    this.menuOpen = false;
    if (!this.sessionDir) {
      this.showFeedback(m.session_breadcrumb_no_path_available(), "error");
      return;
    }
    const ok = await copyToClipboard(this.sessionDir);
    this.showFeedback(
      ok ? m.session_breadcrumb_path_copied() : m.session_breadcrumb_failed(),
      ok ? "success" : "error",
    );
  }
}
