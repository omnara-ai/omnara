-- +goose Up

ALTER TABLE hourly_machine_usage
    ADD FOREIGN KEY (project_id, agent_id) REFERENCES agents(project_id, id);
