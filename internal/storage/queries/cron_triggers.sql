-- name: InsertCronTrigger :one
INSERT INTO cron_triggers(
    id, project_id, name, agent_profile_id, agent_id,
    integration_id, integration_settings,
    cron_expression, timezone, message_template, delivery_mode, enabled,
    next_fire_after, idempotency_key, created_by_agent_id, created_at, updated_at
)
VALUES (
    uuidv7(), sqlc.arg(project_id), sqlc.arg(name),
    sqlc.narg(agent_profile_id), sqlc.narg(agent_id),
    sqlc.narg(integration_id), sqlc.narg(integration_settings),
    sqlc.arg(cron_expression), sqlc.arg(timezone), NULLIF(sqlc.arg(message_template)::text, ''),
    sqlc.arg(delivery_mode), sqlc.arg(enabled), sqlc.narg(next_fire_after),
    sqlc.narg(idempotency_key), sqlc.narg(created_by_agent_id), transaction_timestamp(), transaction_timestamp()
)
ON CONFLICT (project_id, idempotency_key) DO NOTHING
RETURNING id, project_id, name, agent_profile_id, agent_id,
          integration_id, integration_settings,
          cron_expression, timezone, coalesce(message_template, '')::text AS message_template, delivery_mode, enabled,
          last_fired_at, next_fire_after, failure_report,
          coalesce(idempotency_key, '') AS idempotency_key,
          created_at, updated_at;

-- name: GetCronTrigger :one
SELECT trigger.id, project.org_id, trigger.project_id, trigger.name,
       trigger.agent_profile_id, trigger.agent_id,
       trigger.integration_id, trigger.integration_settings,
       trigger.cron_expression, trigger.timezone, coalesce(trigger.message_template, '')::text AS message_template,
       trigger.delivery_mode, trigger.enabled, trigger.last_fired_at, trigger.next_fire_after,
       trigger.failure_report,
       CASE WHEN receipt.id IS NOT NULL THEN jsonb_build_object(
           'state', receipt.state,
           'created_at', receipt.created_at, 'updated_at', receipt.updated_at,
           'failure_message', CASE WHEN receipt.state = 'failed' THEN 'Scheduled integration action failed.' ELSE NULL END
       ) END::jsonb AS last_run,
       coalesce(trigger.idempotency_key, '') AS idempotency_key,
       trigger.created_at, trigger.updated_at
FROM cron_triggers trigger
JOIN projects project ON project.id = trigger.project_id
LEFT JOIN integration_inbox receipt ON receipt.id = trigger.last_integration_receipt_id
    AND receipt.project_id = trigger.project_id AND receipt.integration_id = trigger.integration_id
    AND receipt.source = 'scheduled'
WHERE trigger.project_id = sqlc.arg(project_id)
  AND trigger.id = sqlc.arg(id)
  AND trigger.deleted_at IS NULL;

-- name: GetCronTriggerByIdempotencyKey :one
SELECT trigger.id, project.org_id, trigger.project_id, trigger.name,
       trigger.agent_profile_id, trigger.agent_id,
       trigger.integration_id, trigger.integration_settings,
       trigger.cron_expression, trigger.timezone, coalesce(trigger.message_template, '')::text AS message_template,
       trigger.delivery_mode, trigger.enabled, trigger.last_fired_at, trigger.next_fire_after,
       trigger.failure_report,
       CASE WHEN receipt.id IS NOT NULL THEN jsonb_build_object(
           'state', receipt.state,
           'created_at', receipt.created_at, 'updated_at', receipt.updated_at,
           'failure_message', CASE WHEN receipt.state = 'failed' THEN 'Scheduled integration action failed.' ELSE NULL END
       ) END::jsonb AS last_run,
       coalesce(trigger.idempotency_key, '') AS idempotency_key,
       trigger.created_at, trigger.updated_at
FROM cron_triggers trigger
JOIN projects project ON project.id = trigger.project_id
LEFT JOIN integration_inbox receipt ON receipt.id = trigger.last_integration_receipt_id
    AND receipt.project_id = trigger.project_id AND receipt.integration_id = trigger.integration_id
    AND receipt.source = 'scheduled'
WHERE trigger.project_id = sqlc.arg(project_id)
  AND trigger.idempotency_key = sqlc.arg(idempotency_key)::text
  AND trigger.deleted_at IS NULL;

-- name: ListCronTriggersForProject :many
WITH listed AS (
SELECT trigger.id, project.org_id, trigger.project_id, trigger.name,
       trigger.agent_profile_id, trigger.agent_id,
       trigger.integration_id, trigger.integration_settings,
       trigger.cron_expression, trigger.timezone, coalesce(trigger.message_template, '')::text AS message_template,
       trigger.delivery_mode, trigger.enabled, trigger.last_fired_at, trigger.next_fire_after,
       trigger.failure_report,
       CASE WHEN receipt.id IS NOT NULL THEN jsonb_build_object(
           'state', receipt.state,
           'created_at', receipt.created_at, 'updated_at', receipt.updated_at,
           'failure_message', CASE WHEN receipt.state = 'failed' THEN 'Scheduled integration action failed.' ELSE NULL END
       ) END::jsonb AS last_run,
       coalesce(trigger.idempotency_key, '') AS idempotency_key,
       trigger.created_at, trigger.updated_at,
       CASE sqlc.arg(sort_field)::text
         WHEN 'name' THEN lower(trigger.name)
         WHEN 'created_at' THEN to_char(trigger.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US')
         WHEN 'updated_at' THEN to_char(trigger.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US')
       END::text AS sort_key,
       false AS sort_is_null
FROM cron_triggers trigger
JOIN projects project ON project.id = trigger.project_id
LEFT JOIN integration_inbox receipt ON receipt.id = trigger.last_integration_receipt_id
    AND receipt.project_id = trigger.project_id AND receipt.integration_id = trigger.integration_id
    AND receipt.source = 'scheduled'
WHERE trigger.project_id = sqlc.arg(project_id)
  AND trigger.deleted_at IS NULL
  AND (sqlc.arg(name_pattern)::text = '' OR trigger.name ILIKE sqlc.arg(name_pattern)::text ESCAPE '\')
  AND (sqlc.narg(agent_profile_id)::uuid IS NULL OR trigger.agent_profile_id = sqlc.narg(agent_profile_id)::uuid)
  AND (sqlc.narg(agent_id)::uuid IS NULL OR trigger.agent_id = sqlc.narg(agent_id)::uuid)
  AND (sqlc.narg(integration_id)::uuid IS NULL OR trigger.integration_id = sqlc.narg(integration_id)::uuid)
)
SELECT id, org_id, project_id, name, agent_profile_id, agent_id,
       integration_id, integration_settings, last_run,
       cron_expression, timezone, message_template, delivery_mode, enabled,
       last_fired_at, next_fire_after, failure_report, idempotency_key,
       created_at, updated_at, sort_key, sort_is_null
FROM listed
WHERE sqlc.arg(cursor_set)::boolean = false
   OR (sqlc.arg(sort_desc)::boolean = false AND (sort_key, id) > (sqlc.arg(cursor_key)::text, sqlc.arg(cursor_id)::uuid))
   OR (sqlc.arg(sort_desc)::boolean = true AND (sort_key, id) < (sqlc.arg(cursor_key)::text, sqlc.arg(cursor_id)::uuid))
ORDER BY CASE WHEN sqlc.arg(sort_desc)::boolean = false THEN sort_key END ASC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = true THEN sort_key END DESC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = false THEN id END ASC,
         CASE WHEN sqlc.arg(sort_desc)::boolean = true THEN id END DESC
LIMIT sqlc.arg(row_limit)::bigint;

-- name: GetCronTriggerForUpdate :one
SELECT trigger.id, project.org_id, trigger.project_id, trigger.name,
       trigger.agent_profile_id, trigger.agent_id,
       trigger.integration_id, trigger.integration_settings,
       trigger.cron_expression, trigger.timezone, coalesce(trigger.message_template, '')::text AS message_template,
       trigger.delivery_mode, trigger.enabled, trigger.last_fired_at, trigger.next_fire_after,
       trigger.failure_report,
       CASE WHEN receipt.id IS NOT NULL THEN jsonb_build_object(
           'state', receipt.state,
           'created_at', receipt.created_at, 'updated_at', receipt.updated_at,
           'failure_message', CASE WHEN receipt.state = 'failed' THEN 'Scheduled integration action failed.' ELSE NULL END
       ) END::jsonb AS last_run,
       coalesce(trigger.idempotency_key, '') AS idempotency_key,
       trigger.created_at, trigger.updated_at
FROM cron_triggers trigger
JOIN projects project ON project.id = trigger.project_id
LEFT JOIN integration_inbox receipt ON receipt.id = trigger.last_integration_receipt_id
    AND receipt.project_id = trigger.project_id AND receipt.integration_id = trigger.integration_id
    AND receipt.source = 'scheduled'
WHERE trigger.project_id = sqlc.arg(project_id)
  AND trigger.id = sqlc.arg(id)
  AND trigger.deleted_at IS NULL
FOR UPDATE OF trigger;

-- name: UpdateCronTrigger :one
UPDATE cron_triggers
SET name = sqlc.arg(name),
    cron_expression = sqlc.arg(cron_expression),
    timezone = sqlc.arg(timezone),
    message_template = NULLIF(sqlc.arg(message_template)::text, ''),
    integration_settings = sqlc.narg(integration_settings),
    delivery_mode = sqlc.arg(delivery_mode),
    enabled = sqlc.arg(enabled),
    next_fire_after = sqlc.narg(next_fire_after),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL
RETURNING id, project_id, name, agent_profile_id, agent_id,
          integration_id, integration_settings,
          cron_expression, timezone, coalesce(message_template, '')::text AS message_template, delivery_mode, enabled,
          last_fired_at, next_fire_after, failure_report,
          coalesce(idempotency_key, '') AS idempotency_key,
          created_at, updated_at;

-- name: DeleteCronTrigger :execrows
UPDATE cron_triggers
SET deleted_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- name: CountActiveCronTriggersForProject :one
SELECT count(*) AS active_count
FROM cron_triggers trigger
WHERE trigger.project_id = sqlc.arg(project_id)
  AND trigger.deleted_at IS NULL;

-- name: DeleteCronTriggersForAgentProfile :execrows
UPDATE cron_triggers
SET deleted_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND agent_profile_id = sqlc.arg(agent_profile_id)
  AND deleted_at IS NULL;

-- name: DeleteCronTriggersForAgent :execrows
UPDATE cron_triggers
SET deleted_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)
  AND deleted_at IS NULL;

-- name: SelectDueCronTriggers :many
SELECT trigger.id, project.org_id, trigger.project_id, trigger.name,
       trigger.agent_profile_id, trigger.agent_id,
       trigger.integration_id, trigger.integration_settings,
       trigger.cron_expression, trigger.timezone, coalesce(trigger.message_template, '')::text AS message_template,
       trigger.delivery_mode, trigger.last_fired_at, trigger.next_fire_after
FROM cron_triggers trigger
JOIN projects project ON project.id = trigger.project_id AND project.deleted_at IS NULL
WHERE trigger.enabled
  AND trigger.deleted_at IS NULL
  AND trigger.next_fire_after <= transaction_timestamp()
  AND (trigger.claimed_until IS NULL OR trigger.claimed_until < transaction_timestamp())
ORDER BY trigger.next_fire_after ASC, trigger.id ASC
LIMIT sqlc.arg(row_limit)::bigint
FOR UPDATE OF trigger SKIP LOCKED;

-- name: ClaimCronTrigger :execrows
UPDATE cron_triggers
SET claimed_until = sqlc.arg(claimed_until),
    claim_token = sqlc.arg(claim_token),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- name: CompleteCronTriggerFiring :execrows
UPDATE cron_triggers
SET last_fired_at = CASE WHEN sqlc.arg(fired)::boolean THEN transaction_timestamp() ELSE last_fired_at END,
    failure_report = CASE WHEN sqlc.arg(fired)::boolean THEN NULL ELSE failure_report END,
    next_fire_after = sqlc.narg(next_fire_after),
    claimed_until = NULL,
    claim_token = NULL,
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND claim_token = sqlc.arg(claim_token)
  AND deleted_at IS NULL;

-- name: DisableCronTrigger :execrows
UPDATE cron_triggers
SET enabled = false,
    next_fire_after = NULL,
    claimed_until = NULL,
    claim_token = NULL,
    failure_report = jsonb_build_object(
        'message', sqlc.arg(failure_message)::text,
        'will_retry', false,
        'failed_at', to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
    ),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- name: RecordCronTriggerFailure :execrows
UPDATE cron_triggers
SET failure_report = jsonb_strip_nulls(jsonb_build_object(
        'message', sqlc.arg(failure_message)::text,
        'will_retry', sqlc.arg(will_retry)::boolean,
        'failed_at', to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
        'code', sqlc.narg(code)::text
    )),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND id = sqlc.arg(id)
  AND claim_token = sqlc.arg(claim_token)
  AND deleted_at IS NULL;

-- name: DeleteCronTriggersForIntegration :execrows
UPDATE cron_triggers
SET deleted_at = statement_timestamp(), updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id) AND integration_id = sqlc.arg(integration_id) AND deleted_at IS NULL;

-- Use a fresh statement after locking: statement_timestamp() does not advance during lock waits.
-- name: CronTriggerClaimIsLive :one
SELECT EXISTS (
    SELECT 1 FROM cron_triggers
    WHERE project_id = sqlc.arg(project_id) AND id = sqlc.arg(id)
      AND claim_token = sqlc.arg(claim_token) AND claimed_until > statement_timestamp()
      AND deleted_at IS NULL
)::boolean AS live;

-- name: ReleaseCronTriggerClaim :execrows
UPDATE cron_triggers
SET claimed_until = NULL, claim_token = NULL, updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id) AND id = sqlc.arg(id)
  AND claim_token = sqlc.arg(claim_token) AND deleted_at IS NULL;

-- name: SetCronTriggerIntegrationReceipt :execrows
UPDATE cron_triggers
SET last_integration_receipt_id = sqlc.arg(receipt_id), updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id) AND id = sqlc.arg(id)
  AND claim_token = sqlc.arg(claim_token) AND claimed_until > statement_timestamp() AND deleted_at IS NULL;

-- name: SetCronTriggerRunIntegrationReceipt :execrows
UPDATE cron_triggers
SET last_integration_receipt_id = sqlc.arg(receipt_id), updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id) AND id = sqlc.arg(id) AND deleted_at IS NULL;

-- name: ListCronTriggersCreatedByAgent :many
SELECT trigger.id, trigger.name, trigger.cron_expression, trigger.timezone,
       coalesce(trigger.message_template, '')::text AS message_template,
       trigger.enabled, trigger.last_fired_at, trigger.next_fire_after, trigger.created_at
FROM cron_triggers trigger
WHERE trigger.project_id = sqlc.arg(project_id)
  AND trigger.agent_id = sqlc.arg(agent_id)::uuid
  AND trigger.created_by_agent_id = sqlc.arg(agent_id)::uuid
  AND trigger.deleted_at IS NULL
ORDER BY trigger.created_at ASC, trigger.id ASC
LIMIT sqlc.arg(row_limit)::bigint;

-- name: DeleteCronTriggerCreatedByAgent :execrows
UPDATE cron_triggers
SET deleted_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)::uuid
  AND created_by_agent_id = sqlc.arg(agent_id)::uuid
  AND id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- name: CountCronTriggersCreatedByAgent :one
SELECT count(*)::bigint
FROM cron_triggers
WHERE project_id = sqlc.arg(project_id)
  AND agent_id = sqlc.arg(agent_id)::uuid
  AND created_by_agent_id = sqlc.arg(agent_id)::uuid
  AND deleted_at IS NULL;

-- name: CronTriggerManagedWorkDenied :one
SELECT EXISTS (
    SELECT 1
    FROM agent_configs config
    JOIN agent_config_definitions definition
      ON definition.project_id = config.project_id AND definition.id = config.definition_id
    JOIN configured_models model
      ON model.org_id = definition.org_id AND model.id = definition.configured_model_id AND model.deleted_at IS NULL
    JOIN model_provider_configs provider
      ON provider.org_id = model.org_id AND provider.id = model.model_provider_config_id
     AND provider.deleted_at IS NULL
    JOIN org_managed_work_admission admission ON admission.org_id = config.org_id
    WHERE config.project_id = sqlc.arg(project_id)
      AND config.id IN (
          SELECT version.agent_config_id
          FROM agent_profiles profile
          JOIN agent_profile_versions version
            ON version.project_id = profile.project_id AND version.profile_id = profile.id
           AND version.id = profile.current_version_id
          WHERE profile.project_id = sqlc.arg(project_id)
            AND profile.id = sqlc.narg(agent_profile_id)::uuid
            AND profile.deleted_at IS NULL
          UNION ALL
          SELECT agent.current_config_id
          FROM agents agent
          WHERE agent.project_id = sqlc.arg(project_id)
            AND agent.id = sqlc.narg(agent_id)::uuid
          UNION ALL
          SELECT sqlc.narg(agent_config_id)::uuid
      )
      AND NOT admission.new_managed_work_allowed
      AND (
          provider.management_kind = 'cluster'
          OR (
              sqlc.arg(include_machines)::boolean
              AND EXISTS (
                  SELECT 1
                  FROM jsonb_array_elements(
                      coalesce(definition.compiled_definition->'machine_sources', '[]'::jsonb)
                  ) AS source(machine)
                  JOIN machine_pools pool
                    ON pool.org_id = config.org_id
                   AND pool.id = (source.machine->>'machine_pool_id')::uuid
                  JOIN project_machine_pool_grants pool_grant
                    ON pool_grant.org_id = pool.org_id
                   AND pool_grant.project_id = config.project_id
                   AND pool_grant.machine_pool_id = pool.id
                  WHERE coalesce((source.machine->>'initial_num_machines')::integer, 0) > 0
                    AND pool.management_kind = 'cluster'
                    AND pool.deleted_at IS NULL
              )
          )
      )
)::boolean AS denied;
