//go:build integration

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type coordinatedSkillBlobStore struct {
	delegate blobstore.Store
	putKeys  chan string
	release  chan struct{}
	once     sync.Once

	mu            sync.Mutex
	deleteKeys    []string
	deleteBounded bool
}

func newCoordinatedSkillBlobStore(delegate blobstore.Store) *coordinatedSkillBlobStore {
	return &coordinatedSkillBlobStore{delegate: delegate, putKeys: make(chan string, 4), release: make(chan struct{})}
}

func (s *coordinatedSkillBlobStore) PutBlob(
	ctx context.Context,
	key string,
	content []byte,
) (blobstore.Metadata, error) {
	s.putKeys <- key
	select {
	case <-ctx.Done():
		return blobstore.Metadata{}, ctx.Err()
	case <-s.release:
		return s.delegate.PutBlob(ctx, key, content)
	}
}

func (s *coordinatedSkillBlobStore) GetBlob(
	ctx context.Context,
	key string,
) ([]byte, blobstore.Metadata, error) {
	return s.delegate.GetBlob(ctx, key)
}

func (s *coordinatedSkillBlobStore) DeleteBlob(ctx context.Context, key string) error {
	s.mu.Lock()
	s.deleteKeys = append(s.deleteKeys, key)
	deadline, ok := ctx.Deadline()
	s.deleteBounded = ok && ctx.Err() == nil && time.Until(deadline) <= 10*time.Second
	s.mu.Unlock()
	return s.delegate.DeleteBlob(ctx, key)
}

func (s *coordinatedSkillBlobStore) releasePuts() {
	s.once.Do(func() { close(s.release) })
}

func (s *coordinatedSkillBlobStore) deletedKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deleteKeys...)
}

func TestSkillsStorageFlatOwnershipVisibilityAndPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Skills Admin", "admin")
	developer := createSecretTestUser(t, ctx, store, "Skills Developer", "member")
	other := createSecretTestUser(t, ctx, store, "Skills Other", "member")
	viewer := createSecretTestUser(t, ctx, store, "Skills Viewer", "member")
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: developer.ID,
		Role: "admin",
	})
	require.NoError(t, err, "add developer project membership")
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: testOrgID, ProjectID: testProjectID, UserID: viewer.ID,
		Role: "viewer",
	})
	require.NoError(t, err, "add viewer project membership")

	orgSkill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: "org-skill",
		Actor: userPrincipal(admin.ID),
	})
	projectSkill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerProject, OwnerProjectID: testProjectID,
		Name: "project-skill", Actor: userPrincipal(developer.ID),
	})
	userSkill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerUser, OwnerUserID: developer.ID,
		Name: "user-skill", Actor: userPrincipal(developer.ID),
	})
	userSkillPublicID, err := publicSkillID(userSkill.ID)
	require.NoError(t, err, "encode user skill id")
	orgSkillPublicID, err := publicSkillID(orgSkill.ID)
	require.NoError(t, err, "encode organization skill id")
	resolved, missing, err := store.Skills().GetSkillsByIDsForCompile(ctx, skillstore.GetSkillsByIDsInput{
		OrgID: testOrgID, ProjectID: testProjectID, IDs: []string{orgSkillPublicID},
	})
	require.NoError(t, err, "resolve ungranted organization skill")
	if len(resolved) != 0 || len(missing) != 1 || missing[0] != orgSkillPublicID {
		t.Fatalf("ungranted organization skill resolved=%+v missing=%+v", resolved, missing)
	}
	_, err = store.Skills().GetSkillForDispatch(ctx, testProjectID, orgSkill.ID)
	require.True(t, storeerr.IsNotFound(err), "dispatch ungranted organization skill error = %v, want not found", err)
	requireBatchDispatchMatchesSingle(t, ctx, store, orgSkill.ID, projectSkill.ID, userSkill.ID, orgSkill.ID)
	_, err = store.Skills().CreateSkillGrant(ctx, skillstore.CreateSkillGrantInput{
		OrgID: testOrgID, SkillID: orgSkill.ID, TargetProjectID: testID("missing-skill-grant-project"),
		Actor: userPrincipal(admin.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "grant skill to missing project error")
	orgGrant, err := store.Skills().CreateSkillGrant(ctx, skillstore.CreateSkillGrantInput{
		OrgID: testOrgID, SkillID: orgSkill.ID, TargetProjectID: testProjectID,
		Actor: userPrincipal(admin.ID),
	})
	require.NoError(t, err, "grant organization skill to project")
	resolved, missing, err = store.Skills().GetSkillsByIDsForCompile(ctx, skillstore.GetSkillsByIDsInput{
		OrgID: testOrgID, ProjectID: testProjectID, IDs: []string{orgSkillPublicID},
	})
	require.NoError(t, err, "resolve granted organization skill")
	if len(resolved) != 1 || resolved[0].ID != orgSkill.ID || len(missing) != 0 {
		t.Fatalf("granted organization skill resolved=%+v missing=%+v", resolved, missing)
	}
	resolved, missing, err = store.Skills().GetSkillsByIDsForCompile(ctx, skillstore.GetSkillsByIDsInput{
		OrgID: testOrgID, ProjectID: testProjectID, IDs: []string{userSkillPublicID},
	})
	require.NoError(t, err, "resolve ungranted user skill")
	if len(resolved) != 0 || len(missing) != 1 || missing[0] != userSkillPublicID {
		t.Fatalf("ungranted user skill resolved=%+v missing=%+v", resolved, missing)
	}
	grant, err := store.Skills().CreateSkillGrant(ctx, skillstore.CreateSkillGrantInput{
		OrgID: testOrgID, SkillID: userSkill.ID, TargetProjectID: testProjectID,
		Actor: userPrincipal(developer.ID),
	})
	require.NoError(t, err, "grant user skill to project")
	resolved, missing, err = store.Skills().GetSkillsByIDsForCompile(ctx, skillstore.GetSkillsByIDsInput{
		OrgID: testOrgID, ProjectID: testProjectID, IDs: []string{userSkillPublicID},
	})
	require.NoError(t, err, "resolve granted user skill")
	if len(resolved) != 1 || resolved[0].ID != userSkill.ID || len(missing) != 0 {
		t.Fatalf("granted user skill resolved=%+v missing=%+v", resolved, missing)
	}
	available, err := store.Skills().ListProjectAvailableSkills(ctx, skillstore.ListProjectAvailableSkillsInput{
		OrgID: testOrgID, ProjectID: testProjectID, Limit: 10,
	})
	require.NoError(t, err, "list project available skills")
	wantAvailability := map[uuid.UUID]string{
		orgSkill.ID: skillstore.SkillAvailabilityGrant, projectSkill.ID: skillstore.SkillAvailabilityDirect,
		userSkill.ID: skillstore.SkillAvailabilityGrant,
	}
	require.Len(t, available.Accesses, len(wantAvailability), "project available skill count")
	for _, access := range available.Accesses {
		if got, ok := wantAvailability[access.Skill.ID]; !ok || got != access.Availability {
			t.Fatalf("unexpected project skill access: %+v", access)
		}
		if access.Skill.ID == userSkill.ID && access.GrantID != grant.ID {
			t.Fatalf("granted skill grant id = %s, want %s", access.GrantID, grant.ID)
		}
		if access.Skill.ID == orgSkill.ID && access.GrantID != orgGrant.ID {
			t.Fatalf("organization skill grant id = %s, want %s", access.GrantID, orgGrant.ID)
		}
	}
	if dispatched, err := store.Skills().GetSkillForDispatch(ctx, testProjectID,
		orgSkill.ID); err != nil || dispatched.ID != orgSkill.ID {
		t.Fatalf("dispatch granted organization skill = %+v, err=%v", dispatched, err)
	}
	if dispatched, err := store.Skills().GetSkillForDispatch(ctx, testProjectID,
		userSkill.ID); err != nil || dispatched.ID != userSkill.ID {
		t.Fatalf("dispatch granted user skill = %+v, err=%v", dispatched, err)
	}
	requireBatchDispatchMatchesSingle(t, ctx, store, orgSkill.ID, projectSkill.ID, userSkill.ID, testID("missing-skill"))
	grantPage, err := store.Skills().ListSkillGrants(ctx, skillstore.ListSkillGrantsInput{
		OrgID: testOrgID, SkillID: userSkill.ID, Actor: userPrincipal(developer.ID), Limit: 10,
	})
	if err != nil || len(grantPage.Grants) != 1 || grantPage.Grants[0].Grant.ID != grant.ID {
		t.Fatalf("list user skill grants = %+v, err=%v", grantPage, err)
	}

	visible, err := store.Skills().ListSkills(ctx, skillstore.ListSkillsInput{
		OrgID: testOrgID, Actor: userPrincipal(developer.ID), Limit: 10,
	})
	require.NoError(t, err, "list developer skills")
	for _, id := range []uuid.UUID{orgSkill.ID, projectSkill.ID, userSkill.ID} {
		require.True(t, containsSkill(visible.Skills, id), "developer list missing skill %s: %+v", id, visible.Skills)
	}

	otherVisible, err := store.Skills().ListSkills(ctx, skillstore.ListSkillsInput{
		OrgID: testOrgID, Actor: userPrincipal(other.ID), Limit: 10,
	})
	require.NoError(t, err, "list other skills")
	if !containsSkill(otherVisible.Skills, orgSkill.ID) ||
		containsSkill(otherVisible.Skills, projectSkill.ID) ||
		containsSkill(otherVisible.Skills, userSkill.ID) {
		t.Fatalf("other visibility mismatch: %+v", otherVisible.Skills)
	}

	first, err := store.Skills().ListSkills(ctx, skillstore.ListSkillsInput{
		OrgID: testOrgID, Actor: userPrincipal(developer.ID), Limit: 1,
	})
	require.NoError(t, err, "list first page")
	require.Len(t, first.Skills, 1, "first page = %+v", first)
	require.True(t, first.HasMore, "first page = %+v", first)
	second, err := store.Skills().ListSkills(ctx, skillstore.ListSkillsInput{
		OrgID: testOrgID, Actor: userPrincipal(developer.ID), Limit: 1,
		List: listing.Options{After: first.Next},
	})
	require.NoError(t, err, "list second page")
	require.Len(t, second.Skills, 1, "second page = %+v after first = %+v", second, first)
	require.NotEqual(t, first.Skills[0].ID, second.Skills[0].ID, "second page = %+v after first = %+v", second, first)

	projectPublicID, err := publicSkillID(projectSkill.ID)
	require.NoError(t, err, "encode project skill id")
	_, err = store.Skills().GetVisibleSkill(ctx, testOrgID, projectPublicID, userPrincipal(other.ID))
	require.True(t, storeerr.IsNotFound(err), "get project skill as non-member error = %v, want not found", err)
	err = store.Skills().DeleteSkill(ctx, skillstore.DeleteSkillInput{
		OrgID: testOrgID, SkillID: userSkill.ID, Actor: userPrincipal(other.ID),
	})
	require.True(t, storeerr.IsNotFound(err), "delete another user's skill error = %v, want not found", err)
	_, err = store.Skills().CreateSkillRevision(ctx, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerProject, OwnerProjectID: testProjectID,
		Name: "unauthorized", Description: "unauthorized", SkillMd: "# unauthorized",
		ArchiveBytes: []byte("unauthorized"), Actor: userPrincipal(other.ID),
	})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "create project skill as non-member error")
	_, err = store.Skills().GetVisibleSkill(ctx, testOrgID, userSkillPublicID, userPrincipal(viewer.ID))
	require.NoError(t, err, "get shared user skill as target project viewer")
	_, err = store.Skills().GetVisibleSkill(ctx, testOrgID, userSkillPublicID, userPrincipal(other.ID))
	require.True(t, storeerr.IsNotFound(err), "get shared user skill as non-member error = %v, want not found", err)
	_, err = store.Skills().CreateSkillRevisionForSkill(ctx, skillstore.CreateSkillRevisionForSkillInput{
		OrgID: testOrgID, SkillID: userSkill.ID, BaseRevisionID: userSkill.RevisionID,
		Name: userSkill.Name, Description: "viewer edit", SkillMd: "# viewer edit",
		ArchiveBytes: []byte("viewer edit"), Actor: userPrincipal(viewer.ID),
	})
	require.True(t, storeerr.IsNotFound(err), "revise shared user skill as viewer error = %v, want not found", err)
	_, err = store.Skills().DeleteSkillGrant(ctx, skillstore.DeleteSkillGrantInput{
		OrgID: testOrgID, SkillID: userSkill.ID, GrantID: grant.ID, Actor: userPrincipal(developer.ID),
	})
	require.NoError(t, err, "revoke user skill grant")
	_, err = store.Skills().GetVisibleSkill(ctx, testOrgID, userSkillPublicID, userPrincipal(viewer.ID))
	require.True(t, storeerr.IsNotFound(err), "get revoked user skill as viewer error = %v, want not found", err)
	resolved, missing, err = store.Skills().GetSkillsByIDsForCompile(ctx, skillstore.GetSkillsByIDsInput{
		OrgID: testOrgID, ProjectID: testProjectID, IDs: []string{userSkillPublicID},
	})
	if err != nil || len(resolved) != 0 || len(missing) != 1 {
		t.Fatalf("revoked user skill resolved=%+v missing=%+v err=%v", resolved, missing, err)
	}
	_, err = store.Skills().GetSkillForDispatch(ctx, testProjectID, userSkill.ID)
	require.True(t, storeerr.IsNotFound(err), "dispatch revoked user skill error = %v, want not found", err)
	requireBatchDispatchMatchesSingle(t, ctx, store, orgSkill.ID, projectSkill.ID, userSkill.ID)
}

func TestListSkillsForDispatchMatchesSingleDispatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin skill seed")
	defer func() { _ = tx.Rollback(ctx) }()
	insertSkill := func(name, ownerKind string, ownerProjectID *uuid.UUID, revisions ...string) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, tx.QueryRow(ctx, `
INSERT INTO skills(org_id, owner_kind, owner_project_id, name, created_at)
VALUES ($1, $2, $3, $4, now()) RETURNING id`, testOrgID, ownerKind, ownerProjectID, name).Scan(&id),
			"insert skill %s", name)
		for index, description := range revisions {
			_, err := tx.Exec(ctx, `
INSERT INTO skill_revisions(skill_id, revision, description, skill_md, archive_digest, created_at)
VALUES ($1, $2, $3, '# skill', 'sha256:test', now())`, id, index+1, description)
			require.NoError(t, err, "insert skill revision %s/%d", name, index+1)
		}
		return id
	}
	projectID := testProjectID
	projectSkill := insertSkill("dispatch-project-skill", "project", &projectID, "project v1", "project v2")
	grantedSkill := insertSkill("dispatch-granted-skill", "org", nil, "granted v1")
	ungrantedSkill := insertSkill("dispatch-ungranted-skill", "org", nil, "ungranted v1")
	_, err = tx.Exec(ctx, `
INSERT INTO skill_grants(org_id, skill_id, target_project_id, created_at) VALUES ($1, $2, $3, now())`,
		testOrgID, grantedSkill, testProjectID)
	require.NoError(t, err, "grant skill")
	require.NoError(t, tx.Commit(ctx), "commit skill seed")

	requireBatchDispatchMatchesSingle(t, ctx, store,
		ungrantedSkill, grantedSkill, testID("missing-dispatch-skill"), projectSkill, grantedSkill)
	entries, err := store.Skills().ListSkillCatalogEntries(ctx, testProjectID, []uuid.UUID{projectSkill})
	require.NoError(t, err, "batch catalog project skill")
	require.Len(t, entries, 1, "batch catalog project skill")
	require.Equal(t, "project v2", entries[0].Description, "batch catalog resolves the latest revision")

	empty, err := store.Skills().ListSkillCatalogEntries(ctx, testProjectID, nil)
	require.NoError(t, err, "batch catalog no skills")
	require.Empty(t, empty, "batch catalog no skills")
	_, err = store.Skills().ListSkillCatalogEntries(ctx, testProjectID, []uuid.UUID{projectSkill, uuid.Nil})
	require.EqualError(t, err, "skill id is required", "batch catalog nil skill id")
	_, err = store.Skills().ListSkillCatalogEntries(ctx, uuid.Nil, []uuid.UUID{projectSkill})
	require.EqualError(t, err, "project id is required", "batch catalog nil project id")
}

func requireBatchDispatchMatchesSingle(t *testing.T, ctx context.Context, store *Store, ids ...uuid.UUID) {
	t.Helper()
	want := map[uuid.UUID]skillstore.SkillCatalogEntry{}
	for _, id := range ids {
		record, err := store.Skills().GetSkillForDispatch(ctx, testProjectID, id)
		if storeerr.IsNotFound(err) {
			continue
		}
		require.NoError(t, err, "dispatch skill %s", id)
		want[id] = skillstore.SkillCatalogEntry{ID: record.ID, Name: record.Name, Description: record.Description}
	}
	got, err := store.Skills().ListSkillCatalogEntries(ctx, testProjectID, ids)
	require.NoError(t, err, "batch catalog skills")
	require.Len(t, got, len(want), "batch catalog skills = %+v, want %+v", got, want)
	for index, entry := range got {
		require.Equal(t, want[entry.ID], entry, "batch catalog skill %s", entry.ID)
		if index > 0 {
			require.Less(t, got[index-1].ID.String(), entry.ID.String(), "batch catalog order")
		}
	}
}

func TestDeleteSkillBlockedWhileActiveAgentReferencesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Skill Delete Admin", "admin")

	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerProject, OwnerProjectID: testProjectID,
		Name: "agent-referenced-skill", Actor: userPrincipal(admin.ID),
	})
	skillPublicID, err := publicSkillID(skill.ID)
	require.NoError(t, err, "encode skill id")
	sourceYAML := `
instruction: test
model:
  provider_config: openai-prod
  name: test
skills:
  - ` + skillPublicID + `
`
	configuredModel := ensureTestConfiguredModelForSource(t, ctx, store, sourceYAML)
	compiled, err := agentconfig.Compile(agentconfig.SourceFormatYAML, []byte(sourceYAML), agentconfig.CompileOptions{
		ResolveModelSelection: func(
			providerConfigName string,
			configuredModelName string,
		) (agentconfig.ResolvedModelSelection, error) {
			return resolvedTestModelSelection(configuredModel), nil
		},
		ResolveSkillID: func(id string) (agentconfig.SkillResolution, error) {
			return agentconfig.SkillResolution{ID: uuid.Must(publicid.Decode(publicid.KindSkill, id)), Name: skill.Name}, nil
		},
	})
	require.NoError(t, err, "compile agent yaml with skill")
	config, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:               testProjectID,
		Source:                  sourceYAML,
		SourceFormat:            "yaml",
		ConfiguredModelID:       configuredModel.ID,
		CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
		EffectiveDefinitionHash: compiled.Hash,
	})
	require.NoError(t, err, "create agent config with skill")
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: testProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err, "create agent")

	require.ErrorIs(t, store.Skills().DeleteSkill(ctx, skillstore.DeleteSkillInput{
		OrgID: testOrgID, SkillID: skill.ID, Actor: userPrincipal(admin.ID),
	}), storeerr.ErrConflict, "delete referenced skill error")
	_, err = store.Skills().GetSkillByPublicID(ctx, testOrgID, skillPublicID)
	require.NoError(t, err, "referenced skill should survive blocked delete")

	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, agent.ID, userPrincipal(admin.ID))
	require.NoError(t, err, "delete agent")
	require.NoError(t, store.Skills().DeleteSkill(ctx, skillstore.DeleteSkillInput{
		OrgID: testOrgID, SkillID: skill.ID, Actor: userPrincipal(admin.ID),
	}), "delete skill after agent deletion")
	_, err = store.Skills().GetSkillByPublicID(ctx, testOrgID, skillPublicID)
	require.True(t, storeerr.IsNotFound(err), "deleted skill lookup error = %v, want not found", err)
	assertSkillRevisionSetDeleted(t, ctx, store, skill.ID)
}

func TestSkillIdentityRequiresFirstRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	emptyID := testID("empty-skill-identity")

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin empty skill identity transaction")
	_, err = tx.Exec(ctx, `
INSERT INTO skills(id, org_id, owner_kind, name, created_at)
VALUES ($1, $2, 'org', 'repair-empty-identity', statement_timestamp())
`, emptyID, testOrgID)
	require.NoError(t, err, "insert empty skill identity")
	err = tx.Commit(ctx)
	require.True(t, isPgCode(err, "23514"), "commit empty skill identity error = %v, want check violation", err)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM skills WHERE id = $1`, emptyID).Scan(&count),
		"count empty skill identities")
	require.Equal(t, 0, count, "empty skill identity count")
}

func TestConcurrentInitialSkillUploadsShareIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newCoordinatedSkillBlobStore(integrationblob.MustOpen(t, ctx))
	defer blobs.releasePuts()
	store := NewStore(pool, WithBlobStore(blobs))
	admin := createSecretTestUser(t, ctx, store, "Concurrent skill admin", "admin")

	type uploadResult struct {
		record skillstore.SkillRecord
		err    error
	}
	results := make(chan uploadResult, 2)
	for revision := 1; revision <= 2; revision++ {

		go func() {
			record, err := store.Skills().CreateSkillRevision(context.Background(), skillstore.CreateSkillInput{
				OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: "concurrent-first-upload",
				Description:  "concurrent revision",
				SkillMd:      "# Concurrent revision",
				ArchiveBytes: []byte{byte(revision)},
				Actor:        identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: admin.ID},
			})
			results <- uploadResult{record: record, err: err}
		}()
	}

	firstKeys := make([]string, 0, 2)
	for len(firstKeys) < 2 {
		select {
		case key := <-blobs.putKeys:
			firstKeys = append(firstKeys, key)
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent skill uploads did not both reach blob storage")
		}
	}
	firstSkillKey := strings.Split(firstKeys[0], "/")
	secondSkillKey := strings.Split(firstKeys[1], "/")
	if len(firstSkillKey) < 2 || len(secondSkillKey) < 2 || firstSkillKey[1] == secondSkillKey[1] {
		t.Fatalf("initial uploads did not use distinct candidate identities: %q, %q", firstKeys[0], firstKeys[1])
	}
	blobs.releasePuts()

	first := <-results
	second := <-results
	require.NoError(t, first.err, "concurrent skill uploads errors")
	require.NoError(t, second.err, "concurrent skill uploads errors")
	require.True(t, blobs.deleteBounded, "candidate cleanup should have a deadline within 10 seconds")
	require.Equal(t, second.record.ID, first.record.ID, "concurrent skill identities")
	if revisions := map[int32]bool{
		first.record.Revision:  true,
		second.record.Revision: true,
	}; !revisions[1] || !revisions[2] || len(revisions) != 2 {
		t.Fatalf("concurrent revision numbers = %d and %d, want 1 and 2", first.record.Revision, second.record.Revision)
	}

	deleted := make(map[string]bool)
	for _, key := range blobs.deletedKeys() {
		deleted[key] = true
	}
	if deleted[firstKeys[0]] == deleted[firstKeys[1]] {
		t.Fatalf("candidate blob cleanup = %+v, want exactly one initial candidate removed", blobs.deletedKeys())
	}

	var identities, revisions int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(DISTINCT skill.id), count(revision.id)
FROM skills skill
JOIN skill_revisions revision ON revision.skill_id = skill.id
WHERE skill.org_id = $1
  AND skill.owner_kind = 'org'
  AND skill.name = 'concurrent-first-upload'
  AND skill.deleted_at IS NULL
  AND revision.deleted_at IS NULL
`, testOrgID).Scan(&identities, &revisions), "count concurrent skill identity and revisions")
	require.Equal(t, 1, identities, "concurrent skill identity/revision counts")
	require.Equal(t, 2, revisions, "concurrent skill identity/revision counts")
}

func TestSkillIdentityAndRevisionMutationPolicies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Skill mutation admin", "admin")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: "immutable-skill",
		Actor: identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: admin.ID},
	})

	for label, statement := range map[string]string{
		"identity":             `UPDATE skills SET name = name || '-changed' WHERE id = $1`,
		"revision":             `UPDATE skill_revisions SET description = description || '-changed' WHERE skill_id = $1`,
		"revision soft delete": `UPDATE skill_revisions SET deleted_at = statement_timestamp() WHERE skill_id = $1`,
		"revision delete":      `DELETE FROM skill_revisions WHERE skill_id = $1`,
		"identity delete":      `DELETE FROM skills WHERE id = $1`,
	} {
		_, err := pool.Exec(ctx, statement, skill.ID)
		require.True(t, isPgCode(err, "25006"), "%s mutation error = %v, want SQLSTATE 25006", label, err)
	}
}

func TestDeleteSkillLogsCleanupFailureAndContinues(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := newRecordingBlobStore()
	store := newIntegrationStore(pool, WithBlobStore(blobs))
	admin := createSecretTestUser(t, ctx, store, "Skill cleanup admin", "admin")
	input := skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerProject, OwnerProjectID: testProjectID,
		Name: "cleanup-skill", Actor: userPrincipal(admin.ID),
	}
	skill := createIntegrationSkill(t, ctx, store, input)
	createIntegrationSkill(t, ctx, store, input)
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	blobs.beforeDelete = func(deleteCtx context.Context) {
		got, _ := deleteCtx.Deadline()
		require.Equal(t, deadline, got, "cleanup should preserve the caller's deadline")
	}
	blobs.deleteErr = context.DeadlineExceeded
	var logs bytes.Buffer
	ctx = log.WithLogger(ctx, slog.New(log.NewJSONHandler(&logs, nil)))
	require.NoError(t, store.Skills().DeleteSkill(ctx, skillstore.DeleteSkillInput{
		OrgID: testOrgID, SkillID: skill.ID, Actor: input.Actor,
	}))
	require.Len(t, blobs.deleteKeys, 2)
	require.Equal(t, blobs.putKeys, blobs.deleteKeys)
	var warning map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &warning))
	require.Equal(t, "warn", warning["level"])
	require.Equal(t, float64(2), warning["unconfirmed"])
	require.Equal(t, context.DeadlineExceeded.Error(), warning["error"])
}

func TestProjectDeletionSoftDeletesSkillRevisionSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Project skill deletion admin", "admin")
	input := skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerProject, OwnerProjectID: testProjectID,
		Name: "project-deletion-skill", Actor: userPrincipal(admin.ID),
	}
	skill := createIntegrationSkill(t, ctx, store, input)
	createIntegrationSkill(t, ctx, store, input)

	_, err := store.Organizations().DeleteProject(ctx, testOrgID, testProjectID, input.Actor)
	require.NoError(t, err, "delete project with owned skill")
	assertSkillRevisionSetDeleted(t, ctx, store, skill.ID)
}

func TestOrganizationDeletionSoftDeletesSkillRevisionSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	owner := mustCreateIdentityUser(t, ctx, store, "org-skill-delete@example.com", "Org Skill Delete")
	created, err := store.Organizations().CreateOrgForUser(ctx, orglifecycle.CreateOrgForUserInput{
		UserID: owner.ID, Name: "Org Skill Delete", IdempotencyKey: "org-skill-delete",
	})
	require.NoError(t, err, "create organization for skill deletion")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: created.Org.ID, OwnerKind: skillstore.SkillOwnerOrg, Name: "organization-deletion-skill",
		Actor: identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: owner.ID},
	})

	_, err = store.Organizations().DeleteOrganization(ctx, created.Org.ID,
		identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: owner.ID})
	require.NoError(t, err, "delete organization with owned skill")
	assertSkillRevisionSetDeleted(t, ctx, store, skill.ID)
}

func assertSkillRevisionSetDeleted(t *testing.T, ctx context.Context, store *Store, skillID uuid.UUID) {
	t.Helper()
	var identityDeleted bool
	var liveRevisions int
	var revisionIDs []uuid.UUID
	require.NoError(t, store.pool.QueryRow(ctx, `
SELECT skill.deleted_at IS NOT NULL,
       count(*) FILTER (WHERE revision.deleted_at IS NULL),
       array_agg(revision.id)
FROM skills skill
JOIN skill_revisions revision ON revision.skill_id = skill.id
WHERE skill.id = $1
GROUP BY skill.deleted_at
`, skillID).Scan(&identityDeleted, &liveRevisions, &revisionIDs), "read deleted skill revision set")
	require.True(t, identityDeleted, "deleted skill revision set")
	require.Equal(t, 0, liveRevisions, "deleted skill revision set")
	skill := mustPublicID(t, publicid.KindSkill, skillID)
	for _, id := range revisionIDs {
		revision := mustPublicID(t, publicid.KindSkillRevision, id)
		_, _, err := store.Skills().LoadSkillArchive(ctx, skill, revision)
		require.ErrorIs(t, err, blobstore.ErrNotFound, "archive for revision %s", revision)
	}
}

func TestCreateSkillRevisionRechecksParentAfterLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Skill revision lock admin", "admin")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: "revision-parent-lock",
		Actor: userPrincipal(admin.ID),
	})

	blockingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin skill revision blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get skill revision blocker backend")
	_, err = blockingTx.Exec(ctx, `SELECT id FROM skills WHERE org_id = $1 AND id = $2 FOR UPDATE`, testOrgID, skill.ID)
	require.NoError(t, err, "lock skill for revision")
	done := make(chan error, 1)
	go func() {
		_, createErr := store.Skills().CreateSkillRevision(context.Background(), skillstore.CreateSkillInput{
			OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: skill.Name,
			Description: "second revision", SkillMd: "# Second revision",
			ArchiveBytes: []byte("second revision"), Actor: userPrincipal(admin.ID),
		})
		done <- createErr
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "-- name: LockSkill", blockingPID)
	_, err = blockingTx.Exec(
		ctx,
		`UPDATE skills SET deleted_at = statement_timestamp()
		 WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
		testOrgID,
		skill.ID,
	)
	require.NoError(t, err, "delete skill while revision creation waits")
	_, err = blockingTx.Exec(
		ctx,
		`UPDATE skill_revisions SET deleted_at = statement_timestamp()
		 WHERE skill_id = $1 AND deleted_at IS NULL`,
		skill.ID,
	)
	require.NoError(t, err, "delete skill revisions while creation waits")
	require.NoError(t, blockingTx.Commit(ctx), "commit skill deletion")
	err = <-done
	require.True(t, storeerr.IsNotFound(err), "create revision after skill deletion error = %v, want not found", err)
	var liveRevisions int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM skill_revisions WHERE skill_id = $1 AND deleted_at IS NULL`,
		skill.ID).Scan(&liveRevisions), "count live revisions after skill deletion")
	require.Equal(t, 0, liveRevisions, "live revisions after skill deletion")
}

func TestCreateSkillRevisionTimestampFollowsRevisionLockOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Skill revision timestamp admin", "admin")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: "revision-timestamp-order",
		Actor: userPrincipal(admin.ID),
	})

	blockingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin skill revision timestamp blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get skill revision timestamp blocker backend")
	_, err = blockingTx.Exec(ctx, `SELECT id FROM skills WHERE org_id = $1 AND id = $2 FOR UPDATE`, testOrgID, skill.ID)
	require.NoError(t, err, "lock skill for revision timestamp")
	type createResult struct {
		record skillstore.SkillRecord
		err    error
	}
	done := make(chan createResult, 1)
	go func() {
		record, createErr := store.Skills().CreateSkillRevision(context.Background(), skillstore.CreateSkillInput{
			OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: skill.Name,
			Description: "second revision", SkillMd: "# Second revision",
			ArchiveBytes: []byte("second revision"), Actor: userPrincipal(admin.ID),
		})
		done <- createResult{record: record, err: createErr}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "-- name: LockSkill", blockingPID)
	var lockReleaseFloor time.Time
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&lockReleaseFloor),
		"read skill revision lock release floor")
	require.NoError(t, blockingTx.Commit(ctx), "release skill revision lock")
	result := <-done
	require.NoError(t, result.err, "create second skill revision")
	require.Equal(t, int32(2), result.record.Revision, "skill revision")
	require.False(t, result.record.UpdatedAt.Before(lockReleaseFloor),
		"second revision created_at = %s, before lock release floor %s", result.record.UpdatedAt, lockReleaseFloor)
}

func TestDeleteSkillIncludesRevisionCommittedBeforeParentLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, WithBlobStore(integrationblob.MustOpen(t, ctx)))
	admin := createSecretTestUser(t, ctx, store, "Skill delete lock admin", "admin")
	skill := createIntegrationSkill(t, ctx, store, skillstore.CreateSkillInput{
		OrgID: testOrgID, OwnerKind: skillstore.SkillOwnerOrg, Name: "delete-parent-lock",
		Actor: userPrincipal(admin.ID),
	})

	blockingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin skill delete blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get skill delete blocker backend")
	_, err = blockingTx.Exec(ctx, `SELECT id FROM skills WHERE org_id = $1 AND id = $2 FOR UPDATE`, testOrgID, skill.ID)
	require.NoError(t, err, "lock skill for delete")
	done := make(chan error, 1)
	go func() {
		done <- store.Skills().DeleteSkill(context.Background(), skillstore.DeleteSkillInput{
			OrgID: testOrgID, SkillID: skill.ID, Actor: userPrincipal(admin.ID),
		})
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "-- name: LockSkill", blockingPID)
	_, err = blockingTx.Exec(
		ctx,
		`INSERT INTO skill_revisions(
		   skill_id, revision, description, skill_md, archive_digest, created_at
		 ) VALUES ($1, 2, 'second revision', '# Second revision', 'second-digest', statement_timestamp())`,
		skill.ID,
	)
	require.NoError(t, err, "insert revision while delete waits")
	var releaseFloor time.Time
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releaseFloor),
		"read skill lock release floor")
	require.NoError(t, blockingTx.Commit(ctx), "commit skill revision")
	require.NoError(t, <-done, "delete skill after revision")

	var revisionCount, liveRevisions int
	var deletedAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*), count(*) FILTER (WHERE revision.deleted_at IS NULL), skill.deleted_at
FROM skills skill
JOIN skill_revisions revision ON revision.skill_id = skill.id
WHERE skill.org_id = $1 AND skill.id = $2
GROUP BY skill.deleted_at
`, testOrgID, skill.ID).Scan(&revisionCount, &liveRevisions, &deletedAt), "read deleted skill revisions")
	require.Equal(t, 2, revisionCount, "skill revisions total/live")
	require.Equal(t, 0, liveRevisions, "skill revisions total/live")
	require.False(t, deletedAt.Before(releaseFloor), "skill deleted_at = %s, want at or after lock release floor %s",
		deletedAt, releaseFloor)
}

func createIntegrationSkill(
	t *testing.T,
	ctx context.Context,
	store *Store,
	input skillstore.CreateSkillInput,
) skillstore.SkillRecord {
	t.Helper()
	input.Description = "integration skill"
	input.SkillMd = "# Integration skill"
	input.ArchiveBytes = []byte("integration archive: " + input.Name)
	record, err := store.Skills().CreateSkillRevision(ctx, input)
	require.NoError(t, err, "create skill %q", input.Name)
	return record
}

func containsSkill(records []skillstore.SkillRecord, id uuid.UUID) bool {
	for _, record := range records {
		if record.ID == id {
			return true
		}
	}
	return false
}

func publicSkillID(id uuid.UUID) (string, error) {
	return publicid.Encode(publicid.KindSkill, id)
}
