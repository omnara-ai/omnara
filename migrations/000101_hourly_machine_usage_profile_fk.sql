-- +goose Up

ALTER TABLE hourly_machine_usage
    ADD FOREIGN KEY (project_id, agent_profile_id) REFERENCES agent_profiles(project_id, id);
