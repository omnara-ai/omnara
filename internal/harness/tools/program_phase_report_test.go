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
	require.False(t, report.Lost())

	lost := &ProgramPhaseReport{}
	lost.failed(errors.Join(context.Canceled, fmt.Errorf("persist: %w", storeerr.ErrProgramToolCallClaimLost)))
	require.NoError(t, lost.Failure())
	require.True(t, lost.Lost())
}

func TestProgramPhaseReportNotesFailuresWrappedWithCancellation(t *testing.T) {
	// A commit whose outcome is unknown wraps the join of the two, as Unit.Commit does.
	report := &ProgramPhaseReport{}
	report.failed(fmt.Errorf("commit complete: %w", errors.Join(storeerr.ErrCommitOutcomeUnknown, context.Canceled)))
	require.ErrorIs(t, report.Failure(), storeerr.ErrCommitOutcomeUnknown)
	require.False(t, report.Lost())

	canceled := &ProgramPhaseReport{}
	canceled.failed(fmt.Errorf("persist: %w", errors.Join(context.Canceled, fmt.Errorf("retry: %w", context.Canceled))))
	require.NoError(t, canceled.Failure())
}

func TestOnlyRuntimeLockInactive(t *testing.T) {
	require.True(t, onlyRuntimeLockInactive(storeerr.ErrRuntimeLockInactive))
	require.True(t, onlyRuntimeLockInactive(fmt.Errorf("%w: %w", storeerr.ErrRuntimeLockInactive,
		storeerr.ErrProgramToolCallClaimLost)))
	require.False(t, onlyRuntimeLockInactive(nil))
	require.False(t, onlyRuntimeLockInactive(errors.Join(errors.New("persist result: timeout"),
		storeerr.ErrRuntimeLockInactive)), "a fenced fallback doesn't hide the failed save before it")
}
