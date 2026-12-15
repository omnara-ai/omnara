-- +goose Up

ALTER TABLE agents ADD COLUMN omnara_assistant_definition_version integer;

ALTER TABLE org_memberships
    ADD COLUMN welcome_pending boolean NOT NULL DEFAULT false,
    ADD COLUMN omnara_assistant_agent_id uuid,
    ADD CONSTRAINT org_memberships_assistant_agent_fk
        FOREIGN KEY (omnara_assistant_agent_id) REFERENCES agents(id) ON DELETE SET NULL NOT VALID,
    ADD CONSTRAINT org_memberships_assistant_user_check
        CHECK (omnara_assistant_agent_id IS NULL OR user_id IS NOT NULL) NOT VALID;

ALTER TABLE org_memberships ALTER COLUMN welcome_pending SET DEFAULT true;

ALTER TABLE default_model_provider_provisioning_jobs
    ADD COLUMN installed_provider_id uuid,
    ADD COLUMN assistant_setup_pending boolean NOT NULL DEFAULT true;

ALTER TABLE tool_calls
    ADD COLUMN timeout_seconds integer,
    ADD COLUMN expires_at timestamptz,
    ADD CONSTRAINT tool_calls_timeout_shape CHECK (
        timeout_seconds IS NULL OR (type = 'custom' AND timeout_seconds BETWEEN 0 AND 86400)
    ) NOT VALID,
    ADD CONSTRAINT tool_calls_expiry_shape CHECK (
        expires_at IS NULL OR COALESCE(timeout_seconds, 0) > 0
    ) NOT VALID;

CREATE OR REPLACE VIEW tool_call_read_projection AS
SELECT tool_call.id,
       tool_call.project_id,
       tool_call.agent_id,
       source_event.turn_id,
       source_event.id AS source_event_id,
       source_event.sequence AS source_event_sequence,
       model_output.model_call_context_id,
       tool_call.model_output_id,
       tool_call.provider_call_id,
       tool_call.name,
       tool_call.input,
       tool_call.type,
       tool_call.state,
       tool_call.runtime_lock_id,
       tool_call.created_at,
       tool_call.caller,
       tool_call.parent_tool_call_id,
       tool_call.timeout_seconds,
       tool_call.expires_at
FROM tool_calls tool_call
JOIN model_outputs model_output ON model_output.agent_id = tool_call.agent_id
  AND model_output.id = tool_call.model_output_id
JOIN agent_events source_event ON source_event.agent_id = tool_call.agent_id
  AND source_event.model_output_id = tool_call.model_output_id
  AND source_event.event_kind = 'model_output'
WHERE tool_call.caller = 'model'
UNION ALL
SELECT tool_call.id,
       tool_call.project_id,
       tool_call.agent_id,
       source_event.turn_id,
       source_event.id,
       source_event.sequence,
       model_output.model_call_context_id,
       tool_call.model_output_id,
       tool_call.provider_call_id,
       tool_call.name,
       tool_call.input,
       tool_call.type,
       tool_call.state,
       tool_call.runtime_lock_id,
       tool_call.created_at,
       tool_call.caller,
       tool_call.parent_tool_call_id,
       tool_call.timeout_seconds,
       tool_call.expires_at
FROM tool_calls tool_call
JOIN tool_calls parent ON parent.agent_id = tool_call.agent_id
  AND parent.id = tool_call.parent_tool_call_id
JOIN model_outputs model_output ON model_output.agent_id = parent.agent_id
  AND model_output.id = parent.model_output_id
JOIN agent_events source_event ON source_event.agent_id = parent.agent_id
  AND source_event.model_output_id = parent.model_output_id
  AND source_event.event_kind = 'model_output'
WHERE tool_call.caller = 'program';

CREATE OR REPLACE TRIGGER tool_call_facts_immutable
BEFORE UPDATE OF
    id, project_id, agent_id, model_output_id, provider_call_id,
    name, input, type, created_at, caller, parent_tool_call_id, timeout_seconds
OR DELETE ON tool_calls
FOR EACH ROW EXECUTE FUNCTION prevent_tool_call_fact_mutation();
