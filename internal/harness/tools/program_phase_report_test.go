package tools

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestProgramPhaseReportMarksOnlyACommittedFailureUnknown(t *testing.T) {
	failed := &ProgramPhaseReport{}
	failed.record("failed")
	failed.markOutcomeUnknown()
	result, ok := failed.Result()
	require.True(t, ok)
	require.Equal(t, ProgramPhaseOutcomeUnknown, result)

	requeued := &ProgramPhaseReport{}
	requeued.record(ProgramPhaseRequeued)
	requeued.markOutcomeUnknown()
	result, _ = requeued.Result()
	require.Equal(t, ProgramPhaseRequeued, result, "an interrupted call handed back has no outcome yet")

	nothing := &ProgramPhaseReport{}
	nothing.markOutcomeUnknown()
	_, ok = nothing.Result()
	require.False(t, ok, "a save that found another actor's result commits nothing")
}

func TestProgramPhaseReportNotesLostAuthority(t *testing.T) {
	report := &ProgramPhaseReport{}
	require.NoError(t, report.authorityError(nil))
	require.False(t, report.Lost())
	err := report.authorityError(storeerr.ErrProgramToolCallClaimLost)
	require.ErrorIs(t, err, storeerr.ErrRuntimeLockInactive)
	require.True(t, report.Lost())

	var none *ProgramPhaseReport
	require.False(t, none.Lost())
	require.NoError(t, none.Failure())
}

func TestProgramPhaseReportNotesFailuresJoinedWithCancellation(t *testing.T) {
	report := &ProgramPhaseReport{}
	report.failed(nil)
	report.failed(context.Canceled)
	require.NoError(t, report.Failure())
	require.False(t, report.Lost())

	requeue := errors.New("requeue failed")
	report.failed(errors.Join(context.Canceled, requeue))
	require.ErrorIs(t, report.Failure(), requeue, "the cleanup failure survives the cancellation it is joined with")
	require.NotErrorIs(t, report.Failure(), context.Canceled)
	require.False(t, report.Lost())

	lost := &ProgramPhaseReport{}
	lost.failed(errors.Join(context.Canceled, fmt.Errorf("persist: %w", storeerr.ErrProgramToolCallClaimLost)))
	require.NoError(t, lost.Failure())
	require.True(t, lost.Lost())
}
