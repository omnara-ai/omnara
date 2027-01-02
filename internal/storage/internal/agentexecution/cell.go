package agentexecution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

type transactionBeginner interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

type AgentCell struct {
	database      executiondb.DBTX
	pool          transactionBeginner
	publisher     notifications.PostCommitPublisher
	retryBackoff  func(int, string) time.Duration
	costEstimator modelprice.Estimator
}

func NewCell(
	pool *pgxpool.Pool,
	publisher notifications.PostCommitPublisher,
	retryBackoff func(int, string) time.Duration,
	costEstimator modelprice.Estimator,
) *AgentCell {
	if retryBackoff == nil {
		retryBackoff = modelprotocol.RetryBackoff
	}
	database := executionPool{Pool: storeutil.WrapPool(pool), raw: pool}
	return &AgentCell{
		pool:          database,
		database:      database,
		publisher:     publisher,
		retryBackoff:  retryBackoff,
		costEstimator: costEstimator,
	}
}

func (c *AgentCell) Begin(ctx context.Context) (*Unit, error) {
	plan, ok := ctx.Value(lockPlanKey{}).(retryPlan)
	if !ok {
		return nil, errors.New("agent execution unit requires a retry boundary")
	}
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("begin execution: %w", err)
	}
	u := newUnit(c, tx)
	u.expanded = plan
	return u, nil
}

func (c *AgentCell) DeferClaim(ctx context.Context, agentID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := deferExecutionClaim(ctx, tx, agentID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func deferExecutionClaim(ctx context.Context, db executiondb.DBTX, agentID uuid.UUID) (bool, error) {
	n, err := executiondb.New().DeferExecutionClaim(ctx, db, executiondb.DeferExecutionClaimParams{
		AgentID: agentID, DelaySeconds: int64(executionpolicy.ClaimFailureDelay / time.Second),
	})
	return n > 0, err
}

type executionPool struct {
	*storeutil.Pool
	raw *pgxpool.Pool
}

func (p executionPool) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	return p.raw.SendBatch(ctx, batch)
}
