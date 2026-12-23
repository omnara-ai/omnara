package skillstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/skillops"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) CreateSkillRevision(ctx context.Context, input CreateSkillInput) (SkillRecord, error) {
	skillID, identityExists, err := s.findSkillIdentity(ctx, input)
	if err != nil {
		return SkillRecord{}, err
	}
	if !identityExists {
		skillID, err = uuid.NewV7()
		if err != nil {
			return SkillRecord{}, fmt.Errorf("generate skill id: %w", err)
		}
	}
	return s.createSkillRevisionForIdentity(ctx, skillID, identityExists, uuid.Nil, input)
}

func (s *Store) createSkillRevisionForIdentity(
	ctx context.Context,
	skillID uuid.UUID,
	identityExists bool,
	baseRevisionID uuid.UUID,
	input CreateSkillInput,
) (SkillRecord, error) {
	if err := s.validateCreateSkillInput(ctx, input); err != nil {
		return SkillRecord{}, err
	}
	if s.blobs == nil {
		return SkillRecord{}, errors.New("skill storage requires a blob store")
	}
	for {
		publicID, err := publicid.Encode(publicid.KindSkill, skillID)
		if err != nil {
			return SkillRecord{}, fmt.Errorf("encode skill public id: %w", err)
		}

		revisionID, err := uuid.NewV7()
		if err != nil {
			return SkillRecord{}, fmt.Errorf("generate skill revision id: %w", err)
		}
		publicRevisionID, err := publicid.Encode(publicid.KindSkillRevision, revisionID)
		if err != nil {
			return SkillRecord{}, fmt.Errorf("encode skill revision public id: %w", err)
		}
		blobKey := skillops.ArchiveKey(publicID, publicRevisionID)
		blobMeta, err := s.blobs.PutBlob(ctx, blobKey, input.ArchiveBytes)
		if err != nil {
			return SkillRecord{}, fmt.Errorf("upload skill archive: %w", err)
		}
		cleanupBlob := func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			skillops.Purge(cleanupCtx, s.blobs, []skillops.ArchiveRef{
				{SkillID: skillID, RevisionID: revisionID},
			})
		}
		if blobMeta.Digest == "" {
			cleanupBlob()
			return SkillRecord{}, errors.New("blob store did not return an archive digest")
		}

		insertResult, err := s.insertSkillRevision(
			ctx,
			skillID,
			revisionID,
			!identityExists,
			baseRevisionID,
			input,
			blobMeta.Digest,
		)
		if err != nil {
			if !insertResult.databaseMayReferenceArchive {
				cleanupBlob()
			}
			return SkillRecord{}, err
		}
		if insertResult.retrySkillID != uuid.Nil {
			cleanupBlob()
			skillID = insertResult.retrySkillID
			identityExists = true
			continue
		}
		return insertResult.record, nil
	}
}

type CreateSkillRevisionForSkillInput struct {
	OrgID          uuid.UUID
	SkillID        uuid.UUID
	BaseRevisionID uuid.UUID
	Name           string
	Description    string
	SkillMd        string
	ArchiveBytes   []byte
	Actor          identitystore.PrincipalRecord
}

func (s *Store) CreateSkillRevisionForSkill(
	ctx context.Context,
	input CreateSkillRevisionForSkillInput,
) (SkillRecord, error) {
	if input.OrgID == uuid.Nil || input.SkillID == uuid.Nil {
		return SkillRecord{}, invalidSkillRequest("org and skill are required")
	}
	record, err := s.getSkill(ctx, input.OrgID, input.SkillID)
	if err != nil {
		return SkillRecord{}, err
	}
	if err := s.authorizeSkillManage(ctx, record, input.Actor); err != nil {
		if errors.Is(err, storeerr.ErrUnauthorized) {
			return SkillRecord{}, storeerr.ErrNotFound
		}
		return SkillRecord{}, err
	}
	if input.Name != record.Name {
		return SkillRecord{}, invalidSkillName(
			"SKILL.md frontmatter `name` %q must match the skill's name %q",
			input.Name, record.Name,
		)
	}
	return s.createSkillRevisionForIdentity(ctx, record.ID, true, input.BaseRevisionID, CreateSkillInput{
		OrgID:          input.OrgID,
		OwnerKind:      record.OwnerKind,
		OwnerProjectID: record.OwnerProjectID,
		OwnerUserID:    record.OwnerUserID,
		Name:           input.Name,
		Description:    input.Description,
		SkillMd:        input.SkillMd,
		ArchiveBytes:   input.ArchiveBytes,
		Actor:          input.Actor,
	})
}

func (s *Store) insertSkillRevision(
	ctx context.Context,
	skillID, revisionID uuid.UUID,
	createIdentity bool,
	baseRevisionID uuid.UUID,
	input CreateSkillInput,
	archiveDigest string,
) (skillRevisionInsertResult, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return skillRevisionInsertResult{}, fmt.Errorf("begin create skill revision: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if input.OwnerProjectID == uuid.Nil {
		if err := lifecyclelock.EnterActiveOrganization(ctx, tx, input.OrgID); err != nil {
			return skillRevisionInsertResult{}, err
		}
	} else if err := lifecyclelock.EnterActiveProject(
		ctx,
		tx,
		input.OrgID,
		input.OwnerProjectID,
	); err != nil {
		return skillRevisionInsertResult{}, err
	}
	if input.OwnerKind == SkillOwnerUser {
		if err := lockActiveUserSkillOwnerTx(ctx, qtx, input.OrgID, input.OwnerUserID); err != nil {
			return skillRevisionInsertResult{}, err
		}
	}
	if createIdentity {
		if err := resourceguard.Lock(
			ctx,
			qtx,
			"skills",
			resourceguard.OwnerScope(
				input.OrgID,
				input.OwnerKind,
				input.OwnerProjectID,
				input.OwnerUserID,
			),
		); err != nil {
			return skillRevisionInsertResult{}, err
		}
		existing, err := qtx.GetSkillIDByName(ctx, skillIdentityLookupParams(input))
		if err == nil {
			if existing != skillID {
				return skillRevisionInsertResult{retrySkillID: existing}, nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return skillRevisionInsertResult{}, fmt.Errorf("look up skill by name: %w", err)
		} else {
			limits, err := resourceguard.ResolveLimits(ctx, qtx, input.OrgID)
			if err != nil {
				return skillRevisionInsertResult{}, err
			}
			skillCount, err := qtx.CountActiveSkillsForOwner(
				ctx,
				dbsqlc.CountActiveSkillsForOwnerParams{
					OrgID:          input.OrgID,
					OwnerKind:      input.OwnerKind,
					OwnerProjectID: storeutil.IDFromNil(input.OwnerProjectID),
					OwnerUserID:    storeutil.IDFromNil(input.OwnerUserID),
				},
			)
			if err != nil {
				return skillRevisionInsertResult{}, fmt.Errorf("count active skills: %w", err)
			}
			if skillCount >= limits.MaxActiveSkillsPerOwner {
				return skillRevisionInsertResult{}, fmt.Errorf(
					"active skills limit of %d reached: %w",
					limits.MaxActiveSkillsPerOwner,
					storeerr.ErrConflict,
				)
			}
			if _, err := qtx.InsertSkill(ctx, dbsqlc.InsertSkillParams{
				ID:             skillID,
				OrgID:          input.OrgID,
				OwnerKind:      input.OwnerKind,
				OwnerProjectID: storeutil.IDFromNil(input.OwnerProjectID),
				OwnerUserID:    storeutil.IDFromNil(input.OwnerUserID),
				Name:           input.Name,
			}); err != nil {
				return skillRevisionInsertResult{}, fmt.Errorf("insert skill: %w", err)
			}
		}
	}
	if err := lockSkillTx(ctx, qtx, input.OrgID, skillID); err != nil {
		return skillRevisionInsertResult{}, err
	}
	if baseRevisionID != uuid.Nil {
		latest, err := qtx.GetLatestSkillRevisionID(ctx, dbsqlc.GetLatestSkillRevisionIDParams{SkillID: skillID})
		if err != nil {
			return skillRevisionInsertResult{}, fmt.Errorf("get latest skill revision: %w", err)
		}
		if latest != baseRevisionID {
			return skillRevisionInsertResult{}, fmt.Errorf(
				"skill was updated concurrently: %w",
				storeerr.ErrConflict,
			)
		}
	}
	revision, err := qtx.NextSkillRevision(ctx, dbsqlc.NextSkillRevisionParams{SkillID: skillID})
	if err != nil {
		return skillRevisionInsertResult{}, fmt.Errorf("compute next skill revision: %w", err)
	}
	if _, err := qtx.InsertSkillRevision(ctx, dbsqlc.InsertSkillRevisionParams{
		ID:            revisionID,
		SkillID:       skillID,
		Revision:      revision,
		Description:   input.Description,
		SkillMd:       input.SkillMd,
		ArchiveDigest: archiveDigest,
	}); err != nil {
		return skillRevisionInsertResult{}, fmt.Errorf("insert skill revision: %w", err)
	}
	row, err := qtx.GetSkillByID(ctx, dbsqlc.GetSkillByIDParams{ID: skillID})
	if err != nil {
		return skillRevisionInsertResult{}, fmt.Errorf("get skill after revision insert: %w", err)
	}
	result := skillRevisionInsertResult{record: skillRecordFromSQLC(row)}
	if err := tx.Commit(ctx); err != nil {
		result.databaseMayReferenceArchive = !errors.Is(err, pgx.ErrTxCommitRollback)
		return result, fmt.Errorf("commit create skill revision: %w", err)
	}
	result.databaseMayReferenceArchive = true
	return result, nil
}

func skillIdentityLookupParams(input CreateSkillInput) dbsqlc.GetSkillIDByNameParams {
	return dbsqlc.GetSkillIDByNameParams{
		OrgID:          input.OrgID,
		OwnerKind:      input.OwnerKind,
		Name:           input.Name,
		OwnerProjectID: storeutil.IDFromNil(input.OwnerProjectID),
		OwnerUserID:    storeutil.IDFromNil(input.OwnerUserID),
	}
}

func (s *Store) findSkillIdentity(ctx context.Context, input CreateSkillInput) (uuid.UUID, bool, error) {
	existing, err := s.q.GetSkillIDByName(ctx, skillIdentityLookupParams(input))
	if err == nil {
		return existing, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, fmt.Errorf("look up skill by name: %w", err)
	}
	return uuid.Nil, false, nil
}
