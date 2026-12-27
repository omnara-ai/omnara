package machinedaemon

import (
	"context"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTerminateAfterNaturalExitReturnsAlreadyStopped(t *testing.T) {
	terminalReady := make(chan struct{})
	close(terminalReady)
	state := runnerServerState{
		bootstrap: supervisorIdentityBootstrap{ProcessID: "prc_stopped"},
		prepared: &localProcessRunner{
			cmd:                 &exec.Cmd{Process: &os.Process{Pid: 1}},
			terminalResultReady: terminalReady,
		},
	}
	result := state.applyLiveAction(context.Background(), ProcessAction{ActionKind: "terminate"})
	if result.EventType != "process_action_applied" {
		t.Fatalf("terminate result = %+v", result)
	}
	require.Equal(t, "already_stopped", result.StateReasonCode, "terminate reason")
	require.Len(t, result.Result, 0, "daemon supplied canonical server result")
}
