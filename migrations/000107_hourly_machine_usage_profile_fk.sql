-- +goose Up

ALTER TABLE hourly_machine_usage
    ADD CONSTRAINT hourly_machine_usage_profile_fk
        FOREIGN KEY (project_id, agent_profile_id) REFERENCES agent_profiles(project_id, id) NOT VALID;
