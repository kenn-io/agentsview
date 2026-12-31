/** Whether a width media query matches a window of this width. */
export function matchesWidth(query: string, width: number): boolean {
  const min = /min-width:\s*(\d+)px/.exec(query);
  const max = /max-width:\s*(\d+)px/.exec(query);
  if (!min && !max) return false;
  return (!min || width >= Number(min[1])) && (!max || width <= Number(max[1]));
}

/** Answers width media queries as a window of this width would. The
 * caller restores the original `window.matchMedia`. */
export function stubMatchMediaWidth(width: number): void {
  window.matchMedia = ((query: string) => {
    return {
      matches: matchesWidth(query, width),
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    } as unknown as MediaQueryList;
  }) as typeof window.matchMedia;
}
