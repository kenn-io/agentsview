---
title: Recent Edits
description: Find recent edit attempts and the last completed edit for each file
---

Open **Recent Edits** from the header or go to `/recent-edits` to see which
files your agents tried to change. Expand a file to find the last completed
edit or select an attempt to open the exact message in its session.

![Recent Edits feed](/docs/assets/generated/screenshots/recent-edits.png)

## What it shows

Recent Edits collects every tool call in the Edit or Write category that
recorded a file path, including tools such as `Edit`, `Write`, `NotebookEdit`,
and `apply_patch`, and groups them by `(project, file path)`. Each file row
shows:

- The project and file path, with the full path on hover.
- The number of attempts, including failures.
- The time of the latest attempt, with an X if it failed.

Some agents, such as Codex, record relative paths; AgentsView resolves these
against the session's working folder, so a file edited by several agents in a
project gets one row with its full path. Windows paths that differ only in
letter case or slash direction also share a row.

Files appear in order of their latest attempt. When one message includes
several calls, the later call ranks first.

## Open an edit

Expand a file to see its 20 most recent calls, newest first. Each shows the
tool, session, and time. **Failed** marks a recorded failure. **No outcome**
means the last result recorded neither completion nor failure, for example
because the tool was still running or no result arrived.

If the latest attempt failed or has no outcome, the summary identifies the
last completed edit, even if it falls outside the 20 calls shown. If none
completed, the summary says so. Completion reflects the tool's report.
AgentsView does not check the file on disk.

If the edit changed after the list loaded, a notice appears instead. Select
**Reload list** and choose the edit again.

## Filter and page

Enter any part of a directory or filename in **Filter by file path**. The
filter ignores case, so `CAFÉ` finds `café.md` in a local archive. It treats
`%` and `_` as literal characters.

The feed honors the header's **project filter**. Pick a project to limit the
feed to files in that project, or clear the filter to see files across all
projects. Results are paged, and you can select **Load more** to fetch the next
set of files.

The feed loads when you open the page, when you change the project filter, and
when you select **Reload list**. It does not reload automatically as new
sessions sync, so the list stays stable while you read it. Select **Reload
list** to pull in the latest edits.

## API

The page uses `GET /api/v1/recent-edits` with `limit`, `offset`, `project`, and
`search`. The endpoint defaults to Edit and Write calls. Pass `category=Read`
to list reads instead.

In API version 82, each call has an `outcome` of `completed`, `errored`, or
`unknown`. A recorded result with an empty status counts as completed, as
some tools omit the status on completion. A missing result is unknown. Older
Codex patch results whose source files are gone can still appear completed when
they failed.

For each project and path, `last_session_id`, `last_activity_at`, and
`last_outcome` describe the latest attempt. `last_completed_session_id` and
`last_completed_at` identify the latest completed call. They are absent if
no call completed. Timestamps are omitted when unavailable.

The `calls` list includes up to 20 matching calls. When `calls_truncated` is
true, `call_count`, `session_count`, and the completion summary still cover
all matching calls.
