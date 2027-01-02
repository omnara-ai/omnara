package agentexecution

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

var ErrUnitClosed = errors.New("agent execution unit is closed")
var ErrUnitAborted = errors.New("agent execution unit requires rollback")
var ErrLockPlan = errors.New("agent execution lock plan must be restarted")

type Unit struct {
	creations         []resourceguard.Creation
	cell              *AgentCell
	expanded          retryPlan
	claimedAgent      uuid.UUID
	tx                pgx.Tx
	notifications     *notifications.TxNotifications
	finishedTurns     map[uuid.UUID][]uuid.UUID
	handles           map[uuid.UUID]*Handle
	exclusiveProjects map[uuid.UUID]struct{}
	runtimeLocked     bool
	closed            bool
	aborted           bool
	finalizing        bool
}

func newUnit(cell *AgentCell, tx pgx.Tx) *Unit {
	return &Unit{
		cell: cell, tx: tx, notifications: notifications.NewTxNotifications(),
		handles:           make(map[uuid.UUID]*Handle),
		exclusiveProjects: make(map[uuid.UUID]struct{}),
	}
}

func (u *Unit) DB() unitDB { return unitDB{unit: u} }

func (u *Unit) TrackCreation(creation resourceguard.Creation) {
	u.creations = append(u.creations, creation)
}

func (u *Unit) Notifications() *notifications.TxNotifications { return u.notifications }

func (u *Unit) active() error {
	if u.closed {
		return ErrUnitClosed
	}
	if u.aborted {
		return ErrUnitAborted
	}
	return nil
}

func (u *Unit) Commit(ctx context.Context, operation string) (err error) {
	if err := u.active(); err != nil {
		return err
	}
	if u.finalizing {
		return errors.New("cannot commit during unit finalization")
	}
	u.finalizing = true
	defer func() {
		if err != nil {
			u.aborted = true
		}
	}()
	// The execution head and delivery rows are ordered writes. Validate every
	// result before checking resource limits or attempting COMMIT.
	batch := newPipeline(u.DB())
	if err := u.queueExecution(ctx, batch); err != nil {
		return err
	}
	if err := u.queueWebhooks(ctx, batch); err != nil {
		return err
	}
	u.queueOtelExports(ctx, batch)
	if err := batch.send(ctx); err != nil {
		return err
	}
	if err := resourceguard.CheckCreations(ctx, u.DB(), u.creations); err != nil {
		return err
	}
	if err := u.tx.Commit(ctx); err != nil {
		u.closed = true
		var postgres *pgconn.PgError
		knownAbort := errors.As(err, &postgres) &&
			(postgres.SeverityUnlocalized == "ERROR" || postgres.Severity == "ERROR") &&
			postgres.Code != "40003" && !strings.HasPrefix(postgres.Code, "08")
		if !knownAbort && !errors.Is(err, pgx.ErrTxCommitRollback) && !pgconn.SafeToRetry(err) {
			return fmt.Errorf("commit %s: %w", operation, errors.Join(storeerr.ErrCommitOutcomeUnknown, err))
		}
		return fmt.Errorf("commit %s: %w", operation, err)
	}
	u.closed = true
	u.notifications.Flush(context.WithoutCancel(ctx), u.cell.publisher)
	return nil
}

// CommitWithReceipt resolves a lost acknowledgement using a read-only
// check of an identity unique to this transaction. Only a positive match
// permits the same post-commit notifications as an acknowledged commit.
func (u *Unit) CommitWithReceipt(
	ctx context.Context, operation string,
	confirm func(context.Context) (bool, error),
) error {
	commitErr := u.Commit(ctx, operation)
	if !errors.Is(commitErr, storeerr.ErrCommitOutcomeUnknown) {
		return commitErr
	}
	// The driver may have lost COMMIT because its caller was canceled.
	// The receipt has its own time budget and lock plan. Retry only the read.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	committed, err := storeutil.RetryTransaction(cleanup, "resolve_execution_commit", func() (bool, error) {
		return replan(cleanup, confirm)
	})
	if err != nil || !committed {
		return errors.Join(commitErr, err)
	}
	u.notifications.Flush(context.WithoutCancel(ctx), u.cell.publisher)
	return nil
}

func (u *Unit) Rollback(ctx context.Context) error {
	if u.closed {
		return pgx.ErrTxClosed
	}
	u.closed = true
	return u.tx.Rollback(ctx)
}

func (u *Unit) orderedHandles() []*Handle {
	handles := slices.Collect(maps.Values(u.handles))
	slices.SortFunc(handles, func(a, b *Handle) int {
		return lifecyclelock.CompareAgentRefs(a.route.ref(), b.route.ref())
	})
	return handles
}
