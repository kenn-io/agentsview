/** A key pressed while an input method composes: Chrome flags it, Safari sends key code 229. */
export function composingKeydowns(key: string): KeyboardEvent[] {
  return [{ isComposing: true }, { keyCode: 229 }].map(
    (init) => new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true, ...init }),
  );
}
