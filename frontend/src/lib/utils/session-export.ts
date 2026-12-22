import { downloadExport } from "../api/client.js";
import { sessions } from "../stores/sessions.svelte.js";

export async function exportActiveSession() {
  if (!sessions.activeSessionId) return;
  try {
    await downloadExport(sessions.activeSessionId);
  } catch (error) {
    console.error("Export failed:", error);
  }
}
