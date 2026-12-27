package machinedaemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localipc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeToolCallDaemon struct {
	t         *testing.T
	processID string

	mu       sync.Mutex
	requests []fakeToolCallRequest
	respond  func(n int, request fakeToolCallRequest) (int, http.Header, string)
}

type fakeToolCallRequest struct {
	Body daemonprotocol.ProgramToolCallRequest
}

func startFakeToolCallDaemon(
	t *testing.T,
	respond func(n int, request fakeToolCallRequest) (int, http.Header, string),
) *fakeToolCallDaemon {
	t.Helper()
	daemon := &fakeToolCallDaemon{t: t, processID: mustProcessID(t), respond: respond}
	endpoint := filepath.Join(t.TempDir(), "tool-calls.sock")
	listener, err := localipc.Listen(t.Context(), endpoint)
	require.NoError(t, err)
	server := &http.Server{Handler: http.HandlerFunc(daemon.serve), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = localipc.Cleanup(endpoint)
	})
	t.Setenv(programToolProcessIDEnv, daemon.processID)
	t.Setenv(programToolEndpointEnv, endpoint)
	return daemon
}

func (d *fakeToolCallDaemon) serve(w http.ResponseWriter, r *http.Request) {
	var request fakeToolCallRequest
	assert.Equal(d.t, http.MethodPost, r.Method)
	assert.Equal(d.t, "/tool-calls/"+d.processID, r.URL.Path)
	assert.NoError(d.t, json.NewDecoder(r.Body).Decode(&request.Body))
	d.mu.Lock()
	n := len(d.requests)
	d.requests = append(d.requests, request)
	d.mu.Unlock()
	status, header, body := d.respond(n, request)
	for name, values := range header {
		w.Header()[name] = values
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// RoundTrip serves a request in memory, so a test can run the retry loop with
// synctest's virtual clock.
func (d *fakeToolCallDaemon) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	d.serve(recorder, r)
	return recorder.Result(), nil
}

// runToolCallCLIInMemory runs the CLI against respond with virtual time, so retry
// delays take no real time. It returns the CLI result, the requests the daemon got,
// and how much virtual time the call took.
func runToolCallCLIInMemory(
	t *testing.T, options ProgramToolCallOptions,
	respond func(n int, request fakeToolCallRequest) (int, http.Header, string),
) (code int, stdout, stderr string, requests []fakeToolCallRequest, took time.Duration) {
	t.Helper()
	processID := mustProcessID(t)
	t.Setenv(programToolProcessIDEnv, processID)
	t.Setenv(programToolEndpointEnv, "in-memory")
	if options.Timeout == 0 {
		options.Timeout = 10 * time.Minute
	}
	synctest.Test(t, func(t *testing.T) {
		daemon := &fakeToolCallDaemon{t: t, processID: processID, respond: respond}
		var out, errOut bytes.Buffer
		started := time.Now()
		code = runProgramToolCall(t.Context(), options, strings.NewReader(""), &out, &errOut,
			func(string) http.RoundTripper { return daemon })
		took = time.Since(started)
		stdout, stderr, requests = out.String(), errOut.String(), daemon.recorded()
	})
	return code, stdout, stderr, requests, took
}

func (d *fakeToolCallDaemon) recorded() []fakeToolCallRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]fakeToolCallRequest(nil), d.requests...)
}

func runToolCallCLI(t *testing.T, options ProgramToolCallOptions, stdin string) (int, string, string) {
	t.Helper()
	if options.Timeout == 0 {
		options.Timeout = 10 * time.Minute
	}
	var stdout, stderr bytes.Buffer
	code := RunProgramToolCall(t.Context(), options, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func reply(status int, body string) func(int, fakeToolCallRequest) (int, http.Header, string) {
	return func(int, fakeToolCallRequest) (int, http.Header, string) { return status, nil, body }
}

func TestProgramToolCallCLIPrintsStructuredResult(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK,
		`{"state":"completed","outcome":"succeeded","content":[{"type":"text","text":"ignored"},`+
			`{"type":"structured_data","value":{ "files": [ "a", "b" ] }},{"type":"structured_data","value":2}]}`))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "storage_list", Input: `{ "prefix": "docs/" }`,
	}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
	require.Equal(t, `{"files":["a","b"]}`+"\n", stdout)
	require.Empty(t, stderr)
	requests := daemon.recorded()
	require.Len(t, requests, 1)
	require.Equal(t, "storage_list", requests[0].Body.Name)
	require.JSONEq(t, `{"prefix":"docs/"}`, string(requests[0].Body.Input))
	require.NotEmpty(t, requests[0].Body.Key)
}

func TestProgramToolCallCLIWaitsForApprovalThenPrintsTextAsJSONString(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK,
		`{"tool_call_id":"tc_1","state":"awaiting_approval"}`+"\n"+
			`{"tool_call_id":"tc_1","state":"awaiting_approval"}`+"\n"+
			`{"tool_call_id":"tc_1","state":"completed","outcome":"succeeded",`+
			`"content":[{"type":"text","text":"hello"},{"type":"media_ref","artifact_id":"art_1"},`+
			`{"type":"text","text":"world"}]}`+"\n"))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "send_email"}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
	require.Equal(t, `"hello\nworld"`+"\n", stdout)
	require.Equal(t, "omnarad: waiting for approval of send_email in Omnara...\n", stderr,
		"the approval notice is printed once")
	requests := daemon.recorded()
	require.Len(t, requests, 1, "one request waits out the whole call")
	require.JSONEq(t, `{}`, string(requests[0].Body.Input), "input defaults to an empty object")
}

func TestProgramToolCallCLIPrintsTextOutput(t *testing.T) {
	startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded",`+
		`"content":[{"type":"text","text":"hello"},{"type":"text","text":"world\n"}]}`))
	code, stdout, _ := runToolCallCLI(t, ProgramToolCallOptions{Tool: "fetch", Output: ProgramToolCallOutputText}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code)
	require.Equal(t, "hello\nworld\n", stdout)

	startFakeToolCallDaemon(t, reply(http.StatusOK,
		`{"state":"completed","outcome":"succeeded","content":[{"type":"structured_data","value":{"a":1}}]}`))
	code, stdout, _ = runToolCallCLI(t, ProgramToolCallOptions{Tool: "list", Output: ProgramToolCallOutputText}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code)
	require.Equal(t, `{"a":1}`+"\n", stdout, "text output falls back to the result without text")

	startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded","content":[`+
		`{"type":"text","text":"The file changed since you last read it."},`+
		`{"type":"structured_data","value":{"content":"page"}}]}`))
	code, stdout, _ = runToolCallCLI(t,
		ProgramToolCallOptions{Tool: "storage_read", Output: ProgramToolCallOutputText}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code)
	require.Equal(t, `{"content":"page"}`+"\n", stdout)
}

func TestProgramToolCallCLIRejectsUnknownOutput(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded"}`))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "list", Output: "json"}, "")
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.Empty(t, stdout)
	require.Equal(t, "omnarad call: --output must be result, envelope or text\n", stderr)
	require.Empty(t, daemon.recorded())
}

func TestProgramToolCallCLIPrintsContentWithoutText(t *testing.T) {
	startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded",`+
		`"content":[{"type":"media_ref","artifact_id":"art_1"}]}`))
	code, stdout, _ := runToolCallCLI(t, ProgramToolCallOptions{Tool: "render"}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code)
	require.JSONEq(t, `[{"type":"media_ref","artifact_id":"art_1"}]`, stdout)
	require.True(t, strings.HasSuffix(stdout, "\n"))
}

func TestProgramToolCallCLIReportsToolFailure(t *testing.T) {
	for _, outcome := range []string{"failed", "denied", "canceled"} {
		t.Run(outcome, func(t *testing.T) {
			envelope := `{"tool_call_id":"tc_1","state":"completed","outcome":"` + outcome +
				`","content":[{"type":"text","text":"nope"}]}`
			startFakeToolCallDaemon(t, reply(http.StatusOK, envelope))
			code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_read"}, "")
			require.Equal(t, ProgramToolCallExitToolFailed, code)
			require.Empty(t, stdout)
			require.JSONEq(t, `{"outcome":"`+outcome+`","content":[{"type":"text","text":"nope"}]}`, stderr)

			code, stdout, stderr = runToolCallCLI(t,
				ProgramToolCallOptions{Tool: "storage_read", Output: ProgramToolCallOutputEnvelope}, "")
			require.Equal(t, ProgramToolCallExitToolFailed, code, "the envelope keeps the outcome's exit code")
			require.JSONEq(t, envelope, stdout)
			require.Empty(t, stderr)
		})
	}
}

func TestProgramToolCallCLIPrintsEnvelope(t *testing.T) {
	envelope := `{"tool_call_id":"tc_1","state":"completed","outcome":"succeeded",` +
		`"content":[{"type":"structured_data","value":{"a":1}}]}`
	startFakeToolCallDaemon(t, reply(http.StatusOK, envelope))
	code, stdout, _ := runToolCallCLI(t,
		ProgramToolCallOptions{Tool: "storage_list", Output: ProgramToolCallOutputEnvelope}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code)
	require.JSONEq(t, envelope, stdout)
	require.True(t, strings.HasSuffix(stdout, "\n"))
}

func TestProgramToolCallCLIReadsInputFromStdin(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded"}`))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_write", Input: "-"},
		"{\n  \"path\": \"a.txt\",\n  \"content\": \"x\"\n}\n")
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
	require.Equal(t, "null\n", stdout, "a result with no content is still one JSON value")
	require.Equal(t, `{"path":"a.txt","content":"x"}`, string(daemon.recorded()[0].Body.Input))
}

func TestProgramToolCallCLIRejectsInvalidInput(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded"}`))
	for _, input := range []string{"[1]", "null", "42", `{"a":1} {"b":2}`, "{", `"text"`} {
		code, _, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list", Input: input}, "")
		require.Equal(t, ProgramToolCallExitUnavailable, code, input)
		require.Contains(t, stderr, "JSON object", input)
	}
	code, _, _ := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list", Input: "-"}, "not json")
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.Empty(t, daemon.recorded())
}

func TestProgramToolCallCLIRequiresProcessEnvironment(t *testing.T) {
	for _, missing := range []string{programToolProcessIDEnv, programToolEndpointEnv} {
		t.Run(missing, func(t *testing.T) {
			startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded"}`))
			t.Setenv(missing, "")
			code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
			require.Equal(t, ProgramToolCallExitUnavailable, code)
			require.Empty(t, stdout)
			require.Equal(t, programToolCallUnavailableMessage+"\n", stderr)
		})
	}
}

func TestProgramToolCallCLIExitCodesForDaemonErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   int
	}{
		{http.StatusForbidden, ProgramToolCallExitUnavailable},
		{http.StatusNotFound, ProgramToolCallExitUnavailable},
		{http.StatusUnprocessableEntity, ProgramToolCallExitUnavailable},
		{http.StatusConflict, ProgramToolCallExitUnavailable},
		{http.StatusInternalServerError, ProgramToolCallExitTransport},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			daemon := startFakeToolCallDaemon(t, reply(tc.status,
				`{"error":"tool is not callable from commands","code":"forbidden"}`))
			code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "spawn_agent"}, "")
			require.Equal(t, tc.want, code)
			require.Empty(t, stdout)
			require.Contains(t, stderr, "spawn_agent: tool is not callable from commands (forbidden)")
			require.Len(t, daemon.recorded(), 1, "non-retryable errors are not retried")
		})
	}
}

func TestProgramToolCallCLIExitCodesForRejectedOffers(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK,
		`{"ack_status":"permanent_reject","error_code":"tool_call_unavailable","error":"tool is not callable"}`))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "spawn_agent"}, "")
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "spawn_agent: tool is not callable (tool_call_unavailable)")
	require.Len(t, daemon.recorded(), 1, "a rejected call is not retried")
}

func TestProgramToolCallCLIExitCodesForIdempotencyConflicts(t *testing.T) {
	for name, handler := range map[string]func(int, fakeToolCallRequest) (int, http.Header, string){
		"daemon": reply(http.StatusConflict,
			`{"error":"idempotency key was already used for a different tool or input","code":"idempotency_conflict"}`),
		"server": reply(http.StatusOK, `{"ack_status":"permanent_reject","error_code":"idempotency_conflict",`+
			`"error":"idempotency key was already used for a different tool or input"}`),
	} {
		t.Run(name, func(t *testing.T) {
			daemon := startFakeToolCallDaemon(t, handler)
			code, stdout, stderr := runToolCallCLI(t,
				ProgramToolCallOptions{Tool: "storage_list", IdempotencyKey: "k-1"}, "")
			require.Equal(t, ProgramToolCallExitUnavailable, code)
			require.Empty(t, stdout)
			require.Contains(t, stderr, "storage_list: idempotency key was already used for a different tool or "+
				"input (idempotency_conflict)")
			require.Len(t, daemon.recorded(), 1, "a conflict is not retried")
		})
	}
}

func TestProgramToolCallCLIRetriesWithTheSameKey(t *testing.T) {
	code, stdout, stderr, requests, took := runToolCallCLIInMemory(t, ProgramToolCallOptions{Tool: "storage_list"},
		func(n int, _ fakeToolCallRequest) (int, http.Header, string) {
			switch n {
			case 0:
				return http.StatusServiceUnavailable, nil, `{"error":"busy","code":"service_unavailable"}`
			case 1:
				return http.StatusTooManyRequests, http.Header{"Retry-After": {"1"}},
					`{"error":"slow down","code":"rate_limited"}`
			case 2:
				return http.StatusOK, nil, `{"tool_call_id":"tc_1","state":"awaiting_approval"}` + "\n"
			case 3:
				return http.StatusOK, nil,
					`{"ack_status":"transient_error","error_code":"storage_unavailable","error":"try again"}`
			default:
				return http.StatusOK, nil, `{"tool_call_id":"tc_1","state":"completed","outcome":"succeeded",` +
					`"content":[{"type":"text","text":"done"}]}`
			}
		})
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
	require.Equal(t, `"done"`+"\n", stdout)
	// 250ms, then max(500ms, Retry-After 1s), then 1s and 2s of doubling backoff.
	require.Equal(t, 250*time.Millisecond+time.Second+time.Second+2*time.Second, took,
		"each retry waits out the backoff, and Retry-After when it is longer")
	require.Len(t, requests, 5)
	key := requests[0].Body.Key
	require.NotEmpty(t, key)
	for _, request := range requests {
		require.Equal(t, key, request.Body.Key)
	}
}

func TestProgramToolCallCLIUsesANewKeyPerInvocation(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded"}`))
	runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
	runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
	requests := daemon.recorded()
	require.Len(t, requests, 2)
	require.NotEqual(t, requests[0].Body.Key, requests[1].Body.Key)
}

func TestProgramToolCallCLISendsTheIdempotencyKey(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"state":"completed","outcome":"succeeded"}`))
	runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list", IdempotencyKey: "nightly/2026-11-17:list"}, "")
	runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
	requests := daemon.recorded()
	require.Len(t, requests, 2)
	require.Equal(t, "nightly/2026-11-17:list", requests[0].Body.Key)

	for _, key := range []string{"has space", "tab\there", strings.Repeat("k", 129)} {
		code, _, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list", IdempotencyKey: key}, "")
		require.Equal(t, ProgramToolCallExitUnavailable, code)
		require.Contains(t, stderr, "--idempotency-key must be")
	}
	require.Len(t, daemon.recorded(), 2, "an invalid key is rejected before the daemon is called")
}

func TestProgramToolCallCLITimeoutWithAKeyCanBeRerun(t *testing.T) {
	startFakeToolCallDaemon(t, reply(http.StatusOK, `{"tool_call_id":"tc_slow","state":"awaiting_approval"}`))
	code, _, stderr := runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "storage_list", IdempotencyKey: "job-1", Timeout: 1500 * time.Millisecond,
	}, "")
	require.Equal(t, ProgramToolCallExitTransport, code)
	require.Contains(t, stderr, "run it again with the same --idempotency-key")
}

func TestProgramToolCallCLITimesOut(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"tool_call_id":"tc_slow","state":"awaiting_approval"}`))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "storage_list", Timeout: 1500 * time.Millisecond,
	}, "")
	require.Equal(t, ProgramToolCallExitTransport, code)
	require.Empty(t, stdout)
	key := daemon.recorded()[0].Body.Key
	require.Contains(t, stderr,
		"tool call tc_slow is still open, so run it again with --idempotency-key "+key+" to pick it up")
}

func TestProgramToolCallCLIFetchesAnUnreadResultAgain(t *testing.T) {
	unread := `{"ack_status":"transient_error","error_code":"tool_call_result_unavailable",` +
		`"error":"tool call tc_big finished (succeeded) but its saved result could not be read"}`
	daemon := startFakeToolCallDaemon(t, func(n int, _ fakeToolCallRequest) (int, http.Header, string) {
		if n == 0 {
			return http.StatusOK, nil, unread
		}
		return http.StatusOK, nil, `{"tool_call_id":"tc_big","state":"completed","outcome":"succeeded",` +
			`"content":[{"type":"text","text":"big"}]}`
	})
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
	require.Equal(t, `"big"`+"\n", stdout)
	requests := daemon.recorded()
	require.Len(t, requests, 2)
	require.Equal(t, requests[0].Body.Key, requests[1].Body.Key, "the result is fetched under the same key")

	daemon = startFakeToolCallDaemon(t, reply(http.StatusOK, unread))
	code, stdout, stderr = runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "storage_list", Timeout: 1500 * time.Millisecond}, "")
	require.Equal(t, ProgramToolCallExitTransport, code)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "tool call tc_big finished (succeeded) but its saved result could not be read; "+
		"run it again with --idempotency-key "+daemon.recorded()[0].Body.Key+
		" to fetch the result without running the tool again")
}

func TestProgramToolCallCLIReportsUnreachableDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the daemon dial retry window")
	}
	t.Setenv(programToolProcessIDEnv, mustProcessID(t))
	t.Setenv(programToolEndpointEnv, filepath.Join(t.TempDir(), "missing.sock"))
	code, _, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list", Timeout: 2 * time.Second}, "")
	require.Equal(t, ProgramToolCallExitTransport, code)
	require.Contains(t, stderr, "timed out")
}

func TestReadProgramToolCallInputLimitsSize(t *testing.T) {
	_, err := readProgramToolCallInput("-", strings.NewReader(`{"a":"`+
		strings.Repeat("x", daemonprotocol.ProgramToolCallMaxInputBytes)+`"}`))
	require.ErrorContains(t, err, "too large")
	_, err = readProgramToolCallInput("-", errReader{})
	require.ErrorContains(t, err, "stdin")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("broken stdin") }

func TestProgramToolCallCLIWaitsForACustomToolResult(t *testing.T) {
	startFakeToolCallDaemon(t, reply(http.StatusOK,
		`{"tool_call_id":"tc_1","state":"awaiting_approval"}`+"\n"+
			`{"tool_call_id":"tc_1","state":"awaiting_result"}`+"\n"+
			`{"tool_call_id":"tc_1","state":"completed","outcome":"succeeded",`+
			`"content":[{"type":"structured_data","value":{"ticket":"T-1"}}]}`+"\n"))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "create_ticket"}, "")
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
	require.Equal(t, `{"ticket":"T-1"}`+"\n", stdout)
	require.Equal(t, "omnarad: waiting for approval of create_ticket in Omnara...\n"+
		"omnarad: waiting for the result of create_ticket...\n", stderr)
}

func TestProgramToolCallCLITimeoutWaitingForACustomToolResultPrintsItsKey(t *testing.T) {
	daemon := startFakeToolCallDaemon(t, reply(http.StatusOK, `{"tool_call_id":"tc_slow","state":"awaiting_result"}`))
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "create_ticket", Timeout: 1500 * time.Millisecond,
	}, "")
	require.Equal(t, ProgramToolCallExitTransport, code)
	require.Empty(t, stdout)
	key := daemon.recorded()[0].Body.Key
	require.Contains(t, stderr, "tool call tc_slow is still open, so run it again with "+
		"--idempotency-key "+key+" to pick it up")

	code, _, stderr = runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "create_ticket", IdempotencyKey: "ticket-1", Timeout: 1500 * time.Millisecond,
	}, "")
	require.Equal(t, ProgramToolCallExitTransport, code)
	require.Contains(t, stderr, "run it again with the same --idempotency-key", "a named call keeps its own hint")
}

func TestProgramToolCallCLIPrintsItsKeyBeforeAnyReport(t *testing.T) {
	for _, tc := range []struct {
		name     string
		canceled bool
		err      error
	}{
		{name: "canceled", canceled: true, err: context.Canceled},
		{name: "retries exhausted", err: errors.New("daemon could not be reached for tool calls")},
		{name: "busy after retries",
			err: httpStatusError{StatusCode: http.StatusServiceUnavailable, Body: "tool call service busy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			var stderr bytes.Buffer
			code := reportProgramToolCallError(ctx, "storage_list", "gen-key-1", false,
				daemonprotocol.ProgramToolCallResult{}, tc.err, &stderr)
			require.Equal(t, ProgramToolCallExitTransport, code)
			require.Contains(t, stderr.String(), "if the call started it is still open, so run it again with "+
				"--idempotency-key gen-key-1 to pick it up")
		})
	}
	var stderr bytes.Buffer
	code := reportProgramToolCallError(t.Context(), "storage_list", "gen-key-1", false,
		daemonprotocol.ProgramToolCallResult{},
		httpStatusError{StatusCode: http.StatusUnprocessableEntity, Body: "input must be a JSON object"}, &stderr)
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.NotContains(t, stderr.String(), "--idempotency-key", "a refused call has nothing to pick up")
}

func TestProgramToolCallCLIKeepsItsKeyWhenALaterAttemptIsRefused(t *testing.T) {
	gone := `{"error":"no running process can call tools here","code":"not_found"}`
	daemon := startFakeToolCallDaemon(t, func(n int, _ fakeToolCallRequest) (int, http.Header, string) {
		if n == 0 {
			return http.StatusOK, nil, ""
		}
		return http.StatusNotFound, nil, gone
	})
	code, _, stderr := runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	requests := daemon.recorded()
	require.Len(t, requests, 2)
	require.Contains(t, stderr, "if the call started it is still open, so run it again with "+
		"--idempotency-key "+requests[0].Body.Key+" to pick it up",
		"the first attempt may have started the call before its stream dropped")

	daemon = startFakeToolCallDaemon(t, reply(http.StatusNotFound, gone))
	code, _, stderr = runToolCallCLI(t, ProgramToolCallOptions{Tool: "storage_list"}, "")
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.Len(t, daemon.recorded(), 1)
	require.NotContains(t, stderr, "--idempotency-key", "a call refused outright has nothing to pick up")

	for name, earlier := range map[string]string{
		"dropped until the retry limit": "",
		"storage unavailable":           `{"ack_status":"transient_error","error_code":"storage_unavailable","error":"try again"}`,
		"limit reached":                 `{"ack_status":"transient_error","error_code":"tool_call_limit_reached","error":"busy"}`,
		"not ready":                     `{"ack_status":"transient_error","error_code":"tool_call_not_ready","error":"starting"}`,
	} {
		t.Run(name, func(t *testing.T) {
			code, _, stderr, requests, took := runToolCallCLIInMemory(t, ProgramToolCallOptions{Tool: "storage_list"},
				func(n int, _ fakeToolCallRequest) (int, http.Header, string) {
					if n < programToolCallMaxAttempts-1 {
						return http.StatusOK, nil, earlier
					}
					return http.StatusNotFound, nil, gone
				})
			require.Equal(t, ProgramToolCallExitUnavailable, code)
			require.Len(t, requests, programToolCallMaxAttempts, "the refusal lands on the last attempt")
			require.Equal(t, 250*time.Millisecond+500*time.Millisecond+time.Second+2*time.Second+4*time.Second+
				5*time.Second+5*time.Second, took, "the backoff doubles up to its cap")
			if name == "limit reached" || name == "not ready" {
				require.NotContains(t, stderr, "--idempotency-key", "a call the server never took has nothing to pick up")
				return
			}
			require.Contains(t, stderr, "--idempotency-key "+requests[0].Body.Key+" to pick it up")
		})
	}
}

func TestProgramToolCallCLICustomToolTransportFailurePrintsItsKey(t *testing.T) {
	last := daemonprotocol.ProgramToolCallResult{
		ToolCallID: "tc_drop", State: daemonprotocol.ProgramToolCallStateAwaitingResult,
	}
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{
			name:     "stream dropped with active context",
			err:      errors.New("daemon stopped before the tool call completed"),
			wantCode: ProgramToolCallExitTransport,
		},
		{
			name:     "http 503 after retries",
			err:      httpStatusError{StatusCode: http.StatusServiceUnavailable, Body: "tool call service busy"},
			wantCode: ProgramToolCallExitTransport,
		},
		{
			name:     "http 404 after awaiting result",
			err:      httpStatusError{StatusCode: http.StatusNotFound, Body: "no running process"},
			wantCode: ProgramToolCallExitUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := reportProgramToolCallError(t.Context(), "create_ticket", "gen-key-1", false, last, tc.err, &stderr)
			require.Equal(t, tc.wantCode, code)
			require.Contains(t, stderr.String(), "tool call tc_drop is still open, so run it again "+
				"with --idempotency-key gen-key-1 to pick it up")
		})
	}

	daemon := startFakeToolCallDaemon(t, func(attempt int, _ fakeToolCallRequest) (int, http.Header, string) {
		if attempt == 0 {
			return http.StatusOK, nil, `{"tool_call_id":"tc_drop","state":"awaiting_result"}` + "\n"
		}
		return http.StatusNotFound, nil, `{"error":"no running process can call tools here","code":"not_found"}`
	})
	code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{
		Tool: "create_ticket", Timeout: 5 * time.Second,
	}, "")
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.Empty(t, stdout)
	key := daemon.recorded()[0].Body.Key
	require.Contains(t, stderr, "tool call tc_drop is still open, so run it again with "+
		"--idempotency-key "+key+" to pick it up")
}

func TestProgramToolCallCLIPrintsScalarStructuredResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		output  ProgramToolCallOutput
		want    string
	}{
		{
			name:    "null alone",
			content: `[{"type":"structured_data","value":null}]`,
			want:    "null\n",
		},
		{
			name:    "null with accompanying text",
			content: `[{"type":"text","text":"side note"},{"type":"structured_data","value":null}]`,
			want:    "null\n",
		},
		{
			name:    "null in text output mode",
			content: `[{"type":"text","text":"side note"},{"type":"structured_data","value":null}]`,
			output:  ProgramToolCallOutputText,
			want:    "null\n",
		},
		{
			name:    "false",
			content: `[{"type":"structured_data","value":false}]`,
			want:    "false\n",
		},
		{
			name:    "zero",
			content: `[{"type":"structured_data","value":0}]`,
			want:    "0\n",
		},
		{
			name:    "empty string",
			content: `[{"type":"structured_data","value":""}]`,
			want:    "\"\"\n",
		},
		{
			name:    "string scalar",
			content: `[{"type":"structured_data","value":"ok"}]`,
			want:    "\"ok\"\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startFakeToolCallDaemon(t, reply(http.StatusOK,
				`{"state":"completed","outcome":"succeeded","content":`+tc.content+`}`))
			code, stdout, stderr := runToolCallCLI(t, ProgramToolCallOptions{
				Tool: "custom_scalar", Output: tc.output,
			}, "")
			require.Equal(t, ProgramToolCallExitSucceeded, code, stderr)
			require.Equal(t, tc.want, stdout)
			require.Empty(t, stderr)
		})
	}
}
