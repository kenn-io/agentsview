import { showFlash } from "@kenn-io/kit-ui";
import { downloadExport } from "../api/client.js";
import { sessions } from "../stores/sessions.svelte.js";
import { failureMessage } from "./failure.js";

export async function exportActiveSession() {
  if (!sessions.activeSessionId) return;
  try {
    await downloadExport(sessions.activeSessionId);
  } catch (error) {
    showFlash(failureMessage(error), { tone: "danger" });
  }
}
