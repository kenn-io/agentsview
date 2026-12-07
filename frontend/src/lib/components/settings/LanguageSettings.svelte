<script lang="ts">
  import { m } from "../../i18n/index.js";
  import {
    SUPPORTED_LOCALES,
    chooseInitialLocale,
    getLocale,
    setLocale,
    type SupportedLocale,
  } from "../../i18n/index.js";
  import { Typeahead, type TypeaheadOption } from "@kenn-io/kit-ui";

  let { beforeChange }: { beforeChange?: () => void } = $props();

  function currentLocale(): SupportedLocale {
    return chooseInitialLocale();
  }

  let selectedLocale = $state<SupportedLocale>(currentLocale());

  const localeOptions: TypeaheadOption[] = $derived([
    {
      name: "en",
      label: m.settings_language_english(),
    },
    {
      name: "zh-CN",
      label: m.settings_language_simplified_chinese(),
    },
    {
      name: "zh-TW",
      label: m.settings_language_traditional_chinese(),
    },
    {
      name: "ko",
      label: m.settings_language_korean(),
    },
    {
      name: "fr",
      label: m.settings_language_french(),
    },
    {
      name: "ja",
      label: m.settings_language_japanese(),
    },
    {
      name: "az",
      label: m.settings_language_azerbaijani(),
    },
    {
      name: "es",
      label: m.settings_language_spanish(),
    },
  ]);

  function handleLocaleSelect(value: string) {
    if (!SUPPORTED_LOCALES.includes(value as SupportedLocale)) return;
    const locale = value as SupportedLocale;
    if (locale !== getLocale()) beforeChange?.();
    selectedLocale = locale;
    setLocale(locale);
  }
</script>

<div class="setting-row">
  <span class="setting-label">{m.settings_language_label()}</span>
  <Typeahead
    options={localeOptions}
    value={selectedLocale}
    fallbackLabel={m.settings_language_english()}
    placeholder={m.settings_language_label()}
    title={m.settings_language_label()}
    emptyLabel={m.settings_language_no_results()}
    onselect={handleLocaleSelect}
  />
</div>
