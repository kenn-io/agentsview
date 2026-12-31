import { expect, it } from "vite-plus/test";
import { render } from "@testing-library/svelte";
import { sync } from "../../stores/sync.svelte.js";
import UpdateModal from "./UpdateModal.svelte";

it("tells people to update through their install source without a command", () => {
  sync.updateAvailable = true;
  sync.latestVersion = "9.9.9";
  render(UpdateModal);

  const text = document.body.textContent;
  expect(text).toContain("Update AgentsView the way you installed it.");
  expect(text).not.toContain("agentsview update");
});
