import type { SettingCodec } from "@kenn-io/kit-ui";

export function oneOf<T extends string>(values: readonly T[]): SettingCodec<T> {
  return { parse: (value) => (values.includes(value as T) ? (value as T) : undefined) };
}

export const flagCodec: SettingCodec<boolean> = {
  parse: (value) => (value === "true" ? true : value === "false" ? false : undefined),
};
