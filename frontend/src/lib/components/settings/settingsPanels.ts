import type { Component } from "svelte";
import { m } from "../../i18n/index.js";
import {
  GlobeIcon,
  LightbulbIcon,
  LockIcon,
  PaletteIcon,
  PlugIcon,
  RefreshCwIcon,
  SparklesIcon,
  SettingsIcon,
} from "../../icons.js";
import GithubIcon from "../shared/GithubIcon.svelte";

export type SettingsPanelId =
  | "appearance"
  | "general"
  | "agent-directories"
  | "sync"
  | "tool-result-images"
  | "embeddings"
  | "recall"
  | "github"
  | "remote-access";

export const movedSettingsPanels = new Map([
  ["language", "general"],
  ["date-ranges", "general"],
  ["terminal", "general"],
]);

export interface SettingsPanelMeta {
  id: SettingsPanelId;
  label: string;
  title: string;
  description: string;
  group: string;
  keywords: string;
  /** Shown before the label in the settings navigation. */
  icon: Component;
}

export function settingsPanels(): SettingsPanelMeta[] {
  const preferences = m.settings_group_preferences();
  const data = m.settings_group_data();
  const connections = m.settings_group_connections();

  return [
    {
      id: "appearance",
      icon: PaletteIcon,
      label: m.appearance_title(),
      title: m.appearance_title(),
      description: m.appearance_description(),
      group: preferences,
      // The multi-word control labels, so searching a setting by the
      // name it shows finds this panel in every locale.
      keywords: [
        m.settings_search_keywords_appearance(),
        m.appearance_message_layout(),
        m.appearance_reading_width(),
        m.appearance_always_show_year(),
      ].join(" "),
    },
    {
      id: "general",
      icon: SettingsIcon,
      label: m.settings_general_title(),
      title: m.settings_general_title(),
      description: m.settings_general_description(),
      group: preferences,
      keywords: [
        m.settings_search_keywords_language(),
        m.settings_search_keywords_date_ranges(),
        m.settings_search_keywords_terminal(),
        m.settings_language_description(),
        m.settings_date_ranges_description(),
        m.settings_terminal_description(),
        m.settings_language_title(),
        m.settings_date_ranges_title(),
        m.settings_terminal_title(),
      ].join(" "),
    },
    {
      id: "agent-directories",
      icon: PlugIcon,
      label: m.settings_session_providers_title(),
      title: m.settings_session_providers_title(),
      description: m.settings_session_providers_description(),
      group: data,
      keywords: m.settings_search_keywords_agent_directories(),
    },
    {
      id: "sync",
      icon: RefreshCwIcon,
      label: m.settings_sync_title(),
      title: m.settings_sync_title(),
      description: m.settings_sync_description(),
      group: data,
      keywords: [
        m.settings_search_keywords_sync(),
        m.settings_sync_open(),
        m.settings_sync_background(),
      ].join(" "),
    },
    {
      id: "tool-result-images",
      icon: LockIcon,
      label: m.settings_privacy_storage_title(),
      title: m.settings_privacy_storage_title(),
      description: m.settings_privacy_storage_description(),
      group: data,
      keywords: [
        m.settings_search_keywords_privacy_storage(),
        m.settings_privacy_content_label(),
        m.settings_privacy_blocked_label(),
        m.settings_privacy_collect_label(),
        m.settings_tool_images_title(),
      ].join(" "),
    },
    {
      id: "embeddings",
      icon: SparklesIcon,
      label: m.meaning_name(),
      title: m.meaning_name(),
      description: m.settings_embeddings_description(),
      group: data,
      keywords: [
        m.settings_search_keywords_embeddings(),
        m.settings_embeddings_title(),
        m.settings_search_previous_embeddings_description(),
      ].join(" "),
    },
    {
      id: "recall",
      icon: LightbulbIcon,
      label: m.nav_recall(),
      title: m.nav_recall(),
      description: m.settings_recall_description(),
      group: data,
      keywords: [
        m.settings_search_keywords_recall(),
        m.settings_recall_server_label(),
        m.settings_recall_model_label(),
      ].join(" "),
    },
    {
      id: "github",
      icon: GithubIcon,
      label: m.settings_nav_github(),
      title: m.settings_github_title(),
      description: m.settings_github_description(),
      group: connections,
      keywords: m.settings_search_keywords_github(),
    },
    {
      id: "remote-access",
      icon: GlobeIcon,
      label: m.settings_nav_remote_access(),
      title: m.settings_remote_title(),
      description: m.settings_remote_description(),
      group: connections,
      keywords: m.settings_search_keywords_remote_access(),
    },
  ];
}
