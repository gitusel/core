<script>
  import { t } from '../../stores/i18n.svelte.js';
  import DescriptionText from '../../components/DescriptionText.svelte';
  import TextField from '../../components/TextField.svelte';
  import Toggle from '../../components/Toggle.svelte';
  import SelectField from '../../components/SelectField.svelte';

  let {
    channelId,
    formData = $bindable({
      tenant_id: '',
      client_id: '',
      client_secret: '',
      secret_stored: false,
      team_id: '',
      channel_graph_id: '',
      workspace_id: 0,
      initial_status_id: 0,
      webhook_secret: '',
      webhook_secret_stored: false,
      base_url: '',
      token_url: '',
      direction: 'both',
      enabled: false
    }),
    workspaces = []
  } = $props();

  let workspaceOptions = $derived(
    workspaces.map((w) => ({ value: String(w.id), label: w.name }))
  );

  export function getConfig() {
    return {
      graph_tenant_id: formData.tenant_id.trim(),
      graph_client_id: formData.client_id.trim(),
      // Blank means keep the stored ciphertext. JSON null is the explicit clear.
      graph_client_secret: formData.client_secret || undefined,
      teams_team_id: formData.team_id.trim(),
      teams_channel_id: formData.channel_graph_id.trim(),
      teams_workspace_id: Number(formData.workspace_id) || 0,
      teams_initial_status_id: Number(formData.initial_status_id) || 0,
      teams_webhook_secret: formData.webhook_secret || undefined,
      // Blank means the standard Microsoft 365 cloud endpoints.
      graph_base_url: formData.base_url?.trim() || '',
      graph_token_url: formData.token_url?.trim() || '',
      direction: formData.direction
    };
  }

  export function validate() {
    if (!formData.tenant_id?.trim() || !formData.client_id?.trim()) {
      return { valid: false, message: t('channel.graphFieldsRequired') };
    }
    if (!formData.client_secret?.trim() && !formData.secret_stored) {
      return { valid: false, message: t('channel.clientSecretRequired') };
    }
    if (!formData.team_id?.trim() || !formData.channel_graph_id?.trim()) {
      return { valid: false, message: t('channel.teamsIdsRequired') };
    }
    if (!(Number(formData.workspace_id) > 0)) {
      return { valid: false, message: t('channel.teamsWorkspaceRequired') };
    }
    if (!formData.webhook_secret?.trim() && !formData.webhook_secret_stored) {
      return { valid: false, message: t('channel.teamsWebhookSecretRequired') };
    }
    return { valid: true };
  }

  export function clearSecrets() {
    if (formData.client_secret) formData.secret_stored = true;
    formData.client_secret = '';
    if (formData.webhook_secret) formData.webhook_secret_stored = true;
    formData.webhook_secret = '';
  }
</script>

<div class="pt-6 border-t" style="border-color: var(--ds-border);">
  <h4 class="text-sm font-semibold mb-4" style="color: var(--ds-text);">{t('channel.teamsConfiguration')}</h4>
  <DescriptionText>{t('channel.teamsHelp')}</DescriptionText>

  <div class="space-y-6 mt-4">
    <div class="space-y-4">
      <TextField
        label={t('channel.tenantId')}
        required
        labelColor="default"
        placeholder="directory-tenant-id"
        dataTestid="teams-tenant-id"
        bind:value={formData.tenant_id}
      />
      <TextField
        label={t('channel.clientId')}
        required
        labelColor="default"
        placeholder="application-client-id"
        dataTestid="teams-client-id"
        bind:value={formData.client_id}
      />
      <div>
        <TextField
          label={t('channel.clientSecret')}
          labelColor="default"
          type="password"
          placeholder={formData.secret_stored ? t('channel.leaveBlankToKeep') : t('channel.secretPlaceholder')}
          dataTestid="teams-client-secret"
          bind:value={formData.client_secret}
        />
        {#if formData.secret_stored && !formData.client_secret}
          <DescriptionText>{t('channel.secretSaved')}</DescriptionText>
        {/if}
      </div>
    </div>

    <div class="pt-4 border-t space-y-4" style="border-color: var(--ds-border);">
      <h5 class="text-sm font-semibold" style="color: var(--ds-text);">{t('channel.teamsTarget')}</h5>
      <TextField
        label={t('channel.teamsTeamId')}
        required
        labelColor="default"
        placeholder="00000000-0000-0000-0000-000000000000"
        dataTestid="teams-team-id"
        bind:value={formData.team_id}
      />
      <TextField
        label={t('channel.teamsChannelId')}
        required
        labelColor="default"
        placeholder="19:...@thread.tacv2"
        dataTestid="teams-channel-id"
        bind:value={formData.channel_graph_id}
      />
      <SelectField
        label={t('channel.teamsWorkspaceId')}
        required
        labelColor="default"
        id="teams-workspace-id"
        placeholder={t('channel.selectWorkspace')}
        options={workspaceOptions}
        value={formData.workspace_id ? String(formData.workspace_id) : ''}
        onchange={(value) => { formData.workspace_id = Number(value) || 0; }}
      />
      <TextField
        label={t('channel.teamsInitialStatusId')}
        labelColor="default"
        type="number"
        dataTestid="teams-initial-status-id"
        bind:value={formData.initial_status_id}
      />
    </div>

    <div class="pt-4 border-t space-y-4" style="border-color: var(--ds-border);">
      <h5 class="text-sm font-semibold" style="color: var(--ds-text);">{t('channel.teamsRelay')}</h5>
      <div>
        <TextField
          label={t('channel.teamsWebhookSecret')}
          labelColor="default"
          type="password"
          placeholder={formData.webhook_secret_stored ? t('channel.leaveBlankToKeep') : t('channel.secretPlaceholder')}
          dataTestid="teams-webhook-secret"
          bind:value={formData.webhook_secret}
        />
        {#if formData.webhook_secret_stored && !formData.webhook_secret}
          <DescriptionText>{t('channel.secretSaved')}</DescriptionText>
        {/if}
      </div>
      <DescriptionText>{t('channel.teamsRelayHelp')}</DescriptionText>
    </div>

    <div class="pt-4 border-t" style="border-color: var(--ds-border);">
      <SelectField
        label={t('channel.teamsDirection')}
        labelColor="default"
        id="teams-direction"
        options={[
          { value: 'inbound', label: t('channel.teamsDirectionInbound') },
          { value: 'outbound', label: t('channel.teamsDirectionOutbound') },
          { value: 'both', label: t('channel.teamsDirectionBoth') }
        ]}
        bind:value={formData.direction}
      />
      <DescriptionText>{t('channel.teamsDirectionHelp')}</DescriptionText>
    </div>

    <div class="flex items-center justify-between pt-4 border-t" style="border-color: var(--ds-border);">
      <div>
        <div class="text-sm font-medium" style="color: var(--ds-text);">{t('channel.enableTeams')}</div>
        <div class="text-xs mt-1" style="color: var(--ds-text-subtle);">
          {formData.enabled ? t('channel.teamsIsActive') : t('channel.teamsIsInactive')}
        </div>
      </div>
      <Toggle bind:checked={formData.enabled} dataTestid="teams-enabled" />
    </div>
  </div>
</div>
