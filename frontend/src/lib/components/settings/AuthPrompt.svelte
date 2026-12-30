<script lang="ts">
  import { Button, TextInput } from "@kenn-io/kit-ui";
  import { m } from "../../i18n/index.js";
  import { remoteChange } from "../../stores/remoteChange.svelte.js";
</script>

<h2>{m.app_auth_title()}</h2>
<p>{m.app_auth_description()}</p>
<form
  onsubmit={(event) => {
    event.preventDefault();
    void remoteChange.authenticate();
  }}
>
  <TextInput
    type="password"
    block
    ariaLabel={m.app_auth_placeholder()}
    placeholder={m.app_auth_placeholder()}
    bind:value={remoteChange.token}
  />
  <Button
    type="submit"
    tone="info"
    surface="solid"
    label={m.app_auth_authenticate()}
    disabled={remoteChange.pending || !remoteChange.token.trim()}
  />
</form>
<Button
  surface="outline"
  label={m.app_auth_disconnect_reset()}
  disabled={remoteChange.pending}
  onclick={remoteChange.reset}
/>

<style>
  h2 {
    font-size: 18px;
    margin: 0 0 var(--space-2);
  }

  p {
    font-size: 13px;
    color: var(--text-muted);
    margin: 0 auto var(--space-5);
    max-width: 400px;
  }

  form {
    display: flex;
    gap: var(--space-2);
    max-width: 400px;
    margin: 0 auto var(--space-3);
  }
</style>
