import type {
  AgentConfigModel,
  ConfiguredModel,
  CurrentUser,
  CurrentUserOrg,
  Integration,
  IntegrationDefinition,
  MachinePool,
  ModelProviderConfig,
  OrgInvitation,
  ProjectMachinePoolGrant,
  ProjectModelGrantListItem,
} from '@omnara/sdk'

const timestamp = '2026-01-01T00:00:00Z'

export function fakeId(prefix: string): string {
  return `${prefix}_${'a'.repeat(26)}`
}

export function modelProviderConfig(
  overrides: Partial<ModelProviderConfig> = {},
): ModelProviderConfig {
  return {
    id: fakeId('mpc'),
    org_id: fakeId('org'),
    management_kind: 'tenant',
    name: 'Provider',
    api_format: 'openai-responses',
    api_variant: 'openai',
    base_url: 'https://provider.example.com',
    endpoint_path: '/responses',
    request_timeout_ms: 120000,
    idle_timeout_ms: 300000,
    auth_kind: 'bearer_token',
    auth_options: {},
    credential_secret_id: fakeId('sec'),
    fallback_credential_secret_ids: [],
    headers: {},
    secret_headers: {},
    created_at: timestamp,
    updated_at: timestamp,
    ...overrides,
  }
}

export function configuredModel() {
  return {
    id: fakeId('mdl'),
    org_id: fakeId('org'),
    model_provider_config_id: fakeId('mpc'),
    management_kind: 'tenant',
    name: 'model-one',
    current_revision_id: fakeId('mrev'),
    provider_model_slug: 'model-one',
    context_window_tokens: 100000,
    max_output_tokens: null,
    supports_tools: true,
    supports_reasoning: false,
    default_reasoning_effort: '',
    supported_reasoning_efforts: [],
    input_modalities: [],
    output_modalities: [],
    api_variant_options: {},
    created_at: timestamp,
    updated_at: timestamp,
    revision_created_at: timestamp,
  } satisfies ConfiguredModel
}

export function machinePool(overrides: Partial<MachinePool> = {}): MachinePool {
  return {
    id: fakeId('mpo'),
    org_id: fakeId('org'),
    name: 'pool',
    management_kind: 'tenant',
    description: '',
    provider: 'unikraft',
    default_machine_cpu: null,
    default_machine_memory_mb: null,
    default_machine_env: {},
    default_machine_secret_env: {},
    default_machine_provider_options: {},
    default_cwd: '',
    provider_config: {},
    runtime_protection_enabled: false,
    max_total_machines: 1,
    max_total_cpu: null,
    max_total_memory_mb: null,
    min_machine_cpu: null,
    min_machine_memory_mb: null,
    max_machine_cpu: null,
    max_machine_memory_mb: null,
    delete_after_idle_minutes: null,
    metadata: {},
    created_at: timestamp,
    updated_at: timestamp,
    ...overrides,
  }
}

export function projectMachinePoolGrant(
  overrides: Partial<ProjectMachinePoolGrant> = {},
): ProjectMachinePoolGrant {
  return {
    id: fakeId('pmpg'),
    org_id: fakeId('org'),
    project_id: fakeId('proj'),
    machine_pool_id: fakeId('mpo'),
    description: '',
    default_machine_cpu: null,
    default_machine_memory_mb: null,
    default_machine_env_overlay: {},
    default_machine_secret_env_overlay: {},
    default_machine_provider_options_overlay: {},
    default_cwd: '',
    max_total_machines: null,
    max_total_cpu: null,
    max_total_memory_mb: null,
    min_machine_cpu: null,
    min_machine_memory_mb: null,
    max_machine_cpu: null,
    max_machine_memory_mb: null,
    delete_after_idle_minutes: null,
    metadata: {},
    created_at: timestamp,
    updated_at: timestamp,
    ...overrides,
  }
}

export function agentConfigModel(overrides: Partial<AgentConfigModel> = {}): AgentConfigModel {
  return {
    provider_config: 'openai',
    name: 'gpt',
    provider_model_slug: 'gpt',
    configured_model_id: fakeId('mdl'),
    current_revision_id: fakeId('mrev'),
    api_format: 'openai-responses',
    api_variant: 'openai',
    context_window_tokens: 128_000,
    max_output_tokens: 8_192,
    default_cache_retention: 'none',
    supports_tools: true,
    supports_reasoning: false,
    default_reasoning_effort: '',
    supported_reasoning_efforts: [],
    input_modalities: [],
    output_modalities: [],
    ...overrides,
  }
}

export function projectModelGrant({
  id = fakeId('mdl'),
  name = 'tool-model',
  supports_tools = true,
} = {}): ProjectModelGrantListItem {
  return {
    grant: {
      id: id.replace('mdl', 'pmog'),
      org_id: fakeId('org'),
      project_id: fakeId('proj'),
      configured_model_id: id,
      supported_reasoning_efforts: [],
      input_modalities: [],
      output_modalities: [],
      created_at: timestamp,
      updated_at: timestamp,
    },
    model: {
      id,
      org_id: fakeId('org'),
      model_provider_config_id: fakeId('mpc'),
      name,
      provider_config: 'openrouter',
      provider_model_slug: name,
      created_at: timestamp,
      updated_at: timestamp,
    },
    effective_reasoning: {
      supports_reasoning: false,
      default_reasoning_effort: '',
      supported_reasoning_efforts: [],
    },
    supports_tools,
  }
}

export function currentUserOrg(overrides: Partial<CurrentUserOrg> = {}): CurrentUserOrg {
  return { id: fakeId('org'), name: 'Org 1', role: 'owner', created_at: timestamp, ...overrides }
}

export function currentUser(orgs: CurrentUserOrg[]): CurrentUser {
  return {
    user: { id: fakeId('usr'), email: 'person@example.com', display_name: 'Person' },
    orgs,
  }
}

export function orgInvitation(overrides: Partial<OrgInvitation> = {}): OrgInvitation {
  return {
    id: fakeId('oinv'),
    org_id: fakeId('org'),
    org_name: 'Acme Inc.',
    email: 'person@example.com',
    org_role: 'member',
    created_at: timestamp,
    ...overrides,
  }
}

export function integrationDefinition(
  integrationKind: IntegrationDefinition['integration_kind'] = 'slack_thread',
): IntegrationDefinition {
  const capability = {
    input_schema: { type: 'object', properties: {} },
  }
  const definition: IntegrationDefinition = {
    integration_kind: integrationKind,
    capabilities: {
      tools:
        integrationKind === 'github_pr'
          ? {
              read: capability,
              discussion_comment: capability,
              review_comment: capability,
              reply: capability,
            }
          : { read: capability, post_message: capability },
      subscription: {
        conversation_schema: { type: 'object', properties: {} },
      },
    },
  }
  if (integrationKind !== 'github_pr') {
    definition.capabilities.interaction_handler = capability
    definition.capabilities.schedule = {
      description: 'Start a fresh agent in a new channel thread on each run.',
      input_schema: {
        type: 'object',
        additionalProperties: false,
        required: [
          'agent_profile_id',
          'channel_id',
          'opening_message_template',
          'message_template',
        ],
        'x-omnara-sections': [
          {
            icon: 'omnara',
            title: 'In Omnara',
            fields: ['agent_profile_id', 'message_template'],
          },
          {
            icon: 'integration',
            title: integrationKind === 'slack_thread' ? 'In Slack' : 'In Discord',
            fields: ['channel_id', 'opening_message_template'],
          },
        ],
        properties: {
          message_template: {
            type: 'string',
            title: 'Message',
            minLength: 1,
            description: 'The initial task for each new agent.',
            'x-omnara-control': 'textarea',
          },
          channel_id: {
            type: 'string',
            title: 'Channel ID',
            pattern: integrationKind === 'slack_thread' ? '^[CG][A-Z0-9]+$' : '^[1-9][0-9]*$',
            description:
              integrationKind === 'slack_thread'
                ? 'Use a Slack channel ID beginning with C or G.'
                : 'Use a Discord text or announcement channel ID.',
          },
          agent_profile_id: {
            type: 'string',
            title: 'Agent profile',
            pattern: '^aprf_[a-z0-9]{26}$',
            description: 'Choose a profile for future runs.',
            'x-omnara-control': 'agent_profile',
          },
          opening_message_template: {
            type: 'string',
            title: 'Opening message',
            minLength: 1,
            maxLength: 2000,
            default: '{{.trigger.name}} — {{.trigger.local_date}}',
            description:
              'Posted before the agent starts. {{.trigger.local_date}} uses the schedule’s timezone.',
            'x-omnara-control': 'textarea',
          },
        },
      },
    }
  }
  return definition
}

export function integration(overrides: Partial<Integration> = {}): Integration {
  const definition = integrationDefinition(overrides.integration_kind)
  return {
    id: fakeId('itg'),
    project_id: fakeId('proj'),
    name: 'engineering',
    integration_kind: definition.integration_kind,
    state: 'disconnected',
    setup_revision: 1,
    settings: {},
    provider_agent_display_name: '',
    provider_config: {},
    capabilities: definition.capabilities,
    created_at: timestamp,
    updated_at: timestamp,
    ...overrides,
  }
}
