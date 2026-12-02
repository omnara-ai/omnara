package tools

import (
	"errors"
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

	release := errors.New("release failed")
	report.releaseFailed(nil)
	require.NoError(t, report.ReleaseErr())
	report.releaseFailed(release)
	require.ErrorIs(t, report.ReleaseErr(), release)

	var none *ProgramPhaseReport
	require.False(t, none.Lost())
	require.NoError(t, none.ReleaseErr())
}
