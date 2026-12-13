import { mount, unmount } from "svelte";
import { CopyButton } from "@kenn-io/kit-ui";
import { m } from "../i18n/index.js";
import { decodePathSegment } from "../stores/router.svelte.js";

/**
 * A `file:` URL, a drive path, or `name:line` with an optional column or end
 * line. All read as a URL scheme, so the schemes the sanitizer allows are named.
 */
export const LINE_OR_DRIVE_PATH =
  /^(?:file:|[a-z]:(?:\/|\\|%5c)|(?!(?:(?:f|ht)tps?|mailto|tel|callto|sms|cid|xmpp|matrix|javascript):)[\w.-]+:\d+(?:[:-]\d+)?(?:#|$))/i;

function isFilePathHref(href: string): boolean {
  if (LINE_OR_DRIVE_PATH.test(href)) return true;
  return !/^(?:#|\?|\/\/)/.test(href) && !URL.canParse(href);
}

/** The path a link names: decoded, and without a `file:` URL's prefix. */
function linkPath(href: string): string {
  return decodePathSegment(href)
    .replace(/^file:(?:\/\/(?:localhost)?)?(?=\/)/i, "")
    .replace(/^\/(?=[a-z]:)/i, "");
}

/**
 * Action: a click on a markdown link that names a file shows the path beside
 * the link instead of loading it as an AgentsView page.
 */
export function revealFileLinks(node: HTMLElement) {
  const buttons: ReturnType<typeof mount>[] = [];

  function handleClick(event: MouseEvent) {
    // auxclick also fires for the right button, which keeps its context menu.
    if (event.type === "auxclick" && event.button !== 1) return;
    const link = (event.target as Element).closest(".markdown a[href]");
    const href = link?.getAttribute("href");
    if (!link || !href || !isFilePathHref(href)) return;
    event.preventDefault();
    if (link.nextElementSibling?.classList.contains("file-link-path")) return;

    const path = linkPath(href);
    const reveal = document.createElement("span");
    reveal.className = "file-link-path";
    const input = document.createElement("input");
    input.readOnly = true;
    input.value = path;
    input.style.width = `${path.length}ch`; // exact in the monospace font
    input.setAttribute("aria-label", path);
    reveal.append(input);
    link.after(reveal);
    buttons.push(
      mount(CopyButton, {
        target: reveal,
        props: {
          text: path,
          ariaLabel: m.message_content_copy_path(),
          title: m.message_content_copy_path(),
          copiedAriaLabel: m.message_content_copied(),
          copiedTitle: m.message_content_copied(),
        },
      }),
    );
  }

  node.addEventListener("click", handleClick);
  node.addEventListener("auxclick", handleClick);
  return {
    destroy() {
      node.removeEventListener("click", handleClick);
      node.removeEventListener("auxclick", handleClick);
      for (const button of buttons) void unmount(button);
    },
  };
}
