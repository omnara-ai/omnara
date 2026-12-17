package machinedaemon

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/machinedaemon/statedb"
	"github.com/stretchr/testify/require"
)

func TestRunnerProtocolPreservesStorageErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		code runnerErrorCode
		want error
	}{
		{runnerErrorActionBlocked, statedb.ErrActionBlocked},
		{runnerErrorStorageExhaustion, errRunnerStorageExhaustion},
		{runnerErrorStorageExhaustionReady, errStorageExhaustionTerminalReady},
	} {
		err := runnerResponseError(runnerResponse{Error: "storage failure", ErrorCode: test.code})
		require.ErrorIs(t, err, test.want, "runner error = %v, want %v", err, test.want)
	}
}

type unexpectedRunnerRequestError string

func (e unexpectedRunnerRequestError) Error() string {
	return "unexpected runner request: " + string(e)
}
