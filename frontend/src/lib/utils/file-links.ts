import { decodePathSegment } from "../stores/router.svelte.js";

/**
 * A `file:` URL, a drive path, or `name:line` with an optional column or end
 * line. All read as a URL scheme, so the schemes the sanitizer allows are named.
 */
const LINE_OR_DRIVE_PATH =
  /^(?:file:|[a-z]:(?:\/|\\|%5c)|(?!(?:(?:f|ht)tps?|mailto|tel|callto|sms|cid|xmpp|matrix|javascript):)[\w.+-]+:\d+(?:[:-]\d+)?(?:#|$))/i;

function isFilePathHref(href: string): boolean {
  if (LINE_OR_DRIVE_PATH.test(href)) return true;
  return !/^(?:#|\?|\/\/|[a-z][\w+.-]*:)/i.test(href);
}

/**
 * Replace each link that names a file with its text as code, followed by the
 * path when the two differ. Loading such a link would open an AgentsView page.
 */
export function replaceFileLinks(root: ParentNode): void {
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
    const path = decodePathSegment(href);
    // An image stays as it is, inside the code when text sits beside it.
    const label = text ? [code(link.textContent!)] : [...link.childNodes];
    if (text && link.querySelector("img")) label[0]!.firstChild!.replaceWith(...link.childNodes);
    link.replaceWith(...label, ...(text === path ? [] : [" ", code(path, "file-link-target")]));
  }
}
