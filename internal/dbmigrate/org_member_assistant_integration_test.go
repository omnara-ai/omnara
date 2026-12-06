//go:build integration

package dbmigrate_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestOrgMemberAssistantMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, 86))

	now := time.Now()
	ids := storagefixture.ProjectIDs{
		OrgID: uuid.New(), ProjectID: uuid.New(), ProviderAdminUserID: uuid.New(),
		ProviderSecretID: uuid.New(), ProviderSecretVersionID: uuid.New(), ProviderConfigID: uuid.New(),
	}
	storagefixture.SeedProject(t, ctx, pool, ids, now)
	otherProject := uuid.New()
	storagefixture.InsertProject(t, ctx, pool, ids.OrgID, otherProject, "Other", "other", now)
	store := storage.NewStore(pool)
	marked, ordinary := uuid.New(), uuid.New()
	type history struct {
		agent, project, input, event uuid.UUID
		version                      *int
		text                         string
	}
	histories := []history{
		{marked, ids.ProjectID, uuid.New(), uuid.New(), new(1), "Earlier assistant conversation"},
		{ordinary, otherProject, uuid.New(), uuid.New(), nil, "Earlier ordinary conversation"},
	}
	for _, h := range histories {
		config := storagefixture.SeedAgentConfig(t, ctx, store.Models(), store.Execution(), ids.OrgID, h.project,
			"instruction: Help\nmodel: {provider_config: openai-prod, name: test}\n")
		turn := uuid.New()
		var batch pgx.Batch
		batch.Queue(`INSERT INTO agents(id,root_agent_id,org_id,project_id,state,current_config_id,
			assistant_definition_version,created_at,updated_at) VALUES($1,$1,$2,$3,'active',$4,$5,now(),now())`,
			h.agent, ids.OrgID, h.project, config.ID, h.version)
		batch.Queue(`INSERT INTO agent_inputs(id,project_id,agent_id,state,queued_at) VALUES($1,$2,$3,'received',now())`,
			h.input, h.project, h.agent)
		batch.Queue(`INSERT INTO content_blocks(agent_id,owner_kind,owner_agent_input_id,ordinal,
 block_kind,text_content,created_at)
			VALUES($1,'agent_input',$2,0,'text',$3,now())`, h.agent, h.input, h.text)
		batch.Queue(`INSERT INTO agent_events(id,agent_id,turn_id,sequence,event_kind,agent_input_id,
			idempotency_key,is_opening_event,created_at)
 VALUES($1,$2,$3,1,'agent_input',$4::uuid,'agent_input:'||$4::text,true,now())`,
			h.event, h.agent, turn, h.input)
		batch.Queue(`INSERT INTO agent_turns(id,agent_id,turn_sequence,latest_event_id,latest_semantic_event_id)
			VALUES($1,$2,1,$3,$3)`, turn, h.agent, h.event)
		batch.Queue(`UPDATE agent_inputs SET state='resolved',admitted_event_id=$2,admitted_at=now(),resolved_at=now()
			WHERE id=$1`, h.input, h.event)
		require.NoError(t, pool.SendBatch(ctx, &batch).Close())
	}

	otherOrg, unmarkedUser, foreignUser := uuid.New(), uuid.New(), uuid.New()
	var memberships pgx.Batch
	memberships.Queue(`INSERT INTO orgs(id,name,created_at,updated_at) VALUES($1,'Other org',now(),now())`, otherOrg)
	memberships.Queue(`INSERT INTO users(id,created_at,updated_at) VALUES($1,now(),now()),($2,now(),now())`,
		unmarkedUser, foreignUser)
	memberships.Queue(`INSERT INTO org_memberships(org_id,user_id,role,created_at) VALUES
		($1,$3,'member',now()),($2,$3,'member',now()),($1,$4,'member',now()),($2,$5,'member',now())`,
		ids.OrgID, otherOrg, ids.ProviderAdminUserID, unmarkedUser, foreignUser)
	memberships.Queue(`INSERT INTO agent_panel_preferences(user_id,agent_id) VALUES($1,$4),($2,$5),($3,$4)`,
		ids.ProviderAdminUserID, unmarkedUser, foreignUser, marked, ordinary)
	require.NoError(t, pool.SendBatch(ctx, &memberships).Close())

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, 90))
	for _, membership := range []struct {
		org, user uuid.UUID
		assistant *uuid.UUID
	}{
		{ids.OrgID, ids.ProviderAdminUserID, &marked},
		{otherOrg, ids.ProviderAdminUserID, nil},
		{ids.OrgID, unmarkedUser, nil},
		{otherOrg, foreignUser, nil},
	} {
		var assistant *uuid.UUID
		const query = "SELECT omnara_assistant_agent_id FROM org_memberships WHERE org_id=$1 AND user_id=$2"
		require.NoError(t, pool.QueryRow(ctx, query, membership.org, membership.user).Scan(&assistant))
		require.Equal(t, membership.assistant, assistant)
	}
	for _, h := range histories {
		var text string
		require.NoError(t, pool.QueryRow(ctx, `SELECT b.text_content FROM agents a
			JOIN agent_inputs i ON i.agent_id=a.id AND i.project_id=a.project_id
			JOIN agent_events e ON e.agent_id=a.id AND e.id=i.admitted_event_id
			JOIN content_blocks b ON b.owner_agent_input_id=i.id
			WHERE a.project_id=$1 AND a.id=$2 AND i.id=$3 AND e.id=$4`, h.project, h.agent, h.input, h.event).Scan(&text))
		require.Equal(t, h.text, text)
	}
}
