package processresult

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/stretchr/testify/require"
)

func TestCanonicalProcessReadResultValidatesSkippedOutput(t *testing.T) {
	t.Parallel()

	process := Process{ID: uuid.New(), State: "running", DefaultOutputCursor: 4}
	publicProcessID := publicID(publicid.KindProcess, process.ID)
	tests := []struct {
		name        string
		payload     json.RawMessage
		observation string
		wantError   bool
		wantAdvance int64
	}{
		{
			name:    "implicit skip without truncation",
			payload: json.RawMessage(`{}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"cd","cursor":6,"next_cursor":8,"truncated":false}`,
			wantError: true,
		},
		{
			name:    "explicit skip without truncation",
			payload: json.RawMessage(`{"cursor":4}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"cd","cursor":6,"next_cursor":8,"truncated":false}`,
			wantError: true,
		},
		{
			name:    "bounded implicit read at requested cursor",
			payload: json.RawMessage(`{"max_bytes":2}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"ab","cursor":4,"next_cursor":6,"truncated":true}`,
			wantAdvance: 6,
		},
		{
			name:    "NUL symbols count as one raw byte",
			payload: json.RawMessage(`{"cursor":4,"max_bytes":3}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"a\u2400b","cursor":4,"next_cursor":7,"truncated":true}`,
		},
		{
			name:    "invalid UTF-8 symbols count as one raw byte",
			payload: json.RawMessage(`{"cursor":4,"max_bytes":3}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"\ufffd\ufffd\u2400","cursor":4,"next_cursor":7,"truncated":true}`,
		},
		{
			name:    "NUL symbols cannot hide output beyond the span",
			payload: json.RawMessage(`{"cursor":4,"max_bytes":3}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"a\u2400b\u2400","cursor":4,"next_cursor":7,"truncated":true}`,
			wantError: true,
		},
		{
			name:    "NUL output",
			payload: json.RawMessage(`{"cursor":4,"max_bytes":3}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"a\u0000b","cursor":4,"next_cursor":7,"truncated":true}`,
			wantError: true,
		},
		{
			name:    "output beyond the span",
			payload: json.RawMessage(`{"cursor":4,"max_bytes":3}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"abcd","cursor":4,"next_cursor":7,"truncated":true}`,
			wantError: true,
		},
		{
			name:    "explicit read after retained prefix was dropped",
			payload: json.RawMessage(`{"cursor":4}`),
			observation: `{"process_id":"` + publicProcessID +
				`","output":"cd","cursor":6,"next_cursor":8,"truncated":true}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, advance, err := Read(process, Action{Payload: test.payload}, json.RawMessage(test.observation))
			require.Equal(t, test.wantError, err != nil, "canonical read error = %v", err)
			if test.wantAdvance == 0 {
				if advance != nil {
					t.Fatalf("cursor advance = %d, want none", *advance)
				}
			} else if advance == nil || *advance != test.wantAdvance {
				t.Fatalf("cursor advance = %v, want %d", advance, test.wantAdvance)
			}
		})
	}
}

func TestObservationNextCursorMeasuresReplacementSymbolsAsRawBytes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		output    string
		wantError bool
	}{
		{output: `\u2400\u2400\u2400`},
		{output: `\ufffda\ufffd`},
		{output: `\u2400\u2400\u2400\u2400`, wantError: true},
		{output: `\ufffd\ufffd\ufffd\ufffd`, wantError: true},
		{output: `abcd`, wantError: true},
	} {
		next, ok, err := ObservationNextCursor(json.RawMessage(
			`{"output":"` + test.output + `","cursor":0,"next_cursor":3}`,
		))
		if test.wantError {
			require.Error(t, err, "output %s: want span error", test.output)
			continue
		}
		if err != nil || !ok || next != 3 {
			t.Fatalf("output %s: next=%d ok=%t err=%v", test.output, next, ok, err)
		}
	}
}

func TestProcessResultsExposeOutputRangeAsByteOffsets(t *testing.T) {
	t.Parallel()

	process := Process{ID: uuid.New(), State: "running"}
	publicProcessID := publicID(publicid.KindProcess, process.ID)
	observation := json.RawMessage(`{"process_id":"` + publicProcessID +
		`","output":"ab","cursor":0,"next_cursor":2,"truncated":false}`)

	read, _, err := Read(process, Action{Payload: json.RawMessage(`{}`)}, observation)
	require.NoError(t, err, "read result")
	assertPublicOutputRange(t, read, 0, 2)
	reread, _, err := Read(process, Action{Payload: json.RawMessage(`{}`)}, read)
	require.NoError(t, err, "reread published result")
	assertPublicOutputRange(t, reread, 0, 2)
	for _, raw := range []json.RawMessage{observation, read} {
		matches, err := ReadMatches(raw, read)
		require.NoError(t, err, "read matches %s", raw)
		require.True(t, matches, "read matches %s", raw)
	}
	mismatched, err := ReadMatches(
		json.RawMessage(`{"process_id":"`+publicProcessID+
			`","output":"ab","cursor":0,"next_cursor":3,"truncated":false}`),
		read,
	)
	require.NoError(t, err, "mismatched read matches")
	require.False(t, mismatched, "mismatched read matches")

	started, err := Started(process, observation)
	require.NoError(t, err, "started result")
	assertPublicOutputRange(t, started, 0, 2)
}

func assertPublicOutputRange(t *testing.T, raw json.RawMessage, offset, next float64) {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body), "decode result")
	if got, ok := body["offset_byte"]; ok != (offset != 0) || ok && got != offset ||
		body["next_offset_byte"] != next {
		t.Fatalf("result output range = %s", raw)
	}
	_, ok := body["cursor"]
	require.False(t, ok, "result exposes daemon cursor: %s", raw)
	_, ok = body["next_cursor"]
	require.False(t, ok, "result exposes daemon next_cursor: %s", raw)
}

func TestReadValidatesHeadAndTail(t *testing.T) {
	t.Parallel()

	process := Process{ID: uuid.New(), State: "running"}
	id := publicID(publicid.KindProcess, process.ID)
	payload := json.RawMessage(`{"max_bytes":10,"wait_for_exit":true,"head_bytes":4}`)
	tests := []struct {
		name        string
		observation string
		want        string
	}{
		{
			name: "head and tail",
			observation: `{"process_id":"` + id + `","output":"star","cursor":0,"next_cursor":16,` +
				`"truncated":false,"output_tail":"le-end","omitted_cursor":4,"tail_cursor":10}`,
			want: `{"next_offset_byte":16,"omitted_offset_byte":4,"output":"star","output_tail":"le-end",` +
				`"process_id":"` + id + `","state":"running","tail_offset_byte":10}`,
		},
		{
			name: "more than max_bytes",
			observation: `{"process_id":"` + id + `","output":"start","cursor":0,"next_cursor":16,` +
				`"truncated":false,"output_tail":"le-end","omitted_cursor":5,"tail_cursor":10}`,
		},
		{
			name: "tail beyond its range",
			observation: `{"process_id":"` + id + `","output":"star","cursor":0,"next_cursor":12,` +
				`"truncated":false,"output_tail":"le-end","omitted_cursor":4,"tail_cursor":10}`,
		},
		{
			name: "tail without omitted cursor",
			observation: `{"process_id":"` + id + `","output":"star","cursor":0,"next_cursor":16,` +
				`"truncated":false,"output_tail":"le-end","tail_cursor":10}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, _, err := Read(process, Action{Payload: payload}, json.RawMessage(test.observation))
			if test.want == "" {
				require.Error(t, err, "Read accepted %s", test.observation)
				return
			}
			require.NoError(t, err, "Read = %s", got)
			require.Equal(t, test.want, string(got), "Read = %s", got)
			again, _, err := Read(process, Action{Payload: payload}, got)
			require.NoError(t, err, "Read of its own result = %s", again)
			require.Equal(t, test.want, string(again), "Read of its own result = %s", again)
			if matches, err := ReadMatches(json.RawMessage(test.observation), got); err != nil || !matches {
				t.Fatalf("ReadMatches = %t, %v", matches, err)
			}
		})
	}
}

func TestProcessResultsLeaveOutEmptyFields(t *testing.T) {
	t.Parallel()

	exitCode := 2
	process := Process{ID: uuid.New(), State: "exited", ExitCode: &exitCode}
	id := publicID(publicid.KindProcess, process.ID)
	outcome, terminal, err := TerminalOutput(process, json.RawMessage(
		`{"state":"exited","exit_code":2,"output":"oops\n","cursor":0,"next_cursor":5,`+
			`"truncated":false,"done":true,"error":"exit code 2"}`,
	))
	require.NoError(t, err)
	want := `{"exit_code":2,"next_offset_byte":5,"output":"oops\n","process_id":"` + id + `","state":"exited"}`
	require.Equal(t, "failed", outcome, "TerminalOutput %s", terminal)
	require.Equal(t, want, string(terminal), "TerminalOutput %s", terminal)

	process.State = "running"
	started, err := Started(process, json.RawMessage(
		`{"output":"","cursor":0,"next_cursor":0,"truncated":false,"done":false,`+
			`"process_id":"`+id+`","state":"running","exit_code":null,"error":""}`,
	))
	require.NoError(t, err)
	require.Equal(t, `{"next_offset_byte":0,"output":"","process_id":"`+id+`","state":"running"}`, string(started),
		"Started = %s", started)
}

func TestStartedNotesExitMessageOnlyWithoutStdin(t *testing.T) {
	t.Parallel()

	noStdin := processcmd.ForShell("make test", processcmd.ShellDefault, processcmd.IOModePipe)
	noStdin.Shell.NoStdin = true
	tests := []struct {
		name string
		spec processcmd.ExecutionSpec
		note bool
	}{
		{name: "pipe without stdin", spec: noStdin, note: true},
		{name: "pty", spec: processcmd.ForShell("python3", processcmd.ShellDefault, processcmd.IOModePTY)},
		{name: "pipe with stdin", spec: processcmd.ForShell("cat", processcmd.ShellDefault, processcmd.IOModePipe)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			process := Process{ID: uuid.New(), State: "running", ExecutionSpec: test.spec}
			started, err := Started(process, json.RawMessage(
				`{"output":">>> ","cursor":0,"next_cursor":4,"truncated":false,"done":false}`,
			))
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, json.Unmarshal(started, &body))
			if note, ok := body["note"]; ok != test.note || ok && note != StillRunningNote {
				t.Fatalf("Started = %s, want note %t", started, test.note)
			}
		})
	}
}
