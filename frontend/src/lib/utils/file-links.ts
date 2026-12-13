import { mount, unmount } from "svelte";
import { CopyButton } from "@kenn-io/kit-ui";
import { m } from "../i18n/index.js";

/** A drive path, or `name.ext:line[:column]`. Both read as a URL scheme. */
export const LINE_OR_DRIVE_PATH = /^(?:[a-z]:(?:\/|\\|%5c)|[\w.-]+\.\w+:\d+(?::\d+)?$)/i;

function isFilePathHref(href: string): boolean {
  if (LINE_OR_DRIVE_PATH.test(href)) return true;
  return !href.startsWith("#") && !href.startsWith("//") && !URL.canParse(href);
}

function decodePath(href: string): string {
  try {
    return decodeURIComponent(href);
  } catch {
    return href;
  }
}

/**
 * Action: a click on a markdown link that names a file shows the path beside
 * the link instead of loading it as an AgentsView page.
 */
export function revealFileLinks(node: HTMLElement) {
  const buttons: ReturnType<typeof mount>[] = [];

  function handleClick(event: MouseEvent) {
    const link = (event.target as Element).closest(".markdown a[href]");
    const href = link?.getAttribute("href");
    if (!link || !href || !isFilePathHref(href)) return;
    event.preventDefault();
    if (link.nextElementSibling?.classList.contains("file-link-path")) return;

    const path = decodePath(href);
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
  return {
    destroy() {
      node.removeEventListener("click", handleClick);
      for (const button of buttons) void unmount(button);
    },
  };
}
