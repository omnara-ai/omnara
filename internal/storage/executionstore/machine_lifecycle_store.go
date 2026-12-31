package executionstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	DefaultPoolMachineProvisionFailureLimit = 3

	defaultMachineLifecycleListLimit     = 20
	poolMachineProvisioningLeaseDuration = 3 * time.Minute
	poolMachineDeletionLeaseDuration     = 2 * time.Minute
	StaleMachineBootstrapAge             = 5 * time.Minute
	missingProviderResourceFinalityAge   = 24 * time.Hour
	deletedPoolMachineRecheckAge         = time.Hour
	machineDeletingReason                = "machine_deleting"
)

type PoolMachineProvisionFailureInput struct {
	OrgID                  uuid.UUID
	MachineID              uuid.UUID
	ProvisionAttempt       int32
	LifecycleReasonCode    string
	LifecycleReasonMessage string
	RetryDelay             time.Duration
}

type AdmitPoolMachineProvisioningInput struct {
	OrgID            uuid.UUID
	MachineID        uuid.UUID
	MachinePoolID    uuid.UUID
	ProvisionAttempt int32
	Facts            MachineResourceFacts
}

type PoolMachineProvisioningAdmission struct {
	Facts     MachineResourceFacts
	UpdatedAt time.Time
}

type RecordPoolMachineProvisioningResourceInput struct {
	OrgID              uuid.UUID
	MachineID          uuid.UUID
	ProviderResourceID string
	ProvisionAttempt   int32
}

type RecordPoolMachineDeletionResourceInput struct {
	OrgID              uuid.UUID
	MachineID          uuid.UUID
	ProviderResourceID string
	DeleteAttempt      int32
}

type PoolMachineProviderResourceObservation struct {
	ProviderResourceID string
	UpdatedAt          time.Time
}

type MachineDeletingInput struct {
	OrgID                    uuid.UUID
	MachineID                uuid.UUID
	LifecycleReasonCode      string
	LifecycleReasonMessage   string
	ExpectedLifecycleVersion int64
}

type MachineDeleteFailureInput struct {
	OrgID                  uuid.UUID
	MachineID              uuid.UUID
	LifecycleReasonCode    string
	LifecycleReasonMessage string
	RetryDelay             time.Duration
	DeleteAttempt          int32
}

type PoolMachineCleanupCandidate struct {
	Machine       MachineRecord
	ReasonCode    string
	ReasonMessage string
}

type ExpiredIdlePoolMachine struct {
	OrgID     uuid.UUID
	MachineID uuid.UUID
}

type DeletedPoolMachine struct {
	OrgID     uuid.UUID
	MachineID uuid.UUID
}

type ManagedWorkDeniedPoolMachine struct {
	OrgID            uuid.UUID
	MachineID        uuid.UUID
	LifecycleVersion int64
}

type PoolMachineDeletionClaim struct {
	Machine                            MachineRecord
	CanFinalizeMissingProviderResource bool
	CanAbandonProviderResource         bool
}

type PoolMachineProvisioningClaim struct {
	Machine                   MachineRecord
	GrantProjectID            uuid.UUID
	BindingEnvironmentOverlay MachineEnvironmentOverlay
}

func (s *Store) ClaimPoolMachineForProvisioning(
	ctx context.Context,
	orgID, machineID uuid.UUID,
) (PoolMachineProvisioningClaim, bool, error) {
	if orgID == uuid.Nil || machineID == uuid.Nil {
		return PoolMachineProvisioningClaim{}, false, errors.New("org and machine are required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return PoolMachineProvisioningClaim{}, false, fmt.Errorf("begin claim pool machine for provisioning: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockPoolMachineForProvisioningClaim(
		ctx,
		dbsqlc.LockPoolMachineForProvisioningClaimParams{OrgID: orgID, ID: machineID},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PoolMachineProvisioningClaim{}, false, nil
		}
		return PoolMachineProvisioningClaim{}, false, fmt.Errorf("lock pool machine for provisioning claim: %w", err)
	}
	row, err := qtx.ClaimPoolMachineForProvisioning(
		ctx,
		dbsqlc.ClaimPoolMachineForProvisioningParams{
			OrgID:                orgID,
			ID:                   machineID,
			ClaimTimeoutSeconds:  int64(poolMachineProvisioningLeaseDuration / time.Second),
			MaxProvisionAttempts: DefaultPoolMachineProvisionFailureLimit,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProvisioningClaim{}, false, nil
	}
	if err != nil {
		return PoolMachineProvisioningClaim{}, false, fmt.Errorf("claim pool machine for provisioning: %w", err)
	}
	bindingEnvironmentOverlay, err := machineEnvironmentOverlayFromColumns(
		row.BindingEnvOverlay,
		row.BindingSecretEnvOverlay,
	)
	if err != nil {
		return PoolMachineProvisioningClaim{}, false, fmt.Errorf("pool machine binding environment overlay: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return PoolMachineProvisioningClaim{}, false, fmt.Errorf("commit pool machine provisioning claim: %w", err)
	}
	return PoolMachineProvisioningClaim{
		Machine:                   machineRecordFromClaimPoolProvisioningSQLC(row),
		GrantProjectID:            storeutil.IDFromPtr(row.GrantProjectID),
		BindingEnvironmentOverlay: bindingEnvironmentOverlay,
	}, true, nil
}

func (s *Store) AdmitPoolMachineProvisioning(
	ctx context.Context,
	input AdmitPoolMachineProvisioningInput,
) (PoolMachineProvisioningAdmission, error) {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil || input.MachinePoolID == uuid.Nil {
		return PoolMachineProvisioningAdmission{}, errors.New(
			"org, machine, and machine pool are required",
		)
	}
	if input.ProvisionAttempt <= 0 {
		return PoolMachineProvisioningAdmission{}, errors.New("provision attempt is required")
	}
	resolved, err := resourcesFromMachineProvisioning(MachineProvisioningConfig{
		CPU:      input.Facts.CPU,
		MemoryMB: input.Facts.MemoryMB,
	})
	if err != nil {
		return PoolMachineProvisioningAdmission{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"begin admit pool machine provisioning: %w",
			err,
		)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	projectID, err := qtx.LockPoolMachineGrant(
		ctx,
		dbsqlc.LockPoolMachineGrantParams{
			OrgID:     input.OrgID,
			MachineID: input.MachineID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProvisioningAdmission{}, storeerr.Tag(
			storeerr.ErrStateTransitionConflict,
			errors.New("machine pool is no longer available to this project"),
		)
	}
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"lock pool machine grant for provisioning: %w",
			err,
		)
	}
	locked, err := qtx.LockPoolMachineProvisioningResources(
		ctx,
		dbsqlc.LockPoolMachineProvisioningResourcesParams{
			OrgID:            input.OrgID,
			ID:               input.MachineID,
			MachinePoolID:    storeutil.IDFromNil(input.MachinePoolID),
			ProvisionAttempt: input.ProvisionAttempt,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"machine provisioning claim changed: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"lock pool machine provisioning resources: %w",
			err,
		)
	}
	current := MachineResourceFacts{
		CPU:      storeutil.IntPtr(locked.Cpu),
		MemoryMB: storeutil.IntPtr(locked.MemoryMb),
	}
	if current.CPU != nil && !storeutil.SameIntPtr(current.CPU, input.Facts.CPU) {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"provider resolved a different cpu: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if current.MemoryMB != nil && !storeutil.SameIntPtr(current.MemoryMB, input.Facts.MemoryMB) {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"provider resolved a different memory_mb: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if storeutil.SameIntPtr(current.CPU, input.Facts.CPU) &&
		storeutil.SameIntPtr(current.MemoryMB, input.Facts.MemoryMB) {
		if err := tx.Commit(ctx); err != nil {
			return PoolMachineProvisioningAdmission{}, fmt.Errorf(
				"commit replayed pool machine provisioning admission: %w",
				err,
			)
		}
		return PoolMachineProvisioningAdmission{
			Facts:     current,
			UpdatedAt: locked.UpdatedAt,
		}, nil
	}
	poolGrant, err := qtx.GetActiveProjectMachinePoolGrantForLaunch(
		ctx,
		dbsqlc.GetActiveProjectMachinePoolGrantForLaunchParams{
			OrgID:         input.OrgID,
			ProjectID:     projectID,
			MachinePoolID: input.MachinePoolID,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProvisioningAdmission{}, storeerr.Tag(
			storeerr.ErrStateTransitionConflict,
			errors.New("machine pool is no longer available to this project"),
		)
	}
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"load pool machine capacity for provisioning: %w",
			err,
		)
	}
	currentResources, err := resourcesFromMachineProvisioning(MachineProvisioningConfig{
		CPU:      current.CPU,
		MemoryMB: current.MemoryMB,
	})
	if err != nil {
		return PoolMachineProvisioningAdmission{}, err
	}
	poolUsage, err := qtx.GetActivePoolMachineUsage(
		ctx,
		dbsqlc.GetActivePoolMachineUsageParams{
			OrgID:         input.OrgID,
			MachinePoolID: storeutil.IDFromNil(input.MachinePoolID),
		},
	)
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"get pool usage for provisioning: %w",
			err,
		)
	}
	if err := checkProvisioningResourceAdmission(
		poolUsage.Cpu,
		poolUsage.MemoryMb,
		currentResources,
		resolved,
		MachineResourceLimits{
			MaxTotalCPU:        storeutil.IntPtr(poolGrant.PoolMaxTotalCpu),
			MaxTotalMemoryMB:   storeutil.IntPtr(poolGrant.PoolMaxTotalMemoryMb),
			MinMachineCPU:      storeutil.IntPtr(poolGrant.PoolMinMachineCpu),
			MinMachineMemoryMB: storeutil.IntPtr(poolGrant.PoolMinMachineMemoryMb),
			MaxMachineCPU:      storeutil.IntPtr(poolGrant.PoolMaxMachineCpu),
			MaxMachineMemoryMB: storeutil.IntPtr(poolGrant.PoolMaxMachineMemoryMb),
		},
	); err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf("machine pool %w", err)
	}
	projectUsage, err := qtx.GetActiveProjectMachinePoolUsage(
		ctx,
		dbsqlc.GetActiveProjectMachinePoolUsageParams{
			OrgID:         input.OrgID,
			ProjectID:     projectID,
			MachinePoolID: storeutil.IDFromNil(input.MachinePoolID),
		},
	)
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"get project pool usage for provisioning: %w",
			err,
		)
	}
	if err := checkProvisioningResourceAdmission(
		projectUsage.Cpu,
		projectUsage.MemoryMb,
		currentResources,
		resolved,
		MachineResourceLimits{
			MaxTotalCPU:        storeutil.IntPtr(poolGrant.GrantMaxTotalCpu),
			MaxTotalMemoryMB:   storeutil.IntPtr(poolGrant.GrantMaxTotalMemoryMb),
			MinMachineCPU:      storeutil.IntPtr(poolGrant.GrantMinMachineCpu),
			MinMachineMemoryMB: storeutil.IntPtr(poolGrant.GrantMinMachineMemoryMb),
			MaxMachineCPU:      storeutil.IntPtr(poolGrant.GrantMaxMachineCpu),
			MaxMachineMemoryMB: storeutil.IntPtr(poolGrant.GrantMaxMachineMemoryMb),
		},
	); err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf("project machine pool %w", err)
	}
	row, err := qtx.EnrichPoolMachineProvisioningResources(
		ctx,
		dbsqlc.EnrichPoolMachineProvisioningResourcesParams{
			Cpu:              storeutil.Int32Ptr(input.Facts.CPU),
			MemoryMb:         storeutil.Int32Ptr(input.Facts.MemoryMB),
			OrgID:            input.OrgID,
			ID:               input.MachineID,
			MachinePoolID:    storeutil.IDFromNil(input.MachinePoolID),
			ProvisionAttempt: input.ProvisionAttempt,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"machine provisioning facts changed: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"persist pool machine provisioning resources: %w",
			err,
		)
	}
	admission := PoolMachineProvisioningAdmission{
		Facts: MachineResourceFacts{
			CPU:      storeutil.IntPtr(row.Cpu),
			MemoryMB: storeutil.IntPtr(row.MemoryMb),
		},
		UpdatedAt: row.UpdatedAt,
	}
	if err := tx.Commit(ctx); err != nil {
		return PoolMachineProvisioningAdmission{}, fmt.Errorf(
			"commit pool machine provisioning admission: %w",
			err,
		)
	}
	return admission, nil
}

func (s *Store) RecordPoolMachineProvisioningResource(
	ctx context.Context,
	input RecordPoolMachineProvisioningResourceInput,
) (PoolMachineProviderResourceObservation, error) {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil ||
		strings.TrimSpace(input.ProviderResourceID) == "" {
		return PoolMachineProviderResourceObservation{}, errors.New(
			"org, machine, and provider resource id are required",
		)
	}
	if input.ProvisionAttempt <= 0 {
		return PoolMachineProviderResourceObservation{}, errors.New("provision attempt is required")
	}
	row, err := s.q.RecordPoolMachineProvisioningResource(
		ctx,
		dbsqlc.RecordPoolMachineProvisioningResourceParams{
			ProviderResourceID: input.ProviderResourceID,
			OrgID:              input.OrgID,
			ID:                 input.MachineID,
			ProvisionAttempt:   input.ProvisionAttempt,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProviderResourceObservation{}, fmt.Errorf(
			"record pool machine provisioning resource: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if err != nil {
		return PoolMachineProviderResourceObservation{}, fmt.Errorf(
			"record pool machine provisioning resource: %w",
			err,
		)
	}
	return PoolMachineProviderResourceObservation{
		ProviderResourceID: row.ProviderResourceID,
		UpdatedAt:          row.UpdatedAt,
	}, nil
}

func (s *Store) CompletePoolMachineProvisioning(
	ctx context.Context,
	orgID, machineID uuid.UUID,
	providerResourceID, sandboxURL string,
	provisionAttempt int32,
) error {
	if orgID == uuid.Nil || machineID == uuid.Nil || providerResourceID == "" {
		return errors.New("org, machine, and provider resource id are required")
	}
	if provisionAttempt <= 0 {
		return errors.New("provision attempt is required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin complete pool machine provisioning: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockPoolMachineForProvisioningClaim(
		ctx,
		dbsqlc.LockPoolMachineForProvisioningClaimParams{OrgID: orgID, ID: machineID},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.ErrStateTransitionConflict
		}
		return fmt.Errorf("lock pool machine for provisioning completion: %w", err)
	}
	_, err = qtx.CompletePoolMachineProvisioning(
		ctx,
		dbsqlc.CompletePoolMachineProvisioningParams{
			OrgID:              orgID,
			ID:                 machineID,
			ProviderResourceID: storeutil.TextFromEmpty(providerResourceID),
			SandboxUrl:         storeutil.TextFromEmpty(sandboxURL),
			ProvisionAttempt:   provisionAttempt,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrStateTransitionConflict
	}
	if err != nil {
		return fmt.Errorf("complete pool machine provisioning: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit complete pool machine provisioning: %w", err)
	}
	return nil
}

func (s *Store) MarkPoolMachineProvisionFailed(
	ctx context.Context,
	input PoolMachineProvisionFailureInput,
) error {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil {
		return errors.New("org and machine are required")
	}
	if input.ProvisionAttempt <= 0 {
		return errors.New("provision attempt is required")
	}
	if input.RetryDelay < time.Millisecond {
		return errors.New("retry delay must be at least one millisecond")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin mark pool machine provision failed: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockPoolMachineForProvisioningClaim(
		ctx,
		dbsqlc.LockPoolMachineForProvisioningClaimParams{OrgID: input.OrgID, ID: input.MachineID},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.ErrStateTransitionConflict
		}
		return fmt.Errorf("lock pool machine for provisioning failure: %w", err)
	}
	_, err = qtx.MarkPoolMachineProvisionFailed(
		ctx,
		dbsqlc.MarkPoolMachineProvisionFailedParams{
			OrgID:                  input.OrgID,
			ID:                     input.MachineID,
			ProvisionAttempt:       input.ProvisionAttempt,
			LifecycleReasonCode:    storeutil.TextFromEmpty(input.LifecycleReasonCode),
			LifecycleReasonMessage: input.LifecycleReasonMessage,
			RetryDelayMilliseconds: input.RetryDelay.Milliseconds(),
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrStateTransitionConflict
	}
	if err != nil {
		return fmt.Errorf("mark pool machine provision failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit mark pool machine provision failed: %w", err)
	}
	return nil
}

func (s *Store) MarkPoolMachineDeleting(ctx context.Context, input MachineDeletingInput) (MachineRecord, bool, error) {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil {
		return MachineRecord{}, false, errors.New("org and machine are required")
	}
	if input.LifecycleReasonCode == "" || input.LifecycleReasonMessage == "" {
		return MachineRecord{}, false, errors.New("lifecycle reason code and message are required")
	}
	if input.ExpectedLifecycleVersion <= 0 {
		return MachineRecord{}, false, errors.New("expected lifecycle version is required")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return MachineRecord{}, false, fmt.Errorf("begin mark pool machine deleting: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockMachineForLifecycle(
		ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: input.OrgID, ID: input.MachineID},
	); errors.Is(err, pgx.ErrNoRows) {
		return MachineRecord{}, false, nil
	} else if err != nil {
		return MachineRecord{}, false, fmt.Errorf("lock pool machine for deletion intent: %w", err)
	}
	row, err := qtx.MarkPoolMachineDeleting(ctx, dbsqlc.MarkPoolMachineDeletingParams{
		OrgID:                    input.OrgID,
		ID:                       input.MachineID,
		LifecycleReasonCode:      storeutil.TextFromEmpty(input.LifecycleReasonCode),
		LifecycleReasonMessage:   input.LifecycleReasonMessage,
		ExpectedLifecycleVersion: input.ExpectedLifecycleVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return MachineRecord{}, false, nil
	}
	if err != nil {
		return MachineRecord{}, false, fmt.Errorf("mark pool machine deleting: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return MachineRecord{}, false, fmt.Errorf("commit mark pool machine deleting: %w", err)
	}
	return machineRecordFromMarkPoolMachineDeletingSQLC(row), true, nil
}

func (s *Store) ListPoolMachinesForProvisioning(
	ctx context.Context,
	limit int32,
) ([]MachineRecord, error) {
	if limit <= 0 {
		limit = defaultMachineLifecycleListLimit
	}
	rows, err := s.q.ListPoolMachinesForProvisioning(
		ctx,
		dbsqlc.ListPoolMachinesForProvisioningParams{
			MaxProvisionAttempts: DefaultPoolMachineProvisionFailureLimit,
			LimitCount:           limit,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list pool machines for provisioning: %w", err)
	}
	out := make([]MachineRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, machineRecordFromListPoolProvisioningSQLC(row))
	}
	return out, nil
}

func (s *Store) ListPoolMachinesForCleanup(
	ctx context.Context,
	provisionFailureLimit, limit int32,
) ([]PoolMachineCleanupCandidate, error) {
	if provisionFailureLimit <= 0 {
		provisionFailureLimit = DefaultPoolMachineProvisionFailureLimit
	}
	if limit <= 0 {
		limit = defaultMachineLifecycleListLimit
	}
	rows, err := s.q.ListPoolMachinesForCleanup(
		ctx,
		dbsqlc.ListPoolMachinesForCleanupParams{
			MaxProvisionAttempts:     provisionFailureLimit,
			StaleBootstrapAgeSeconds: int64(StaleMachineBootstrapAge / time.Second),
			LimitCount:               limit,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list pool machines for cleanup: %w", err)
	}
	out := make([]PoolMachineCleanupCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, poolMachineCleanupCandidateFromSQLC(row))
	}
	return out, nil
}

func (s *Store) ListExpiredIdlePoolMachines(
	ctx context.Context,
	limit int32,
) ([]ExpiredIdlePoolMachine, error) {
	if limit <= 0 {
		limit = defaultMachineLifecycleListLimit
	}
	rows, err := s.q.ListExpiredIdlePoolMachines(
		ctx,
		dbsqlc.ListExpiredIdlePoolMachinesParams{LimitCount: limit},
	)
	if err != nil {
		return nil, fmt.Errorf("list expired idle pool machines: %w", err)
	}
	out := make([]ExpiredIdlePoolMachine, 0, len(rows))
	for _, row := range rows {
		out = append(out, ExpiredIdlePoolMachine{OrgID: row.OrgID, MachineID: row.MachineID})
	}
	return out, nil
}

func (s *Store) ListDeletedPoolMachinesForRecheck(ctx context.Context) ([]DeletedPoolMachine, error) {
	rows, err := s.q.ListDeletedPoolMachinesForRecheck(
		ctx,
		dbsqlc.ListDeletedPoolMachinesForRecheckParams{
			RecheckAgeSeconds: int64(deletedPoolMachineRecheckAge / time.Second),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("list deleted pool machines for recheck: %w", err)
	}
	out := make([]DeletedPoolMachine, 0, len(rows))
	for _, row := range rows {
		out = append(out, DeletedPoolMachine{OrgID: row.OrgID, MachineID: row.MachineID})
	}
	return out, nil
}

func (s *Store) ListManagedWorkDeniedPoolMachines(
	ctx context.Context,
	limit int32,
) ([]ManagedWorkDeniedPoolMachine, error) {
	if limit <= 0 {
		limit = defaultMachineLifecycleListLimit
	}
	rows, err := s.q.ListManagedWorkDeniedPoolMachines(
		ctx,
		dbsqlc.ListManagedWorkDeniedPoolMachinesParams{LimitCount: limit},
	)
	if err != nil {
		return nil, fmt.Errorf("list managed work denied pool machines: %w", err)
	}
	out := make([]ManagedWorkDeniedPoolMachine, 0, len(rows))
	for _, row := range rows {
		out = append(out, ManagedWorkDeniedPoolMachine{
			OrgID:            row.OrgID,
			MachineID:        row.MachineID,
			LifecycleVersion: row.LifecycleVersion,
		})
	}
	return out, nil
}

func (s *Store) MarkManagedWorkDeniedPoolMachineDeleting(
	ctx context.Context,
	machine ManagedWorkDeniedPoolMachine,
) (bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("begin mark managed work denied pool machine deleting: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockMachineForLifecycle(
		ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: machine.OrgID, ID: machine.MachineID},
	); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("lock managed work denied pool machine: %w", err)
	}
	marked, err := qtx.MarkManagedWorkDeniedPoolMachineDeleting(
		ctx,
		dbsqlc.MarkManagedWorkDeniedPoolMachineDeletingParams{
			OrgID:                    machine.OrgID,
			ID:                       machine.MachineID,
			ExpectedLifecycleVersion: machine.LifecycleVersion,
		},
	)
	if err != nil {
		return false, fmt.Errorf("mark managed work denied pool machine deleting: %w", err)
	}
	if marked == 0 {
		return false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit mark managed work denied pool machine deleting: %w", err)
	}
	return true, nil
}

func (s *Store) ClaimExpiredIdlePoolMachineDeletion(
	ctx context.Context,
	orgID, machineID uuid.UUID,
) (PoolMachineDeletionClaim, bool, error) {
	if orgID == uuid.Nil || machineID == uuid.Nil {
		return PoolMachineDeletionClaim{}, false, errors.New("org and machine are required")
	}
	type transactionResult struct {
		claim   PoolMachineDeletionClaim
		claimed bool
	}
	retried, retryErr := agentexecution.Retry(ctx,
		"claim_expired_idle_pool_machine_deletion",
		func(ctx context.Context) (transactionResult, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return transactionResult{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			tx := unit.DB()
			txNotifications := unit.Notifications()
			qtx := dbsqlc.New(tx)
			if _, err := qtx.LockMachineForLifecycle(
				ctx,
				dbsqlc.LockMachineForLifecycleParams{OrgID: orgID, ID: machineID},
			); errors.Is(err, pgx.ErrNoRows) {
				return transactionResult{}, nil
			} else if err != nil {
				return transactionResult{}, fmt.Errorf("lock expired idle pool machine deletion: %w", err)
			}
			row, err := qtx.ClaimExpiredIdlePoolMachineDeletion(
				ctx,
				dbsqlc.ClaimExpiredIdlePoolMachineDeletionParams{
					OrgID:               orgID,
					ID:                  machineID,
					ClaimTimeoutSeconds: int64(poolMachineDeletionLeaseDuration / time.Second),
				},
			)
			if errors.Is(err, pgx.ErrNoRows) {
				return transactionResult{}, nil
			}
			if err != nil {
				return transactionResult{}, fmt.Errorf("claim expired idle pool machine deletion: %w", err)
			}
			claim := expiredIdlePoolMachineDeletionClaimFromSQLC(row)
			claim, err = s.finalizePoolMachineDeletionClaimTx(
				ctx,
				unit,
				qtx,
				txNotifications,
				claim,
				machineDeletingReason,
			)
			if err != nil {
				return transactionResult{}, err
			}
			if err := unit.Commit(ctx, "claim expired idle pool machine deletion"); err != nil {
				return transactionResult{}, err
			}
			return transactionResult{claim, true}, nil
		})
	return retried.claim, retried.claimed, retryErr
}

func (s *Store) ClaimPoolMachineDeletion(
	ctx context.Context,
	input MachineDeletingInput,
) (PoolMachineDeletionClaim, bool, error) {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil {
		return PoolMachineDeletionClaim{}, false, errors.New("org and machine are required")
	}
	if input.ExpectedLifecycleVersion <= 0 {
		return PoolMachineDeletionClaim{}, false, errors.New("expected lifecycle version is required")
	}
	type transactionResult struct {
		claim   PoolMachineDeletionClaim
		claimed bool
	}
	retried, retryErr := agentexecution.Retry(ctx,
		"claim_pool_machine_deletion",
		func(ctx context.Context) (transactionResult, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return transactionResult{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			tx := unit.DB()
			txNotifications := unit.Notifications()
			qtx := dbsqlc.New(tx)
			if _, err := qtx.LockMachineForLifecycle(
				ctx,
				dbsqlc.LockMachineForLifecycleParams{OrgID: input.OrgID, ID: input.MachineID},
			); errors.Is(err, pgx.ErrNoRows) {
				return transactionResult{}, nil
			} else if err != nil {
				return transactionResult{}, fmt.Errorf("lock pool machine for deletion claim: %w", err)
			}
			row, err := qtx.ClaimPoolMachineDeletion(ctx, dbsqlc.ClaimPoolMachineDeletionParams{
				OrgID:                             input.OrgID,
				ID:                                input.MachineID,
				LifecycleReasonCode:               storeutil.TextFromEmpty(input.LifecycleReasonCode),
				LifecycleReasonMessage:            input.LifecycleReasonMessage,
				ExpectedLifecycleVersion:          input.ExpectedLifecycleVersion,
				MaxProvisionAttempts:              DefaultPoolMachineProvisionFailureLimit,
				StaleBootstrapAgeSeconds:          int64(StaleMachineBootstrapAge / time.Second),
				ClaimTimeoutSeconds:               int64(poolMachineDeletionLeaseDuration / time.Second),
				MissingResourceFinalityAgeSeconds: int64(missingProviderResourceFinalityAge / time.Second),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return transactionResult{}, nil
			}
			if err != nil {
				return transactionResult{}, fmt.Errorf("claim pool machine deletion: %w", err)
			}
			claim := poolMachineDeletionClaimFromSQLC(row)
			claim, err = s.finalizePoolMachineDeletionClaimTx(
				ctx,
				unit,
				qtx,
				txNotifications,
				claim,
				machineDeletingReason,
			)
			if err != nil {
				return transactionResult{}, err
			}
			if err := unit.Commit(ctx, "claim pool machine deletion"); err != nil {
				return transactionResult{}, err
			}
			return transactionResult{claim, true}, nil
		})
	return retried.claim, retried.claimed, retryErr
}

func (s *Store) finalizePoolMachineDeletionClaimTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	txNotifications *notifications.TxNotifications,
	claim PoolMachineDeletionClaim,
	terminalWorkReason string,
) (PoolMachineDeletionClaim, error) {
	machine := claim.Machine
	active, err := qtx.ListActiveDaemonRuntimesForUpdate(
		ctx,
		dbsqlc.ListActiveDaemonRuntimesForUpdateParams{
			OrgID: machine.OrgID, MachineID: machine.ID,
		},
	)
	if err != nil {
		return PoolMachineDeletionClaim{}, fmt.Errorf("list active runtimes for deletion intent: %w", err)
	}
	for _, runtime := range active {
		if _, err := qtx.ForceEndDaemonRuntime(ctx, dbsqlc.ForceEndDaemonRuntimeParams{
			OrgID:     machine.OrgID,
			MachineID: machine.ID,
			ID:        runtime.ID,
			Reason:    storeutil.TextFromEmpty(machineDeletingReason),
			Message:   "",
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return PoolMachineDeletionClaim{}, fmt.Errorf("end runtime for deletion intent: %w", err)
		}
		txNotifications.AddDaemonRuntimeEnded(
			runtime.ID,
			runtime.MachineID,
			notifications.DaemonRuntimeEndMachineDecommissioned,
		)
	}
	if err := completeMachineLifecycleTerminalWorkTx(
		ctx,
		unit,
		qtx,
		machine.OrgID,
		machine.ID,
		terminalWorkReason,
	); err != nil {
		return PoolMachineDeletionClaim{}, err
	}
	if err := qtx.RevokeMachineDaemonTokensForMachine(
		ctx,
		dbsqlc.RevokeMachineDaemonTokensForMachineParams{
			OrgID: machine.OrgID, MachineID: machine.ID, Reason: machineDeletingReason,
		},
	); err != nil {
		return PoolMachineDeletionClaim{}, fmt.Errorf(
			"revoke machine daemon tokens for deletion intent: %w",
			err,
		)
	}
	lease, err := qtx.FinalizePoolMachineDeletionClaim(
		ctx,
		dbsqlc.FinalizePoolMachineDeletionClaimParams{
			ClaimTimeoutSeconds:      int64(poolMachineDeletionLeaseDuration / time.Second),
			OrgID:                    machine.OrgID,
			ID:                       machine.ID,
			ExpectedLifecycleVersion: machine.LifecycleVersion,
			DeleteAttempt:            machine.DeleteAttempts,
		},
	)
	if err != nil {
		return PoolMachineDeletionClaim{}, fmt.Errorf("finalize pool machine deletion claim: %w", err)
	}
	claim.Machine.NextReconcileAfter = lease.NextReconcileAfter
	claim.Machine.UpdatedAt = lease.UpdatedAt
	return claim, nil
}

func (s *Store) RecordPoolMachineDeletionResource(
	ctx context.Context,
	input RecordPoolMachineDeletionResourceInput,
) (PoolMachineProviderResourceObservation, error) {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil ||
		strings.TrimSpace(input.ProviderResourceID) == "" {
		return PoolMachineProviderResourceObservation{}, errors.New(
			"org, machine, and provider resource id are required",
		)
	}
	if input.DeleteAttempt <= 0 {
		return PoolMachineProviderResourceObservation{}, errors.New("delete attempt is required")
	}
	row, err := s.q.RecordPoolMachineDeletionResource(
		ctx,
		dbsqlc.RecordPoolMachineDeletionResourceParams{
			ProviderResourceID: input.ProviderResourceID,
			OrgID:              input.OrgID,
			ID:                 input.MachineID,
			DeleteAttempt:      input.DeleteAttempt,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return PoolMachineProviderResourceObservation{}, fmt.Errorf(
			"record pool machine deletion resource: %w",
			storeerr.ErrStateTransitionConflict,
		)
	}
	if err != nil {
		return PoolMachineProviderResourceObservation{}, fmt.Errorf(
			"record pool machine deletion resource: %w",
			err,
		)
	}
	return PoolMachineProviderResourceObservation{
		ProviderResourceID: row.ProviderResourceID,
		UpdatedAt:          row.UpdatedAt,
	}, nil
}

func (s *Store) MarkMachineDeleteFailed(ctx context.Context, input MachineDeleteFailureInput) error {
	if input.OrgID == uuid.Nil || input.MachineID == uuid.Nil {
		return errors.New("org and machine are required")
	}
	if input.DeleteAttempt <= 0 {
		return errors.New("delete attempt is required")
	}
	if input.RetryDelay < time.Millisecond {
		return errors.New("retry delay must be at least one millisecond")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin mark machine delete failed: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := dbsqlc.New(tx)
	if _, err := qtx.LockPoolMachineDeletionAttemptForLifecycle(
		ctx,
		dbsqlc.LockPoolMachineDeletionAttemptForLifecycleParams{
			OrgID:         input.OrgID,
			ID:            input.MachineID,
			DeleteAttempt: input.DeleteAttempt,
		},
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storeerr.ErrStateTransitionConflict
		}
		return fmt.Errorf("lock pool machine for deletion failure: %w", err)
	}
	_, err = qtx.MarkMachineDeleteFailed(
		ctx,
		dbsqlc.MarkMachineDeleteFailedParams{
			OrgID:                  input.OrgID,
			ID:                     input.MachineID,
			LifecycleReasonCode:    storeutil.TextFromEmpty(input.LifecycleReasonCode),
			LifecycleReasonMessage: input.LifecycleReasonMessage,
			RetryDelayMilliseconds: input.RetryDelay.Milliseconds(),
			DeleteAttempt:          input.DeleteAttempt,
		},
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return storeerr.ErrStateTransitionConflict
	}
	if err != nil {
		return fmt.Errorf("mark machine delete failed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit mark machine delete failed: %w", err)
	}
	return nil
}

func (s *Store) CompletePoolMachineDeletion(
	ctx context.Context,
	orgID, machineID uuid.UUID,
	deleteAttempt int32,
) error {
	return s.completePoolMachineDeletion(ctx, orgID, machineID, deleteAttempt, "provider_deleted", "")
}

func (s *Store) AbandonPoolMachineDeletion(
	ctx context.Context,
	orgID, machineID uuid.UUID,
	deleteAttempt int32,
	reasonMessage string,
) error {
	return s.completePoolMachineDeletion(
		ctx,
		orgID,
		machineID,
		deleteAttempt,
		"provider_resource_abandoned",
		reasonMessage,
	)
}

func (s *Store) completePoolMachineDeletion(
	ctx context.Context,
	orgID, machineID uuid.UUID,
	deleteAttempt int32,
	reasonCode, reasonMessage string,
) error {
	if orgID == uuid.Nil || machineID == uuid.Nil {
		return errors.New("org and machine are required")
	}
	if deleteAttempt <= 0 {
		return errors.New("delete attempt is required")
	}
	_, retryErr := agentexecution.Retry(ctx,
		"complete_pool_machine_deletion",
		func(ctx context.Context) (struct{}, error) {
			unit, err := s.cell.Begin(ctx)
			if err != nil {
				return struct{}{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			tx := unit.DB()
			txNotifications := unit.Notifications()
			qtx := dbsqlc.New(tx)
			poolID, err := qtx.GetPoolMachinePoolIDForLifecycle(
				ctx,
				dbsqlc.GetPoolMachinePoolIDForLifecycleParams{OrgID: orgID, ID: machineID},
			)
			if errors.Is(err, pgx.ErrNoRows) {
				return struct{}{}, storeerr.ErrStateTransitionConflict
			}
			if err != nil {
				return struct{}{}, fmt.Errorf("load machine pool for deletion completion: %w", err)
			}
			if poolID == nil {
				return struct{}{}, errors.New("pool machine has no machine pool")
			}
			if err := lifecyclelock.Pools(
				ctx,
				tx,
				[]lifecyclelock.PoolRef{{OrgID: orgID, PoolID: *poolID}},
			); err != nil {
				return struct{}{}, err
			}
			lockedMachine, err := qtx.LockPoolMachineDeletionAttemptForLifecycle(
				ctx,
				dbsqlc.LockPoolMachineDeletionAttemptForLifecycleParams{
					OrgID:         orgID,
					ID:            machineID,
					DeleteAttempt: deleteAttempt,
				},
			)
			if errors.Is(err, pgx.ErrNoRows) {
				return struct{}{}, storeerr.ErrStateTransitionConflict
			}
			if err != nil {
				return struct{}{}, fmt.Errorf("lock machine for deletion completion: %w", err)
			}
			if lockedMachine.MachinePoolID == nil || *lockedMachine.MachinePoolID != *poolID {
				return struct{}{}, errors.New("pool machine changed machine pool during deletion completion")
			}
			active, err := qtx.ListActiveDaemonRuntimesForUpdate(
				ctx,
				dbsqlc.ListActiveDaemonRuntimesForUpdateParams{OrgID: orgID, MachineID: machineID},
			)
			if err != nil {
				return struct{}{}, fmt.Errorf("list active runtimes for deletion completion: %w", err)
			}
			for _, runtime := range active {
				if _, err := qtx.ForceEndDaemonRuntime(ctx, dbsqlc.ForceEndDaemonRuntimeParams{
					OrgID:     orgID,
					MachineID: machineID,
					ID:        runtime.ID,
					Reason:    storeutil.TextFromEmpty("machine_deleted"),
					Message:   "",
				}); err != nil &&
					!errors.Is(err, pgx.ErrNoRows) {
					return struct{}{}, fmt.Errorf("end runtime for deletion completion: %w", err)
				}
				txNotifications.AddDaemonRuntimeEnded(
					runtime.ID,
					runtime.MachineID,
					notifications.DaemonRuntimeEndMachineDecommissioned,
				)
			}
			if err := completeMachineLifecycleTerminalWorkTx(
				ctx,
				unit,
				qtx,
				orgID,
				machineID,
				"machine_deleted",
			); err != nil {
				return struct{}{}, err
			}
			if err := qtx.RevokeMachineDaemonTokensForMachine(ctx, dbsqlc.RevokeMachineDaemonTokensForMachineParams{
				OrgID:     orgID,
				MachineID: machineID,
				Reason:    "machine_deleted",
			}); err != nil {
				return struct{}{}, fmt.Errorf("revoke machine daemon tokens for deletion completion: %w", err)
			}
			if err := qtx.ReleaseAgentMachineBindingsForMachine(ctx, dbsqlc.ReleaseAgentMachineBindingsForMachineParams{
				OrgID:     orgID,
				MachineID: machineID,
			}); err != nil {
				return struct{}{}, fmt.Errorf("release agent machine bindings for deletion completion: %w", err)
			}
			if err := qtx.DeletePoolProjectMachineGrantsForMachine(
				ctx,
				dbsqlc.DeletePoolProjectMachineGrantsForMachineParams{
					OrgID:     orgID,
					MachineID: machineID,
				},
			); err != nil {
				return struct{}{}, fmt.Errorf("delete pool project machine grants for deletion completion: %w", err)
			}
			if _, err := qtx.DeletePoolMachine(ctx, dbsqlc.DeletePoolMachineParams{
				LifecycleReasonCode:    storeutil.TextFromEmpty(reasonCode),
				LifecycleReasonMessage: reasonMessage,
				OrgID:                  orgID,
				ID:                     machineID,
				DeleteAttempt:          deleteAttempt,
			}); err != nil {
				return struct{}{}, fmt.Errorf("delete machine for deletion completion: %w", err)
			}
			if err := qtx.ReleaseMachinePoolCredentialIfIdle(ctx, dbsqlc.ReleaseMachinePoolCredentialIfIdleParams{
				OrgID:         orgID,
				MachinePoolID: *poolID,
			}); err != nil {
				return struct{}{}, fmt.Errorf("release machine pool credential for deletion completion: %w", err)
			}
			if _, err := qtx.DestroyUnreferencedSecretVersionsForDeletedOrg(
				ctx,
				dbsqlc.DestroyUnreferencedSecretVersionsForDeletedOrgParams{OrgID: orgID},
			); err != nil {
				return struct{}{}, fmt.Errorf("destroy deleted-org secret versions for deletion completion: %w", err)
			}
			if err := unit.Commit(ctx, "complete pool machine deletion"); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, nil
		})
	return retryErr
}
