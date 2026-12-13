import { decodePathSegment } from "../stores/router.svelte.js";

/**
 * A `file:` URL, a drive path, or `name:line` with an optional column or end
 * line. All read as a URL scheme, so the schemes the sanitizer allows are named.
 */
export const LINE_OR_DRIVE_PATH =
  /^(?:file:|[a-z]:(?:\/|\\|%5c)|(?!(?:(?:f|ht)tps?|mailto|tel|callto|sms|cid|xmpp|matrix|javascript):)[\w.-]+:\d+(?:[:-]\d+)?(?:#|$))/i;

function isFilePathHref(href: string): boolean {
  if (LINE_OR_DRIVE_PATH.test(href)) return true;
  return !/^(?:#|\?|\/\/|[a-z][\w+.-]*:)/i.test(href);
}

/** The path a link names: decoded, and without a `file:` URL's prefix. */
function linkPath(href: string): string {
  return decodePathSegment(href).replace(/^file:(\/\/(localhost)?)?(\/?(?=[a-z]:)|(?=\/))/i, "");
}

/**
 * Replace each link that names a file with its text as code, followed by the
 * path when the two differ. Loading such a link would open an AgentsView page.
 */
export function replaceFileLinks(root: HTMLElement): void {
  for (const link of root.querySelectorAll("a[href]")) {
    const href = link.getAttribute("href")!.trim();
    if (!href || !isFilePathHref(href)) continue;

    const code = (value: string, className = "") => {
      const element = link.ownerDocument.createElement("code");
      element.textContent = value;
      if (className) element.className = className;
      return element;
    };
    const text = link.textContent!.trim();
    const path = linkPath(href);
    // A link around an image has no text, so the image stays as it is.
    const label = text ? [code(link.textContent!)] : [...link.childNodes];
    const matches = text === path || text === decodePathSegment(href);
    link.replaceWith(...label, ...(matches ? [] : [" ", code(path, "file-link-target")]));
  }
}
