-- +goose Up

ALTER TABLE hourly_machine_usage
    ADD CONSTRAINT hourly_machine_usage_agent_fk
        FOREIGN KEY (project_id, agent_id) REFERENCES agents(project_id, id) NOT VALID;
