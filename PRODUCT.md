---
type: Explanation
title: "Product"
description: "Describe AgentsView users, product direction, and interface expectations."
generated: { by: claude-code/claude-opus-5-5, at: "2026-12-08T15:08:04Z" }
---
# Product

## Register

product

## Users

agentsview is for developers who run multiple AI coding agents and need to
inspect, search, compare, and audit their local session history. They are
usually in a debugging, review, or cost-monitoring workflow where dense,
trustworthy data is more useful than promotional framing.

## Product Purpose

agentsview syncs agent session files into a local archive and serves a fast web
UI for browsing sessions, searching transcripts, tracking usage, and reviewing
costs across projects, models, and agents. Success means users can understand
what happened across their agent runs without sending data to an external
account or re-parsing raw files by hand.

## Brand Personality

Local-first, technical, focused. The interface should feel like an operational
tool: direct, compact, and calm enough for repeated daily use.

## Anti-references

Avoid marketing-site hero patterns, decorative SaaS dashboards, vague
assistant-themed illustrations, and visual treatments that make local developer
data feel like a hosted analytics product. Avoid hiding density behind oversized
cards or ornamental motion.

## Design Principles

- Put the session data first.
- Preserve local-first trust.
- Keep repeated workflows compact and predictable.
- Make freshness, filtering, and state legible.
- Prefer familiar product affordances over novelty.

## Accessibility & Inclusion

agentsview targets [WCAG 2.2](https://www.w3.org/TR/WCAG22/) level AA in light,
dark, and high-contrast themes, at every interface zoom level the app offers.

`frontend/e2e/axe-routes.spec.ts` runs axe-core against every main route with
the WCAG 2.2 A and AA rules and fails on any serious or critical violation, with
two documented exceptions: a kit-ui gap on `StatusDot` that
[DESIGN.md](DESIGN.md#known-kit-ui-gaps-tracked-upstream) tracks with its
removal condition, and the sidebar gutter buttons described under Main routes.
`frontend/e2e/appearance-a11y.spec.ts` and `frontend/e2e/text-contrast.spec.ts`
cover zoom and contrast cases that axe cannot see. Automated checks catch only
part of WCAG, so review new controls with a keyboard and a screen reader too.

### Everywhere

- Every control works from the keyboard. Tab moves between controls and
  composite widgets; inside a composite widget such as the command palette's
  results, arrow keys move between items. Enter or Space activates. Focus is
  always visible, and its order follows the reading order.
- A control's accessible name contains its visible text, so speech input can
  find it. Icon-only controls carry a localized `aria-label`.
- Interactive elements are never nested inside each other. A row with a primary
  action and secondary buttons makes the primary action its own link or
  button.
- Click targets are at least 24 by 24 CSS pixels, or have that much clear space
  around them. Dense rows can keep a small look by growing the hit box with
  padding and a matching negative margin.
- Text meets 4.5:1 contrast, and status marks and focus rings meet 3:1.
- Hover-only detail, such as chart tooltips, is also exposed as visible text, an
  accessible name, or a screen-reader table.
- Overlays (command palette, menus, dialogs) close with Escape.
- Transitions respect `prefers-reduced-motion`. Chart labels stay visible at
  every supported viewport size.

### Main routes

- **Sessions list:** each session row is one link to the session. Its expand
  toggle, select checkbox, and star are separate controls beside the link, and
  its actions open from the context menu. The gutter's star and expand buttons
  are smaller than 24px because they share a 42px row; the context menu offers
  both at full size, the equivalent-control exception in WCAG 2.5.8. `[` and
  `]` move between sessions.
- **Session transcript:** the header's copy, grade, and usage controls are
  buttons named by their visible text. Long tool previews are focusable
  scrolling regions with a label. Folded harness instructions, such as
  `<t3_code_instructions ... />`, are rows of muted text at the text's own
  line height, so adjacent folds are shorter than 24px and have no clear space
  between them. That is a deliberate exception: they are injected noise to
  read past, and a full-size target would give them the emphasis they exist to
  drop. Each is still a keyboard-reachable `summary` with an accessible name.
- **Command palette** (`Ctrl+K` or `Cmd+K`): a modal dialog. The search box is a
  combobox; arrow keys move through the results, Enter opens one, and the
  right arrow reaches its copy-ID button.
- **Analytics, Usage, Activity, Quality:** rows that filter or open something
  are buttons. Charts expose their numbers as accessible names or a
  screen-reader table, the hour-of-week heatmap provides full-size day and
  hour pickers alongside a roving-tabindex grid, and selection controls have
  keyboard equivalents.
- **Settings, Data, Recent edits, Pinned, Trash, Recall, Friction:** standard
  forms and tables, named by their headings.

Known gaps and their removal conditions are tracked in
[DESIGN.md](DESIGN.md#known-kit-ui-gaps-tracked-upstream).
