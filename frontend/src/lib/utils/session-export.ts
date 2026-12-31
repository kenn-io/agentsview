import { showFlash } from "@kenn-io/kit-ui";
import { downloadExport } from "../api/client.js";
import { sessions } from "../stores/sessions.svelte.js";
import { failureMessage } from "./failure.js";

export async function exportActiveSession(): Promise<boolean> {
  if (!sessions.activeSessionId) return false;
  try {
    await downloadExport(sessions.activeSessionId);
    return true;
  } catch (error) {
    showFlash(failureMessage(error), { tone: "danger" });
    return false;
  }
}
