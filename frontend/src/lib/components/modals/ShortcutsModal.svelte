<script lang="ts">
  import { ShortcutSheet } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { ui } from "../../stores/ui.svelte.js";
  import { sync } from "../../stores/sync.svelte.js";

  const isMac = navigator.platform.toUpperCase().includes("MAC");
  const mod = isMac ? "⌘" : "Ctrl";
  const escapeKey = isMac ? "⎋" : "Esc";
  const deleteKey = isMac ? "⌫" : "Del";

  // Four labelled families. On desktop the zoom shortcuts join Actions.
  const groups = $derived([
    {
      title: m.shortcuts_group_navigation(),
      items: [
        { label: m.shortcuts_open_command_palette(), keys: [mod, "K"] },
        { label: m.shortcuts_find_in_session(), keys: [mod, "F"], alternate: ["/"] },
        { label: m.shortcuts_go_to_session(), keys: [mod, "G"] },
        { label: m.shortcuts_close_palette(), keys: [escapeKey] },
      ],
    },
    {
      title: m.shortcuts_group_messages(),
      items: [
        { label: m.shortcuts_next_message(), keys: ["j"], alternate: ["\u2193"] },
        { label: m.shortcuts_prev_message(), keys: ["k"], alternate: ["\u2191"] },
        { label: m.shortcuts_next_user_prompt(), keys: ["Shift", "J"] },
        { label: m.shortcuts_prev_user_prompt(), keys: ["Shift", "K"] },
        { label: m.shortcuts_toggle_session_toc(), keys: ["t"] },
      ],
    },
    {
      title: m.shortcuts_group_sessions(),
      items: [
        { label: m.shortcuts_next_session(), keys: ["]"] },
        { label: m.shortcuts_prev_session(), keys: ["["] },
      ],
    },
    {
      title: m.shortcuts_group_actions(),
      items: [
        { label: m.shortcuts_toggle_sort(), keys: ["o"] },
        { label: m.shortcuts_cycle_layout(), keys: ["l"] },
        { label: m.shortcuts_trigger_sync(), keys: ["r"] },
        { label: m.shortcuts_star_session(), keys: ["s"] },
        { label: m.shortcuts_export_session(), keys: ["e"] },
        { label: m.shortcuts_publish_gist(), keys: ["p"] },
        { label: m.shortcuts_copy_resume(), keys: ["c"] },
        { label: m.shortcuts_delete_session(), keys: [deleteKey] },
        { label: m.shortcuts_show_modal(), keys: ["?"] },
        ...(sync.isDesktop
          ? [
              { label: m.shortcuts_zoom_in(), keys: [mod, "+"] },
              { label: m.shortcuts_zoom_out(), keys: [mod, "-"] },
              { label: m.shortcuts_reset_zoom(), keys: [mod, "0"] },
            ]
          : []),
      ],
    },
  ]);
</script>

<ShortcutSheet
  {groups}
  title={m.shortcuts_title()}
  closeLabel={m.shortcuts_close()}
  searchPlaceholder={m.shortcuts_search()}
  searchLabel={m.shortcuts_search()}
  clearLabel={m.settings_search_clear()}
  alternateLabel={m.shortcuts_or()}
  emptyTitle={m.shortcuts_no_match()}
  onclose={() => (ui.activeModal = null)}
/>
