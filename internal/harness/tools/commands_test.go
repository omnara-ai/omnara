package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestRunCommandRequestRejectsInvalidOptionalScalars(t *testing.T) {
	t.Parallel()

	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"command":"pwd","cwd":null}`),
		json.RawMessage(`{"command":"pwd","machine_id":null}`),
		json.RawMessage(`{"command":"pwd","wait_ms":null}`),
		json.RawMessage(`{"command":"pwd","io_mode":null}`),
		json.RawMessage(`{"command":"pwd","tty":true}`),
	} {
		_, err := resolveRunCommandRequest(raw)
		require.Error(t, err, "expected null scalar rejection for %s", raw)
	}
}

func TestToolRequestsRejectTrailingJSON(t *testing.T) {
	t.Parallel()

	_, err := resolveRunCommandRequest(json.RawMessage(`{"command":"pwd"} {}`))
	require.Error(t, err, "expected run_command request with trailing JSON to be rejected")
	_, _, err = writeProcessPayload(json.RawMessage(`{"process_id":"prc","data":"x"} {"process_id":"prc","data":"y"}`))
	require.Error(t, err, "expected write_process request with trailing JSON to be rejected")
	_, _, err = resolveStopProcessRequest(
		json.RawMessage(`{"process_id":"prc","mode":"interrupt"} {"process_id":"other","mode":"terminate"}`),
	)
	require.Error(t, err, "expected stop_process request with trailing JSON to be rejected")
}

func TestProcessActionPayloadSupportsWriteData(t *testing.T) {
	t.Parallel()

	processID, payload, err := writeProcessPayload(json.RawMessage(`{"process_id":"prc","data":"x"}`))
	require.NoError(t, err, "write payload")
	require.Equal(t, "prc", processID, "unexpected write process_id")
	require.Equal(t, `{"data":"x"}`, string(payload), "unexpected write payload: %s", payload)
}

func TestAlreadyStoppedProcessResult(t *testing.T) {
	t.Parallel()

	result, err := alreadyStoppedProcessResult("prc_stopped", executionstore.ProcessActionKindTerminate)
	require.NoError(t, err)
	contentParts, err := result.contentParts()
	require.NoError(t, err)
	var parts []struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal(contentParts, &parts))
	require.Len(t, parts, 1, "already-stopped content parts = %s", contentParts)
	require.Equal(t, "structured_data", parts[0].Type, "already-stopped content parts = %s", contentParts)
	var body struct {
		ProcessID       string `json:"process_id"`
		Mode            string `json:"mode"`
		State           string `json:"state"`
		StateReasonCode string `json:"state_reason_code"`
	}
	require.NoError(t, json.Unmarshal(parts[0].Value, &body))
	require.Equal(t, "prc_stopped", body.ProcessID, "already-stopped result = %+v", body)
	require.Equal(t, "terminate", body.Mode, "already-stopped result = %+v", body)
	require.Equal(t, "applied", body.State, "already-stopped result = %+v", body)
	require.Equal(t, "already_stopped", body.StateReasonCode, "already-stopped result = %+v", body)
}

func TestProcessActionPayloadRequiresData(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		`{"process_id":"prc"}`,
		`{"process_id":"prc","data":""}`,
		`{"process_id":"prc","close_stdin":true}`,
	} {
		_, _, err := writeProcessPayload(json.RawMessage(raw))
		require.Error(t, err, "expected write_process request %s to be rejected", raw)
	}
}

func TestProcessActionPayloadCapsWriteBytes(t *testing.T) {
	t.Parallel()

	oversized := strings.Repeat("x", processaction.MaxWriteBytes+1)
	body, err := json.Marshal(map[string]any{"process_id": "prc", "data": oversized})
	require.NoError(t, err, "marshal request")
	_, _, err = writeProcessPayload(body)
	require.Error(t, err, "expected oversized write_process data to be rejected")
}

func TestRunCommandRequestTrimsCwdBeforeCanonicalization(t *testing.T) {
	t.Parallel()

	input, err := resolveRunCommandRequest(json.RawMessage(`{"command":"pwd","cwd":" /tmp "}`))
	require.NoError(t, err, "resolve run_command request")
	require.Equal(t, "/tmp", input.Cwd, "expected trimmed cwd")
}

func TestListProcessesRequestRejectsObservationFields(t *testing.T) {
	t.Parallel()

	_, err := resolveProcessObservationRequest(json.RawMessage(`{"offset_byte":0}`), processObservationList)
	require.Error(t, err, "expected list_processes to reject read observation fields")
	_, err = resolveProcessObservationRequest(json.RawMessage(`null`), processObservationList)
	require.Error(t, err, "expected list_processes to reject null")
	_, err = resolveProcessObservationRequest(json.RawMessage(`{}`), processObservationList)
	require.NoError(t, err, "empty list_processes request should be accepted")
}

func TestProcessObservationActionPayload(t *testing.T) {
	t.Parallel()

	offset := int64(0)
	shellWait := processaction.OutputWait{WaitForExit: true, HeadBytes: processaction.AgentHeadBytes}
	tests := []struct {
		name    string
		request processObservationRequest
		wait    processaction.OutputWait
		want    string
	}{
		{
			name:    "read preserves explicit zero offset without wait",
			request: processObservationRequest{OffsetByte: &offset},
			want:    `{"cursor":0,"max_bytes":16384}`,
		},
		{
			name:    "wait waits for exit and keeps head and tail",
			request: processObservationRequest{WaitMS: 2000},
			wait:    shellWait,
			want:    `{"max_bytes":16384,"wait_ms":2000,"wait_for_exit":true,"head_bytes":2048}`,
		},
		{name: "all optional fields absent", request: processObservationRequest{}, want: `{"max_bytes":16384}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := processObservationActionPayload(test.request, test.wait)
			require.NoError(t, err)
			require.Equal(t, test.want, string(got), "process observation payload = %s", got)
		})
	}
}

func TestProcessObserveRequestCapsObservationFields(t *testing.T) {
	t.Parallel()

	_, err := resolveProcessObservationRequest(json.RawMessage(`{"process_id":"prc","limit_bytes":64}`),
		processObservationRead)
	require.Error(t, err, "expected removed limit_bytes field to be rejected")
	_, err = resolveProcessObservationRequest(json.RawMessage(`{"process_id":"prc","wait_ms":null}`),
		processObservationRead)
	require.Error(t, err, "expected null wait_ms to be rejected")
	if _, err := resolveProcessObservationRequest(json.RawMessage(`{"process_id":"prc","offset_byte":-1}`),
		processObservationRead); err == nil || err.Error() != "offset_byte must be non-negative" {
		t.Fatalf("negative offset_byte error = %v", err)
	}
	_, err = resolveProcessObservationRequest(json.RawMessage(`{"process_id":"prc","cursor":0}`),
		processObservationRead)
	require.Error(t, err, "expected legacy cursor field to be rejected")
	read, err := resolveProcessObservationRequest(json.RawMessage(`{"process_id":"prc","offset_byte":7}`),
		processObservationRead)
	require.NoError(t, err, "resolve read_process range")
	require.NotNil(t, read.OffsetByte, "read_process range = %+v", read)
	require.Equal(t, int64(7), *read.OffsetByte, "read_process range = %+v", read)
	_, _, err = writeProcessPayload(json.RawMessage(`{"process_id":"prc","data":""}`))
	require.Error(t, err, "expected empty write data to be rejected")
}

func TestWatchProcessPayload(t *testing.T) {
	t.Parallel()

	processID, payload, err := watchProcessPayload(json.RawMessage(`{"process_id":"prc","pattern":"listening|ERROR"}`))
	require.NoError(t, err, "watch payload")
	if processID != "prc" || string(payload) != `{"pattern":"listening|ERROR","timeout_seconds":300}` {
		t.Fatalf("unexpected watch payload process_id=%q payload=%s", processID, payload)
	}
	_, payload, err = watchProcessPayload(
		json.RawMessage(`{"process_id":"prc","pattern":"x","timeout_seconds":60,"offset_byte":42}`),
	)
	if err != nil || string(payload) != `{"pattern":"x","timeout_seconds":60,"cursor":42}` {
		t.Fatalf("watch payload with timeout and offset = %s, %v", payload, err)
	}
	_, payload, err = watchProcessPayload(json.RawMessage(`{"process_id":"prc","timeout_seconds":0}`))
	require.NoError(t, err, "cancel watch payload = %s", payload)
	require.Equal(t, `{"timeout_seconds":0}`, string(payload), "cancel watch payload = %s", payload)
	for _, tc := range []struct{ raw, want string }{
		{`{"pattern":"x"}`, "requires process_id"},
		{`{"process_id":"prc"}`, "pattern must be 1 to 500 bytes"},
		{`{"process_id":"prc","pattern":"(listening"}`, "not a valid regular expression"},
		{`{"process_id":"prc","pattern":"listening\u0000"}`, "cannot contain NUL"},
		{`{"process_id":"prc","pattern":"x","timeout_seconds":0}`, "takes no pattern or offset"},
		{`{"process_id":"prc","timeout_seconds":0,"offset_byte":3}`, "takes no pattern or offset"},
		{`{"process_id":"prc","pattern":"x","timeout_seconds":-1}`, "timeout_seconds must be between 0 and 3600"},
		{`{"process_id":"prc","pattern":"x","timeout_seconds":3601}`, "timeout_seconds must be between 0 and 3600"},
		{`{"process_id":"prc","pattern":"x","offset_byte":-1}`, "cursor cannot be negative"},
		{`{"process_id":"prc","pattern":"x","timeout_seconds":null}`, "cannot be null"},
	} {
		_, _, err := watchProcessPayload(json.RawMessage(tc.raw))
		require.Error(t, err, "watch_process %s", tc.raw)
		require.Contains(t, err.Error(), tc.want, "watch_process %s", tc.raw)
	}
}
