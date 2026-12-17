package secretstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func (s *Store) RewrapSecretVersionsByKeyID(
	ctx context.Context,
	keyID string,
) (RewrapSecretVersionsByKeyIDResult, error) {
	if keyID == "" {
		return RewrapSecretVersionsByKeyIDResult{}, errors.New("key id is required")
	}
	if s.secretKeyWrapper == nil {
		return RewrapSecretVersionsByKeyIDResult{}, errors.New("secret key wrapper is required")
	}
	activeKeyID, err := s.secretKeyWrapper.ActiveKeyID(ctx)
	if err != nil {
		return RewrapSecretVersionsByKeyIDResult{}, err
	}
	if keyID == activeKeyID {
		return RewrapSecretVersionsByKeyIDResult{}, fmt.Errorf("cannot rewrap active key %q", keyID)
	}
	rows, err := s.q.ListSecretVersionsByKeyID(
		ctx,
		dbsqlc.ListSecretVersionsByKeyIDParams{KeyID: keyID},
	)
	if err != nil {
		return RewrapSecretVersionsByKeyIDResult{}, fmt.Errorf(
			"list secret versions by key id: %w",
			err,
		)
	}
	result := RewrapSecretVersionsByKeyIDResult{Scanned: len(rows)}
	for _, row := range rows {
		version := secretVersionFromListByKeyID(row)
		rewrapped, err := secrets.RewrapPayloadKey(
			ctx,
			s.secretKeyWrapper,
			encryptedPayloadFromSecretVersion(version),
			secrets.AssociatedData{
				OrgID:         version.OrgID.String(),
				SecretID:      version.SecretID.String(),
				VersionID:     version.ID.String(),
				VersionNumber: version.VersionNumber,
				Kind:          secrets.Kind(row.Kind),
			},
		)
		if err != nil {
			return result, err
		}
		if _, err := s.q.UpdateSecretVersionKeyEnvelope(
			ctx,
			dbsqlc.UpdateSecretVersionKeyEnvelopeParams{
				KeyID:             rewrapped.KeyID,
				DekWrappedBy:      rewrapped.DEKWrappedBy,
				EncryptedDek:      rewrapped.EncryptedDEK,
				EncryptedDekNonce: rewrapped.EncryptedDEKNonce,
				OrgID:             version.OrgID,
				SecretID:          version.SecretID,
				ID:                version.ID,
				PreviousKeyID:     keyID,
			},
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return result, fmt.Errorf("update secret version key envelope: %w", err)
		}
		result.Rewrapped++
	}
	remaining, err := s.q.CountSecretVersionsByKeyID(
		ctx,
		dbsqlc.CountSecretVersionsByKeyIDParams{KeyID: keyID},
	)
	if err != nil {
		return result, fmt.Errorf("count remaining secret versions by key id: %w", err)
	}
	result.Remaining = int(remaining)
	return result, nil
}

func (s *Store) AuthorizeSecretForProjectReference(
	ctx context.Context,
	input AuthorizeSecretForProjectReferenceInput,
) (bool, error) {
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil || input.SecretID == uuid.Nil {
		return false, invalidSecretRequest("org, project, and secret are required")
	}
	allowed, err := s.q.SecretAvailableToProject(
		ctx,
		dbsqlc.SecretAvailableToProjectParams{
			OrgID:     input.OrgID,
			ProjectID: &input.ProjectID,
			SecretID:  input.SecretID,
		},
	)
	if err != nil {
		return false, fmt.Errorf("authorize secret for project reference: %w", err)
	}
	return allowed, nil
}

func (s *Store) ValidateProjectSecretReference(
	ctx context.Context,
	orgID, projectID, secretID uuid.UUID,
	expectedKind secrets.Kind,
) error {
	if orgID == uuid.Nil || projectID == uuid.Nil || secretID == uuid.Nil || expectedKind == "" {
		return invalidSecretRequest("org, project, secret, and expected kind are required")
	}
	access, err := s.GetProjectAvailableSecret(ctx, orgID, projectID, secretID)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return fmt.Errorf("secret is not available to the project: %w", storeerr.ErrNotFound)
		}
		return err
	}
	if access.Secret.Kind != expectedKind {
		return invalidSecretRequest(
			"secret kind %q does not match expected kind %q",
			access.Secret.Kind,
			expectedKind,
		)
	}
	return nil
}

func (s *Store) ReadProjectAvailableSecretPayloadTx(
	ctx context.Context,
	tx pgx.Tx,
	input ReadProjectAvailableSecretPayloadInput,
) (SecretPayloadRecord, error) {
	reader := *s
	reader.q = s.q.WithTx(tx)
	return reader.ReadProjectAvailableSecretPayload(ctx, input)
}

func (s *Store) ReadProjectAvailableSecretPayload(
	ctx context.Context,
	input ReadProjectAvailableSecretPayloadInput,
) (SecretPayloadRecord, error) {
	if s.secretKeyWrapper == nil {
		return SecretPayloadRecord{}, errors.New("secret key wrapper is required")
	}
	if input.OrgID == uuid.Nil || input.ProjectID == uuid.Nil || input.SecretID == uuid.Nil || input.Kind == "" {
		return SecretPayloadRecord{}, invalidSecretRequest("org, project, secret, and expected kind are required")
	}
	access, err := s.GetProjectAvailableSecret(ctx, input.OrgID, input.ProjectID, input.SecretID)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return SecretPayloadRecord{}, fmt.Errorf("secret is not available to the project: %w", storeerr.ErrNotFound)
		}
		return SecretPayloadRecord{}, err
	}
	record := access.Secret
	if record.Kind != input.Kind {
		return SecretPayloadRecord{}, invalidSecretRequest(
			"secret kind %q does not match expected kind %q",
			record.Kind,
			input.Kind,
		)
	}
	version, err := s.q.GetSecretVersion(
		ctx,
		dbsqlc.GetSecretVersionParams{
			OrgID:    input.OrgID,
			SecretID: input.SecretID,
			ID:       record.CurrentVersionID,
		},
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SecretPayloadRecord{}, storeerr.ErrNotFound
		}
		return SecretPayloadRecord{}, fmt.Errorf("get current secret version: %w", err)
	}
	versionRecord := secretVersionFromGetSQLC(version)
	payload, err := secrets.DecryptPayload(
		ctx,
		s.secretKeyWrapper,
		encryptedPayloadFromSecretVersion(versionRecord),
		secrets.AssociatedData{
			OrgID:         versionRecord.OrgID.String(),
			SecretID:      versionRecord.SecretID.String(),
			VersionID:     versionRecord.ID.String(),
			VersionNumber: versionRecord.VersionNumber,
			Kind:          record.Kind,
		},
	)
	if err != nil {
		return SecretPayloadRecord{}, fmt.Errorf("decrypt secret payload: %w", err)
	}
	return SecretPayloadRecord{
		Payload:                   payload,
		CurrentVersionID:          record.CurrentVersionID,
		OAuthAccessTokenExpires:   version.OauthAccessTokenExpires,
		OAuthAccessTokenRemaining: time.Duration(version.OauthAccessTokenRemainingSeconds * float64(time.Second)),
	}, nil
}

func (s *Store) currentMCPURLTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	orgID, secretID uuid.UUID,
) (string, error) {
	if s.secretKeyWrapper == nil {
		return "", errors.New("secret key wrapper is required")
	}
	row, err := qtx.GetCurrentSecretPayload(ctx, dbsqlc.GetCurrentSecretPayloadParams{OrgID: orgID, ID: secretID})
	if err != nil {
		return "", fmt.Errorf("get current secret payload: %w", err)
	}
	version := secretVersionFromCurrentPayloadSQLC(row)
	payload, err := secrets.DecryptPayload(
		ctx,
		s.secretKeyWrapper,
		encryptedPayloadFromSecretVersion(version),
		secrets.AssociatedData{
			OrgID:         version.OrgID.String(),
			SecretID:      version.SecretID.String(),
			VersionID:     version.ID.String(),
			VersionNumber: version.VersionNumber,
			Kind:          secrets.Kind(row.Kind),
		},
	)
	if err != nil {
		return "", fmt.Errorf("decrypt secret payload: %w", err)
	}
	return payload[secrets.KeyMCPURL], nil
}

// ReadOrgOwnedSecretPayloadTx reads through the caller's transaction, so a
// caller already holding a connection does not need a second one from the pool.
func (s *Store) ReadOrgOwnedSecretPayloadTx(
	ctx context.Context,
	tx pgx.Tx,
	input ReadOrgOwnedSecretPayloadInput,
) (SecretPayloadRecord, error) {
	reader := *s
	reader.q = s.q.WithTx(tx)
	return reader.ReadOrgOwnedSecretPayload(ctx, input)
}

func (s *Store) ReadOrgOwnedSecretPayload(
	ctx context.Context,
	input ReadOrgOwnedSecretPayloadInput,
) (SecretPayloadRecord, error) {
	if s.secretKeyWrapper == nil {
		return SecretPayloadRecord{}, errors.New("secret key wrapper is required")
	}
	if input.OrgID == uuid.Nil || input.SecretID == uuid.Nil || input.Kind == "" {
		return SecretPayloadRecord{}, invalidSecretRequest("org, secret, management kind, and kind are required")
	}
	if err := management.Validate(input.ManagementKind); err != nil {
		return SecretPayloadRecord{}, invalidSecretRequest("%v", err)
	}
	row, err := s.q.GetCurrentSecretPayload(ctx, dbsqlc.GetCurrentSecretPayloadParams{
		OrgID: input.OrgID, ID: input.SecretID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SecretPayloadRecord{}, storeerr.ErrNotFound
		}
		return SecretPayloadRecord{}, fmt.Errorf("get current secret payload: %w", err)
	}
	return s.orgOwnedSecretPayload(ctx, row, input.ManagementKind, input.Kind)
}

func (s *Store) ReadOrgOwnedSecretPayloads(
	ctx context.Context,
	input ReadOrgOwnedSecretPayloadsInput,
) (map[uuid.UUID]SecretPayloadRead, error) {
	if s.secretKeyWrapper == nil {
		return nil, errors.New("secret key wrapper is required")
	}
	if input.OrgID == uuid.Nil || len(input.SecretIDs) == 0 || slices.Contains(input.SecretIDs, uuid.Nil) ||
		input.Kind == "" {
		return nil, invalidSecretRequest("org, secret, management kind, and kind are required")
	}
	if err := management.Validate(input.ManagementKind); err != nil {
		return nil, invalidSecretRequest("%v", err)
	}
	rows, err := s.q.GetCurrentSecretPayloads(ctx, dbsqlc.GetCurrentSecretPayloadsParams{
		OrgID: input.OrgID, Ids: input.SecretIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("get current secret payloads: %w", err)
	}
	reads := make(map[uuid.UUID]SecretPayloadRead, len(input.SecretIDs))
	for _, secretID := range input.SecretIDs {
		reads[secretID] = SecretPayloadRead{Err: storeerr.ErrNotFound}
	}
	for _, row := range rows {
		record, err := s.orgOwnedSecretPayload(ctx, dbsqlc.GetCurrentSecretPayloadRow(row), input.ManagementKind, input.Kind)
		reads[row.SecretID] = SecretPayloadRead{Record: record, Err: err}
	}
	return reads, nil
}

func (s *Store) orgOwnedSecretPayload(
	ctx context.Context,
	row dbsqlc.GetCurrentSecretPayloadRow,
	managementKind management.Kind,
	kind secrets.Kind,
) (SecretPayloadRecord, error) {
	if row.OwnerKind != string(SecretOwnerOrg) || row.ManagementKind != string(managementKind) {
		return SecretPayloadRecord{}, storeerr.ErrNotFound
	}
	if row.Kind != string(kind) {
		return SecretPayloadRecord{}, invalidSecretRequest(
			"secret kind %q does not match expected kind %q", row.Kind, kind,
		)
	}
	versionRecord := secretVersionFromCurrentPayloadSQLC(row)
	payload, err := secrets.DecryptPayload(
		ctx,
		s.secretKeyWrapper,
		encryptedPayloadFromSecretVersion(versionRecord),
		secrets.AssociatedData{
			OrgID:         versionRecord.OrgID.String(),
			SecretID:      versionRecord.SecretID.String(),
			VersionID:     versionRecord.ID.String(),
			VersionNumber: versionRecord.VersionNumber,
			Kind:          secrets.Kind(row.Kind),
		},
	)
	if err != nil {
		return SecretPayloadRecord{}, fmt.Errorf("decrypt secret payload: %w", err)
	}
	return SecretPayloadRecord{
		Payload:                   payload,
		CurrentVersionID:          row.ID,
		OAuthAccessTokenExpires:   row.OauthAccessTokenExpires,
		OAuthAccessTokenRemaining: time.Duration(row.OauthAccessTokenRemainingSeconds * float64(time.Second)),
	}, nil
}
