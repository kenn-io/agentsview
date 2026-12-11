// An absolute path of two or more parts, Unix or Windows, ending before
// a space, a colon, or end-of-sentence punctuation. A URL's path follows
// its host, so it never starts a match.
const ABSOLUTE_PATH =
  /(?<![\w/\\.~-])(?:[A-Za-z]:)?[\\/](?:[^\s:\\/]+[\\/])+[^\s:\\/]*?(?=[.,;)]?(?:\s|:|$))/g;

/** Replaces absolute file paths in a server error with an ellipsis, so
 *  messages show what went wrong without where files live on disk. */
export function hidePaths(text: string): string {
  return text.replace(ABSOLUTE_PATH, "…");
}
