package agentexecution

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

// pipeline collects the statements of sqlc batch queries and sends them to the
// database in one round trip. Statements run in queue order, and each one sees
// the effects of the statements queued before it. Pass the pipeline as the
// DBTX of batch queries, register how each result is read with queueRows,
// queueRow, or queueExec, then call send.
type pipeline struct {
	executiondb.DBTX
	queued  pgx.Batch
	results pgx.BatchResults
	readers []func() error
}

type pipelineResults struct{ pipeline *pipeline }

func newPipeline(db executiondb.DBTX) *pipeline { return &pipeline{DBTX: db} }

func (p *pipeline) SendBatch(_ context.Context, queries *pgx.Batch) pgx.BatchResults {
	p.queued.QueuedQueries = append(p.queued.QueuedQueries, queries.QueuedQueries...)
	return pipelineResults{pipeline: p}
}

func (r pipelineResults) Query() (pgx.Rows, error) {
	rows, err := r.pipeline.results.Query()
	if err != nil {
		return nil, err
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	return rows, nil
}
func (r pipelineResults) QueryRow() pgx.Row                { return r.pipeline.results.QueryRow() }
func (r pipelineResults) Exec() (pgconn.CommandTag, error) { return r.pipeline.results.Exec() }
func (r pipelineResults) Close() error                     { return nil }
func (r pipelineResults) Tx() pgx.Tx                       { return nil }

// send sends every queued statement and reads the results in queue order,
// stopping at the first failure.
func (p *pipeline) send(ctx context.Context) error {
	if p.queued.Len() == 0 {
		return nil
	}
	p.results = p.DBTX.SendBatch(ctx, &p.queued)
	var err error
	for _, read := range p.readers {
		if err = read(); err != nil {
			break
		}
	}
	// Close reports the failure that ended the batch again.
	if closeErr := p.results.Close(); err == nil {
		err = closeErr
	}
	return err
}

type batchRows[T any] interface {
	QueryRow(func(int, T, error))
	Close() error
}

type batchLists[T any] interface {
	Query(func(int, []T, error))
	Close() error
}

type batchExecs interface {
	Exec(func(int, error))
	Close() error
}

// queueRows reads the rows of a queued :batchone query, one per parameter set.
func queueRows[T any](p *pipeline, results batchRows[T], read func(int, T) error) {
	queueRowsOr(p, results, nil, read)
}

// queueRowsOr is queueRows that reports a missing row as missing when it is
// not nil.
func queueRowsOr[T any](p *pipeline, results batchRows[T], missing error, read func(int, T) error) {
	p.readers = append(p.readers, func() error {
		var err error
		results.QueryRow(func(i int, row T, rowErr error) {
			if missing != nil && errors.Is(rowErr, pgx.ErrNoRows) {
				rowErr = missing
			}
			if err == nil {
				err = rowErr
			}
			if err == nil {
				err = read(i, row)
			}
		})
		return errors.Join(err, results.Close())
	})
}

// queueRow reads the row of a queued single-parameter :batchone query into
// the returned value once the pipeline is sent.
func queueRow[T any](p *pipeline, results batchRows[T]) *T {
	row := new(T)
	queueRows(p, results, func(_ int, value T) error {
		*row = value
		return nil
	})
	return row
}

// queueLists reads the rows of a queued :batchmany query, one list per
// parameter set.
func queueLists[T any](p *pipeline, results batchLists[T], read func(int, []T) error) {
	p.readers = append(p.readers, func() error {
		var err error
		results.Query(func(i int, rows []T, rowsErr error) {
			if err == nil {
				err = rowsErr
			}
			if err == nil {
				err = read(i, rows)
			}
		})
		return errors.Join(err, results.Close())
	})
}

// queueExec reads the outcome of a queued :batchexec query, describing a
// failure with action.
func queueExec(p *pipeline, results batchExecs, action string) {
	p.readers = append(p.readers, func() error {
		var err error
		results.Exec(func(_ int, execErr error) {
			if err == nil {
				err = execErr
			}
		})
		if err = errors.Join(err, results.Close()); err != nil && action != "" {
			return fmt.Errorf("%s: %w", action, err)
		}
		return err
	})
}

// sendRow sends the pipeline after queueing results, returning its row.
func sendRow[T any](ctx context.Context, p *pipeline, results batchRows[T]) (T, error) {
	row := queueRow(p, results)
	err := p.send(ctx)
	return *row, err
}

type executionFacts struct {
	scope       executiondb.LoadExecutionFactsRow
	contexts    []executiondb.LoadExecutionContextsRow
	configs     []executiondb.LoadExecutionPendingConfigRow
	checkpoints []executiondb.LoadExecutionPendingCheckpointRow
}

func (p *pipeline) queueFacts(ctx context.Context, route AgentRoute, head ExecutionHead) *executionFacts {
	facts := &executionFacts{}
	q := executiondb.New()
	queueRows(p, q.LoadExecutionFacts(ctx, p, []executiondb.LoadExecutionFactsParams{{AgentID: route.AgentID,
		ProjectID:               route.ProjectID,
		TurnID:                  storeutil.IDFromNil(head.CurrentTurnID),
		StopSequence:            head.StopSequence,
		MaxContextInputSequence: head.MaxContextInputSequence,
		ToolOutputID:            storeutil.IDFromNil(head.PendingToolOutputID)}}),
		func(_ int, row executiondb.LoadExecutionFactsRow) error {
			facts.scope = row
			return nil
		})
	if head.NormalContextID != uuid.Nil ||
		head.CompactionContextID != uuid.Nil ||
		head.PendingToolOutputID != uuid.Nil ||
		head.PendingOutputLimitID != uuid.Nil {
		queueLists(p, q.LoadExecutionContexts(ctx, p, []executiondb.LoadExecutionContextsParams{{AgentID: route.AgentID,
			NormalContextID:     storeutil.IDFromNil(head.NormalContextID),
			CompactionContextID: storeutil.IDFromNil(head.CompactionContextID),
			ToolOutputID:        storeutil.IDFromNil(head.PendingToolOutputID),
			LimitOutputID:       storeutil.IDFromNil(head.PendingOutputLimitID)}}),
			func(_ int, rows []executiondb.LoadExecutionContextsRow) error {
				facts.contexts = rows
				return nil
			})
	}
	if head.PendingConfigInputID != uuid.Nil {
		queueLists(p, q.LoadExecutionPendingConfig(ctx, p, []executiondb.LoadExecutionPendingConfigParams{{
			AgentID: route.AgentID, ID: head.PendingConfigInputID}}),
			func(_ int, rows []executiondb.LoadExecutionPendingConfigRow) error {
				facts.configs = rows
				return nil
			})
	}
	if head.PendingCheckpointID != uuid.Nil {
		queueLists(p, q.LoadExecutionPendingCheckpoint(ctx, p, []executiondb.LoadExecutionPendingCheckpointParams{{
			AgentID: route.AgentID, ID: head.PendingCheckpointID}}),
			func(_ int, rows []executiondb.LoadExecutionPendingCheckpointRow) error {
				facts.checkpoints = rows
				return nil
			})
	}
	return facts
}
