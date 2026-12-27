package daemonprotocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/stretchr/testify/require"
)

var protocolTestDaemonInstanceID = uuid.MustParse("00000000-0000-4000-8000-000000000001")

func TestFileTransferOffer(t *testing.T) {
	spec := processcmd.ForFileTransfer(processcmd.FileTransfer{
		Direction: processcmd.FileTransferUpload, LocalPath: "a file;$(false).md",
		Target: processcmd.FileTarget{Artifact: &processcmd.ArtifactTarget{}},
	})
	offer := ProcessOffer{ExecutionSpec: spec, ProcessID: "prc_transfer"}
	body, err := json.Marshal(Message{Type: MessageProcessOffer, ProcessOffer: &offer})
	require.NoError(t, err)
	var message Message
	require.NoError(t, json.Unmarshal(body, &message))
	require.Empty(t, cmp.Diff(&offer, message.ProcessOffer))
	for _, invalid := range []string{`"upload"`, `[]`} {
		body := []byte(`{"execution_spec":{"kind":"file_transfer","file_transfer":` + invalid + `}}`)
		var offer ProcessOffer
		require.Error(t, json.Unmarshal(body, &offer), "accepted invalid transfer: %s", body)
	}
	for _, shell := range []string{
		`{"execution_spec":{"kind":"shell","shell":{"command":"echo shell","shell_selector":"sh","io_mode":"pipe"}},"future_field":true}`,
		`{"execution_spec":{"kind":"shell","shell":{"command":"echo shell","shell_selector":"sh","io_mode":"pipe"}}}`,
	} {
		var offer ProcessOffer
		require.NoError(t, json.Unmarshal([]byte(shell), &offer))
		require.Nil(t, offer.ExecutionSpec.FileTransfer, "unexpected shell offer: %+v", offer)
		require.Equal(t, "echo shell", offer.ExecutionSpec.Shell.Command, "unexpected shell offer: %+v", offer)
	}
}

func TestProcessTerminalSourceTimeContract(t *testing.T) {
	startedAt := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	endedAt := startedAt.Add(time.Second)
	tests := []struct {
		name      string
		state     ProcessState
		startedAt time.Time
		endedAt   time.Time
		valid     bool
	}{
		{name: "exited with observed end", state: ProcessStateExited, startedAt: startedAt, endedAt: endedAt, valid: true},
		{name: "exited without observed end", state: ProcessStateExited},
		{name: "failed before start", state: ProcessStateFailed, valid: true},
		{
			name:      "failed after start with observed end",
			state:     ProcessStateFailed,
			startedAt: startedAt,
			endedAt:   endedAt,
			valid:     true,
		},
		{name: "failed after start without observed end", state: ProcessStateFailed, startedAt: startedAt},
		{name: "killed with observed end", state: ProcessStateKilled, startedAt: startedAt, endedAt: endedAt, valid: true},
		{name: "killed without observed end", state: ProcessStateKilled},
		{name: "unknown without observed end", state: ProcessStateUnknown, startedAt: startedAt, valid: true},
		{name: "reversed source times", state: ProcessStateUnknown, startedAt: endedAt, endedAt: startedAt},
		{name: "nonterminal state", state: ProcessStateRunning, startedAt: startedAt, endedAt: endedAt},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.valid, ValidProcessTerminalSourceTimes(test.state, test.startedAt,
				test.endedAt), "source-time validity")
		})
	}
}

func TestSkillOfferRoundTrip(t *testing.T) {
	offer := SkillOffer{
		RequestID:         "req-1",
		SkillID:           "skl_abc",
		RevisionID:        "skr_abc",
		DownloadToken:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		DownloadExpiresAt: time.Now().Add(time.Minute).Unix(),
		Digest:            "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	body, err := json.Marshal(Message{Type: "skill_offer", SkillOffer: &offer})
	require.NoError(t, err, "marshal")
	require.Contains(t, string(body), `"type":"skill_offer"`, "envelope: %s", body)
	require.Contains(t, string(body), `"skill_id":"skl_abc"`, "envelope: %s", body)
	var decoded Message
	require.NoError(t, json.Unmarshal(body, &decoded), "unmarshal")
	require.Equal(t, "", cmp.Diff(&offer, decoded.SkillOffer), "SkillOffer round trip mismatch (-want +got)")
}

func TestSkillReportRoundTrip(t *testing.T) {
	report := SkillReport{RequestID: "req-1", SkillID: "skl_abc", State: "ready"}
	body, err := json.Marshal(Message{Type: "skill_report", SkillReport: &report})
	require.NoError(t, err, "marshal")
	var decoded Message
	require.NoError(t, json.Unmarshal(body, &decoded), "unmarshal")
	require.Equal(t, "", cmp.Diff(&report, decoded.SkillReport), "SkillReport round trip mismatch (-want +got)")
}

func TestMessageMarshalUsesTypedEnvelope(t *testing.T) {
	body, err := json.Marshal(Message{
		Type:             "heartbeat",
		DaemonInstanceID: protocolTestDaemonInstanceID,
		ObservedPlatform: json.RawMessage(`{"os":"darwin"}`),
	})
	require.NoError(t, err, "marshal heartbeat")
	got := string(body)
	require.Contains(t, got, `"type":"heartbeat"`, "heartbeat envelope")
	require.Contains(t, got, `"payload"`, "heartbeat envelope")
	require.NotContains(t, got, `"daemon_instance_id"`+`:""`,
		"heartbeat envelope retained zero top-level fields: %s", got)

	var decoded Message
	require.NoError(t, json.Unmarshal(body, &decoded), "unmarshal heartbeat envelope")
	require.Equal(t, MessageType("heartbeat"), decoded.Type, "decoded heartbeat = %+v", decoded)
	require.Equal(t, protocolTestDaemonInstanceID, decoded.DaemonInstanceID, "decoded heartbeat = %+v", decoded)
	require.Equal(t, `{"os":"darwin"}`, string(decoded.ObservedPlatform), "decoded heartbeat = %+v", decoded)
}

func TestMessageMarshalPointerUsesTypedEnvelope(t *testing.T) {
	body, err := json.Marshal(
		&Message{Type: "runtime_ended", ErrorCode: ErrorCodeInvalidRuntime, Error: "runtime ended"},
	)
	require.NoError(t, err, "marshal runtime ended")
	require.Contains(t, string(body), `"payload"`, "runtime ended envelope = %s", body)
	require.Contains(t, string(body), `"error_code":"invalid_runtime"`, "runtime ended envelope = %s", body)
}

func TestMessageUnmarshalRejectsLegacyFlatShape(t *testing.T) {
	var decoded Message
	err := json.Unmarshal(
		[]byte(`{"type":"heartbeat","daemon_instance_id":"`+protocolTestDaemonInstanceID.String()+`"}`),
		&decoded,
	)
	require.Error(t, err, "legacy flat daemon message decoded successfully")
}

func TestMessageUnmarshalIgnoresUnknownPayloadFields(t *testing.T) {
	var decoded Message
	err := json.Unmarshal(
		[]byte(`{"type":"process_accept","payload":{"process_id":"prc_1","event":{"type":"process_started"}}}`),
		&decoded,
	)
	require.NoError(t, err, "decode additive unknown payload field")
	require.Equal(t, MessageType("process_accept"), decoded.Type, "decoded process_accept = %+v", decoded)
	require.Equal(t, "prc_1", decoded.ProcessID, "decoded process_accept = %+v", decoded)
}

func TestMessageUnmarshalAcceptsUnknownType(t *testing.T) {
	var decoded Message
	err := json.Unmarshal([]byte(`{"type":"new_message_type","payload":{"ok":true}}`), &decoded)
	require.NoError(t, err, "decode unknown message type")
	require.Equal(t, MessageType("new_message_type"), decoded.Type, "decoded unknown message = %+v", decoded)
}

func TestMessageUnmarshalRejectsNullPayload(t *testing.T) {
	var decoded Message
	err := json.Unmarshal([]byte(`{"type":"heartbeat","payload":null}`), &decoded)
	require.Error(t, err, "message with null payload decoded successfully")
}

func TestMessageUnmarshalRejectsInvalidUnknownTypePayload(t *testing.T) {
	for _, body := range []string{
		`{"type":"new_message_type"}`,
		`{"type":"new_message_type","payload":null}`,
		`{"type":"new_message_type","payload":[]}`,
	} {
		var decoded Message
		require.Error(t, json.Unmarshal([]byte(body), &decoded),
			"unknown message with invalid payload decoded successfully: %s", body)
	}
}

func TestMessageUnmarshalDecodesOfferPayload(t *testing.T) {
	var decoded Message
	err := json.Unmarshal(
		[]byte(`{"type":"action_offer","payload":{`+
			`"process_id":"prc_1","process_action_id":"act_1",`+
			`"action_kind":"read","seq":7,"payload":{"cursor":0}}}`),
		&decoded,
	)
	require.NoError(t, err, "unmarshal action offer")
	if decoded.ProcessID != "prc_1" || decoded.ProcessActionID != "act_1" || decoded.ActionOffer == nil ||
		decoded.ActionOffer.Seq != 7 {
		t.Fatalf("decoded action offer = %+v", decoded)
	}
}

func TestMessageEnvelopeRoundTripsEveryMessageType(t *testing.T) {
	shell := processcmd.ForShell("echo ok", "sh", "pty")
	exitCode := 7
	observedAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	startedAt := observedAt.Add(-time.Second)
	endedAt := observedAt.Add(time.Second)
	tests := []Message{
		{
			Type:             "heartbeat",
			DaemonInstanceID: protocolTestDaemonInstanceID,
			ObservedPlatform: json.RawMessage(`{"arch":"arm64"}`),
		},
		{Type: "heartbeat_ack", NextHeartbeatAfterMS: 10000},
		{
			Type:      "process_offer",
			ProcessID: "prc_1",
			ProcessOffer: &ProcessOffer{
				ExecutionSpec:  shell,
				ProcessID:      "prc_1",
				Cwd:            "/work",
				WaitMs:         100,
				TimeoutSeconds: 30,
			},
		},
		{Type: "process_accept", ProcessID: "prc_1"},
		{Type: "process_accept_ack", ProcessID: "prc_1"},
		{Type: "process_terminate", ProcessID: "prc_1"},
		{
			Type:            "action_offer",
			ProcessID:       "prc_1",
			ProcessActionID: "act_1",
			ActionOffer: &ActionOffer{
				ProcessID:       "prc_1",
				ProcessActionID: "act_1",
				ActionKind:      "read",
				Seq:             9,
				Payload:         json.RawMessage(`{"cursor":1}`),
			},
		},
		{Type: "action_accept", ProcessID: "prc_1", ProcessActionID: "act_1"},
		{
			Type:            "action_accept_ack",
			ProcessID:       "prc_1",
			ProcessActionID: "act_1",
			ActionGrant: &ActionGrant{
				ProcessID:           "prc_1",
				ProcessActionID:     "act_1",
				ProcessState:        "running",
				DefaultOutputCursor: 4,
			},
		},
		{
			Type:     "report",
			ReportID: "rpt_action",
			Event: &ReportedEvent{
				Type:               "process_action_failed",
				ProcessID:          "prc_1",
				ProcessActionID:    "act_1",
				StateReasonCode:    "write_failed",
				StateReasonMessage: "closed",
				Result:             json.RawMessage(`{"ok":false}`),
			},
		},
		{
			Type:      "report_ack",
			ReportID:  "rpt_action",
			AckStatus: AckStatusPermanentReject,
			ErrorCode: ErrorCodeValidationFailed,
			Error:     "bad report",
		},
		{Type: "report_ack", ReportID: "rpt_action", AckStatus: AckStatusCleanupOnly},
		{
			Type:            "error",
			ErrorCode:       ErrorCodeStorageUnavailable,
			Error:           "database unavailable",
			ProcessID:       "prc_1",
			ProcessActionID: "act_1",
		},
		{Type: "runtime_ended", ErrorCode: ErrorCodeInvalidRuntime, Error: "runtime ended"},
		{
			Type:     "report",
			ReportID: "rpt_process",
			Event: &ReportedEvent{
				Type:               "process_finished",
				ProcessID:          "prc_1",
				State:              "failed",
				ExitCode:           &exitCode,
				ExitSignal:         "SIGTERM",
				StateReasonCode:    "nonzero_exit",
				StateReasonMessage: "exit 7",
				StartedAt:          startedAt,
				EndedAt:            endedAt,
			},
		},
	}
	for _, tt := range tests {
		t.Run(string(tt.Type), func(t *testing.T) {
			body, err := json.Marshal(tt)
			require.NoError(t, err, "marshal")
			var got Message
			require.NoError(t, json.Unmarshal(body, &got), "unmarshal %s %s", tt.Type, body)
			require.True(t, reflect.DeepEqual(got, tt), "round trip mismatch\nwant: %#v\n got: %#v\njson: %s", tt, got, body)
		})
	}
}

func TestFileTransferResultErrorValidation(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name      string
		result    FileTransferResult
		wantValid bool
	}{
		{name: "api error", result: FileTransferResult{Error: &FileTransferError{
			Code: "not_found", Message: "missing",
		}}, wantValid: true},
		{name: "conflict", result: FileTransferResult{Error: &FileTransferError{
			Code: "file_content_conflict", Message: "file changed", CurrentDigest: digest,
		}}, wantValid: true},
		{name: "missing code", result: FileTransferResult{Error: &FileTransferError{Message: "missing"}}},
		{name: "missing message", result: FileTransferResult{Error: &FileTransferError{Code: "not_found"}}},
		{name: "invalid current digest", result: FileTransferResult{Error: &FileTransferError{
			Code: "file_content_conflict", Message: "file changed", CurrentDigest: "invalid",
		}}},
		{name: "success digest with error", result: FileTransferResult{Digest: digest, Error: &FileTransferError{
			Code: "not_found", Message: "missing",
		}}},
		{name: "success path with error", result: FileTransferResult{Path: "/memory/team/note.md", Error: &FileTransferError{
			Code: "not_found", Message: "missing",
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, direction := range []processcmd.FileTransferDirection{
				processcmd.FileTransferUpload, processcmd.FileTransferDownload,
			} {
				err := tc.result.Validate(direction)
				require.Equal(t, tc.wantValid, err == nil, "Validate(%s) = %v", direction, err)
			}
		})
	}
}
