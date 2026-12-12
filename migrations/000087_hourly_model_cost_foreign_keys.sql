-- +goose Up

ALTER TABLE hourly_model_costs
    ADD CONSTRAINT hourly_model_costs_org_id_fkey FOREIGN KEY (org_id) REFERENCES orgs(id) NOT VALID,
    ADD CONSTRAINT hourly_model_costs_org_id_project_id_fkey
        FOREIGN KEY (org_id, project_id) REFERENCES projects(org_id, id) NOT VALID,
    ADD CONSTRAINT hourly_model_costs_project_id_agent_profile_id_fkey
        FOREIGN KEY (project_id, agent_profile_id) REFERENCES agent_profiles(project_id, id) NOT VALID,
    ADD CONSTRAINT hourly_model_costs_project_id_agent_id_fkey
        FOREIGN KEY (project_id, agent_id) REFERENCES agents(project_id, id) NOT VALID,
    ADD CONSTRAINT hourly_model_costs_org_id_configured_model_revision_id_fkey
        FOREIGN KEY (org_id, configured_model_revision_id) REFERENCES configured_model_revisions(org_id, id) NOT VALID;
