import type { DbInsight } from "../api/generated/index.js";

export function makeInsight(overrides: Partial<DbInsight> = {}): DbInsight {
  return {
    id: 1,
    type: "daily_activity",
    date_from: "2025-01-15",
    date_to: "2025-01-15",
    project: null,
    agent: "claude",
    model: "claude-sonnet-4-20250514",
    prompt: null,
    content: "# Summary\nThings happened.",
    created_at: "2025-01-15T12:00:00.000Z",
    ...overrides,
  };
}
