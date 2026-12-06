-- +goose Up

ALTER TABLE default_model_provider_provisioning_jobs
    ADD COLUMN assistant_setup_pending boolean NOT NULL DEFAULT true;
