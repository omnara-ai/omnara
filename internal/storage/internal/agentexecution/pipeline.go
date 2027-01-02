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

func queueRows[T any](p *pipeline, results batchRows[T], read func(int, T) error) {
	queueRowsOr(p, results, nil, read)
}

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

func queueRow[T any](p *pipeline, results batchRows[T]) *T {
	row := new(T)
	queueRows(p, results, func(_ int, value T) error {
		*row = value
		return nil
	})
	return row
}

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

func (p *pipeline) queueFacts(ctx context.Context, route AgentRoute, head ExecutionHead, known ...executiondb.LoadExecutionContextsRow) *executionFacts {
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
	contextHead := head
	for _, row := range known {
		if row.ID == contextHead.NormalContextID {
			contextHead.NormalContextID = uuid.Nil
		}
		if row.ID == contextHead.CompactionContextID {
			contextHead.CompactionContextID = uuid.Nil
		}
		if row.OutputID != nil {
			if *row.OutputID == contextHead.PendingToolOutputID {
				contextHead.PendingToolOutputID = uuid.Nil
			}
			if *row.OutputID == contextHead.PendingOutputLimitID {
				contextHead.PendingOutputLimitID = uuid.Nil
			}
		}
	}
	facts.contexts = append(facts.contexts, known...)
	if contextHead.NormalContextID != uuid.Nil ||
		contextHead.CompactionContextID != uuid.Nil ||
		contextHead.PendingToolOutputID != uuid.Nil ||
		contextHead.PendingOutputLimitID != uuid.Nil {
		queueLists(p, q.LoadExecutionContexts(ctx, p, []executiondb.LoadExecutionContextsParams{{AgentID: route.AgentID,
			NormalContextID:     storeutil.IDFromNil(contextHead.NormalContextID),
			CompactionContextID: storeutil.IDFromNil(contextHead.CompactionContextID),
			ToolOutputID:        storeutil.IDFromNil(contextHead.PendingToolOutputID),
			LimitOutputID:       storeutil.IDFromNil(contextHead.PendingOutputLimitID)}}),
			func(_ int, rows []executiondb.LoadExecutionContextsRow) error {
				facts.contexts = append(facts.contexts, rows...)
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
