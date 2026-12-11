import { describe, expect, it } from "vite-plus/test";

import { hidePaths } from "./hidePaths.js";

describe("hidePaths", () => {
  it("hides a Unix path inside a config error", () => {
    expect(
      hidePaths(
        "api_key_file: cannot use secret file /home/user/.agentsview/recall-api-key-ABC: parent directory is writable by group or others.",
      ),
    ).toBe(
      "api_key_file: cannot use secret file …: parent directory is writable by group or others.",
    );
  });

  it("keeps the sentence's closing period", () => {
    expect(hidePaths("Can't read /var/data/key.txt.")).toBe("Can't read ….");
  });

  it("hides a Windows path", () => {
    expect(hidePaths("Can't read C:\\Users\\user\\key.txt")).toBe("Can't read …");
  });

  it("leaves URLs and plain text alone", () => {
    const text = "Can't reach http://localhost:11434/v1 or https://api.example.test/v1/models.";
    expect(hidePaths(text)).toBe(text);
    expect(hidePaths("Enter an https:// address.")).toBe("Enter an https:// address.");
  });
});
