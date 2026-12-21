package machinedaemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localipc"
	"github.com/omnara-ai/omnara/internal/machinedaemon/statedb"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newProgramToolCallTestClient(t *testing.T, apiURL string) (*Client, string) {
	t.Helper()
	processID, err := publicid.Encode(publicid.KindProcess, uuid.New())
	require.NoError(t, err)
	client := New(Config{
		APIURL: apiURL, MachineToken: "machine-secret", OmnaraHome: t.TempDir(),
		ExpectedInstallationID: "inst_test", ExpectedMachineID: "mch_test",
	}, nil, nil)
	t.Cleanup(func() { _ = client.closeState() })
	state, err := client.stateStore(t.Context())
	require.NoError(t, err)
	require.NoError(t, state.ReserveProcess(t.Context(), statedb.Process{
		ProcessID: processID, SupervisorInstanceID: "supervisor", SupervisorToken: "supervisor-secret",
	}))
	return &client, processID
}

func programToolCallSocketClient(endpoint string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return localipc.Dial(ctx, endpoint)
		},
	}}
}

func programToolCallLocalRequest(
	t *testing.T,
	client *http.Client,
	method, path string,
	body string,
) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, "http://daemon"+path, reader)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, data
}

func answerProgramToolCallOffers(
	t *testing.T, client *Client, answer func(daemonprotocol.ToolCallOffer) []daemonprotocol.ToolCallReport,
) *daemonSocketTransport {
	t.Helper()
	transport := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	client.setTransport(transport)
	t.Cleanup(func() { client.clearTransport(transport) })
	go func() {
		for {
			select {
			case <-t.Context().Done():
				return
			case message := <-transport.toolSend:
				if !assert.Equal(t, daemonprotocol.MessageToolCallOffer, message.Type) {
					return
				}
				for _, report := range answer(*message.ToolCallOffer) {
					report.ProcessID, report.Key = message.ToolCallOffer.ProcessID, message.ToolCallOffer.Key
					report.OfferID = message.ToolCallOffer.OfferID
					assert.NoError(t, transport.handleMessage(t.Context(), daemonprotocol.Message{
						Type: daemonprotocol.MessageToolCallReport, ToolCallReport: &report}))
				}
			}
		}
	}()
	return transport
}

func completedProgramToolCall(value string) daemonprotocol.ToolCallReport {
	return daemonprotocol.ToolCallReport{ProgramToolCallResult: daemonprotocol.ProgramToolCallResult{
		ToolCallID: "tc_1", State: daemonprotocol.ProgramToolCallStateCompleted,
		Outcome: daemonprotocol.ProgramToolCallOutcomeSucceeded,
		Content: []daemonprotocol.ProgramToolCallContent{
			{Type: daemonprotocol.ProgramToolCallContentStructuredData, Value: json.RawMessage(value)}},
	}}
}

func TestProgramToolCallServerOffersToBackend(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	stop, err := client.startProgramToolCallServer(t.Context())
	require.NoError(t, err)
	defer stop()
	var offers atomic.Int32
	answerProgramToolCallOffers(t, client, func(offer daemonprotocol.ToolCallOffer) []daemonprotocol.ToolCallReport {
		offers.Add(1)
		assert.Equal(t, processID, offer.ProcessID)
		assert.Equal(t, "storage_list", offer.Name)
		assert.JSONEq(t, `{"prefix":"a"}`, string(offer.Input))
		if offer.Key == "rejected" {
			return []daemonprotocol.ToolCallReport{{AckStatus: daemonprotocol.AckStatusPermanentReject,
				ErrorCode: daemonprotocol.ErrorCodeToolCallUnavailable, Error: "not callable"}}
		}
		return []daemonprotocol.ToolCallReport{
			{ProgramToolCallResult: daemonprotocol.ProgramToolCallResult{
				ToolCallID: "tc_1", State: daemonprotocol.ProgramToolCallStateAwaitingApproval}},
			completedProgramToolCall(`{"ok":true}`),
		}
	})
	endpoint, err := client.processServiceEndpoint(programToolCallService)
	require.NoError(t, err)
	require.Equal(t, "tool-calls.sock", filepath.Base(endpoint))
	local := programToolCallSocketClient(endpoint)
	reports := func(body []byte) []daemonprotocol.ToolCallReport {
		var all []daemonprotocol.ToolCallReport
		decoder := json.NewDecoder(bytes.NewReader(body))
		for decoder.More() {
			var report daemonprotocol.ToolCallReport
			require.NoError(t, decoder.Decode(&report))
			all = append(all, report)
		}
		return all
	}

	response, body := programToolCallLocalRequest(t, local, http.MethodPost, "/tool-calls/"+processID,
		`{"key":"k-1","name":"storage_list","input":{"prefix":"a"}}`)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	streamed := reports(body)
	require.NotEmpty(t, streamed)
	last := streamed[len(streamed)-1]
	require.Equal(t, "k-1", last.Key)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, last.State)
	require.JSONEq(t, `{"ok":true}`, string(last.Content[0].Value))

	_, body = programToolCallLocalRequest(t, local, http.MethodPost, "/tool-calls/"+processID,
		`{"key":"rejected","name":"storage_list","input":{"prefix":"a"}}`)
	streamed = reports(body)
	require.Len(t, streamed, 1)
	require.Equal(t, daemonprotocol.AckStatusPermanentReject, streamed[0].AckStatus)
	require.Equal(t, "not callable", streamed[0].Error)

	before := offers.Load()
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
	}{
		{"unknown process", http.MethodPost, "/tool-calls/" + mustProcessID(t), `{}`, http.StatusNotFound},
		{"invalid process", http.MethodPost, "/tool-calls/not-a-process", `{}`, http.StatusNotFound},
		{"nested path", http.MethodPost, "/tool-calls/" + processID + "/tc_1", `{}`, http.StatusNotFound},
		{"wrong method", http.MethodGet, "/tool-calls/" + processID, "", http.StatusMethodNotAllowed},
		{"missing key", http.MethodPost, "/tool-calls/" + processID, `{"name":"n","input":{}}`,
			http.StatusBadRequest},
		{"not JSON", http.MethodPost, "/tool-calls/" + processID, `nope`, http.StatusBadRequest},
		{"too large", http.MethodPost, "/tool-calls/" + processID,
			`{"key":"k","name":"n","input":{"a":"` + strings.Repeat("x", daemonprotocol.ProgramToolCallMaxInputBytes) + `"}}`,
			http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, body := programToolCallLocalRequest(t, local, tc.method, tc.path, tc.body)
			require.Equal(t, tc.status, response.StatusCode, string(body))
			var apiError programToolCallError
			require.NoError(t, json.Unmarshal(body, &apiError))
			require.NotEmpty(t, apiError.Code)
			require.NotContains(t, string(body), "machine-secret")
		})
	}
	require.Equal(t, before, offers.Load(), "rejected requests must not reach the backend")
}

func mustProcessID(t *testing.T) string {
	t.Helper()
	id, err := publicid.Encode(publicid.KindProcess, uuid.New())
	require.NoError(t, err)
	return id
}

func TestProgramToolCallServerOffersAgainOnReconnect(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	handler := client.newProgramToolCallHandler()
	client.programToolCalls = handler
	server := httptest.NewServer(handler)
	defer server.Close()
	done := make(chan []byte, 1)
	go func() {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			server.URL+"/tool-calls/"+processID, strings.NewReader(`{"key":"k-1","name":"storage_list","input":{}}`))
		if !assert.NoError(t, err) {
			return
		}
		response, err := server.Client().Do(request)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, _ := io.ReadAll(response.Body)
		done <- body
	}()
	require.Eventually(t, func() bool { return len(handler.offers()) == 1 }, 5*time.Second, 10*time.Millisecond)
	offered := handler.offers()[0]
	require.NotEmpty(t, offered.OfferID)
	want := daemonprotocol.ToolCallOffer{ProcessID: processID, OfferID: offered.OfferID}
	want.Key, want.Name, want.Input = "k-1", "storage_list", json.RawMessage(`{}`)
	require.Equal(t, want, offered)
	select {
	case body := <-done:
		t.Fatalf("call returned without a report: %s", body)
	case <-time.After(100 * time.Millisecond):
	}
	handler.report(daemonprotocol.ToolCallReport{ProcessID: processID, Key: "other"})
	stale := completedProgramToolCall(`"stale"`)
	stale.ProcessID, stale.Key, stale.OfferID = processID, "k-1", "an-earlier-offer"
	handler.report(stale)
	unaddressed := completedProgramToolCall(`"stale"`)
	unaddressed.ProcessID, unaddressed.Key = processID, "k-1"
	handler.report(unaddressed)
	select {
	case body := <-done:
		t.Fatalf("call returned another offer's report: %s", body)
	case <-time.After(100 * time.Millisecond):
	}
	report := completedProgramToolCall(`1`)
	report.ProcessID, report.Key, report.OfferID = processID, "k-1", offered.OfferID
	handler.report(report)
	select {
	case body := <-done:
		require.Contains(t, string(body), `"state":"completed"`)
	case <-time.After(5 * time.Second):
		t.Fatal("call did not return after its report")
	}
	require.Empty(t, handler.offers(), "a finished call is not offered again")
}

func TestProgramToolCallServerLimitsConcurrencyPerProcess(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	handler := client.newProgramToolCallHandler()
	server := httptest.NewServer(handler)
	defer server.Close()
	post := func(key string) (int, string, error) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			server.URL+"/tool-calls/"+processID, strings.NewReader(`{"key":"`+key+`","name":"n","input":{}}`))
		if err != nil {
			return 0, "", err
		}
		response, err := server.Client().Do(request)
		if err != nil {
			return 0, "", err
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return response.StatusCode, response.Header.Get("Retry-After"), nil
	}
	var wg sync.WaitGroup
	statuses := make(chan int, programToolCallProcessLimit)
	for i := range programToolCallProcessLimit {
		wg.Go(func() {
			status, _, err := post("k-" + strconv.Itoa(i))
			assert.NoError(t, err)
			statuses <- status
		})
	}
	require.Eventually(t, func() bool { return len(handler.offers()) == programToolCallProcessLimit },
		5*time.Second, 10*time.Millisecond)
	status, retryAfter, err := post("one-more")
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, "1", retryAfter)
	for _, offer := range handler.offers() {
		report := completedProgramToolCall(`1`)
		report.ProcessID, report.Key, report.OfferID = offer.ProcessID, offer.Key, offer.OfferID
		handler.report(report)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		require.Equal(t, http.StatusOK, status)
	}
	require.Eventually(t, func() bool { return handler.acquire(processID) }, 5*time.Second, 10*time.Millisecond,
		"slots must be released")
}

func TestProgramToolCallPrepare(t *testing.T) {
	shell := processcmd.ForShell("echo hi", processcmd.ShellSH, processcmd.IOModePipe)
	transfer := processcmd.ForFileTransfer(processcmd.FileTransfer{
		Direction: processcmd.FileTransferUpload, LocalPath: "report.txt",
	})
	for _, tc := range []struct {
		name        string
		spec        processcmd.ExecutionSpec
		offered     bool
		unavailable bool
		preparation string
		want        bool
	}{
		{name: "enabled shell", spec: shell, offered: true, want: true},
		{name: "not offered", spec: shell},
		{name: "file transfer", spec: transfer, offered: true},
		{name: "server unavailable", spec: shell, offered: true, unavailable: true},
		{name: "preparation failed", spec: shell, offered: true, preparation: "bad cwd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := New(Config{
				OmnaraHome: t.TempDir(), ExpectedInstallationID: "inst_test", ExpectedMachineID: "mch_test",
			}, nil, nil)
			client.programToolCallsUnavailable = tc.unavailable
			processID := mustProcessID(t)
			assignment := ProcessAssignment{
				ID: processID, ProgrammaticToolCalls: tc.offered, PreparationError: tc.preparation,
				Process:           Process{ExecutionSpec: tc.spec},
				ProgramToolHelper: &processServiceHelper{Endpoint: "stale"},
			}
			client.prepareProgramToolCalls(&assignment)
			require.Equal(t, tc.preparation, assignment.PreparationError, "the feature must never fail preparation")
			if !tc.want {
				require.Nil(t, assignment.ProgramToolHelper)
				require.False(t, assignment.ProgrammaticToolCalls)
				return
			}
			require.NotNil(t, assignment.ProgramToolHelper)
			require.True(t, filepath.IsAbs(assignment.ProgramToolHelper.Executable))
			require.Equal(t, "tool-calls.sock", filepath.Base(assignment.ProgramToolHelper.Endpoint))
			require.Empty(t, assignment.ProgramToolHelper.Capability)
		})
	}
}

func TestProgramToolCallEnvironmentReplacesUserValues(t *testing.T) {
	helper := &processServiceHelper{
		Executable: "/opt/omnara/omnarad", Endpoint: "/run/tool-calls.sock", BinDir: "/run/tool-bin"}
	base := workloadProcessEnv(
		[]string{"PATH=/bin", "OMNARA_TOOL_ENDPOINT=/ambient.sock", "OMNARA_HOME=/home/omnara"},
		"/bin",
		map[string]string{"OMNARA_TOOL_ENDPOINT": "/forged.sock", "OMNARA_BIN": "/tmp/evil", "KEEP": "1"},
	)
	for _, entry := range base {
		require.False(t, strings.HasPrefix(entry, "OMNARA_TOOL_"), entry)
		require.False(t, strings.HasPrefix(entry, "OMNARA_BIN="), entry)
	}
	env := programToolCallEnvironment(
		append(base, "omnara_tool_endpoint=/late.sock", "OMNARA_PROCESS_ID=prc_forged"), "prc_real", helper)
	values := map[string][]string{}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		values[strings.ToUpper(name)] = append(values[strings.ToUpper(name)], value)
	}
	require.Equal(t, []string{"prc_real"}, values["OMNARA_PROCESS_ID"])
	require.Equal(t, []string{"/run/tool-calls.sock"}, values["OMNARA_TOOL_ENDPOINT"])
	require.NotContains(t, values, "OMNARA_TOOL_CAPABILITY")
	require.Equal(t, []string{"/opt/omnara/omnarad"}, values["OMNARA_BIN"])
	require.Equal(t, []string{"/run/tool-bin" + string(os.PathListSeparator) + "/bin"}, values["PATH"])
	again := programToolCallEnvironment(env, "prc_real", helper)
	require.Contains(t, again, "PATH=/run/tool-bin"+string(os.PathListSeparator)+"/bin")
	withoutBin := &processServiceHelper{Executable: helper.Executable, Endpoint: helper.Endpoint}
	require.Contains(t, programToolCallEnvironment([]string{"PATH=/bin"}, "prc_real", withoutBin), "PATH=/bin",
		"without a private bin directory the command lookup order is left alone")
	require.Equal(t, []string{"1"}, values["KEEP"])
	require.Equal(t, []string{"/home/omnara"}, values["OMNARA_HOME"])
	if runtime.GOOS != "windows" {
		require.Contains(t, programToolCallEnvironment([]string{"PATH=/bin", "path=user"}, "prc_real", helper), "path=user",
			"a differently cased variable is not PATH on POSIX")
	}
}

func TestProgramToolCallOfferReachesAssignment(t *testing.T) {
	for _, offered := range []bool{false, true} {
		var offer daemonprotocol.ProcessOffer
		payload := `{"execution_spec":{"kind":"shell","shell":{"command":"echo","shell_selector":"sh",` +
			`"io_mode":"pipe"}},"process_id":"prc_offer_tools"`
		if offered {
			payload += `,"programmatic_tool_calls":true`
		}
		require.NoError(t, json.NewDecoder(bytes.NewReader([]byte(payload+"}"))).Decode(&offer))
		assignments := make(chan ProcessAssignment, 1)
		release := make(chan struct{})
		client := New(Config{}, nil, nil)
		client.runnerLauncher = blockingPrepareLauncher{
			started: make(chan struct{}), release: release, assignments: assignments,
		}
		transport := newDaemonSocketTransport(&client, DaemonRuntime{}, localStartupState{})
		transport.offerProcess(t.Context(), offer)
		select {
		case assignment := <-assignments:
			require.Equal(t, offered, assignment.ProgrammaticToolCalls)
		case <-time.After(time.Second):
			t.Fatal("offer did not reach process preparation")
		}
		close(release)
		transport.stopAndWait(func() {})
	}
}

func TestProgramToolCallEnvironmentReachesPreparedCommand(t *testing.T) {
	bootstrap, _, _ := acceptedRunnerServerState(t)
	helper := &processServiceHelper{
		Executable: "/opt/omnara/omnarad", Endpoint: "/run/tool-calls.sock", BinDir: "/run/tool-bin"}
	for _, withHelper := range []bool{false, true} {
		assignment := ProcessAssignment{
			ID: bootstrap.ProcessID,
			Process: Process{
				ExecutionSpec: processcmd.ForShell("true", processcmd.ShellSH, processcmd.IOModePipe),
				Cwd:           t.TempDir(),
			},
			Env: map[string]string{"OMNARA_TOOL_ENDPOINT": "/forged.sock", "OMNARA_PROCESS_ID": "prc_forged"},
		}
		if withHelper {
			assignment.ProgrammaticToolCalls, assignment.ProgramToolHelper = true, helper
		}
		runner, err := prepareLocalRunner(t.Context(), bootstrap, assignment)
		require.NoError(t, err)
		require.NoError(t, runner.startErr)
		t.Cleanup(func() { _ = runner.output.Close() })
		env := strings.Join(runner.cmd.Env, "\n")
		require.NotContains(t, env, "forged")
		if withHelper {
			require.Contains(t, runner.cmd.Env, "OMNARA_TOOL_ENDPOINT=/run/tool-calls.sock")
			require.Contains(t, runner.cmd.Env, "OMNARA_PROCESS_ID="+bootstrap.ProcessID)
			require.Contains(t, runner.cmd.Env, "OMNARA_BIN=/opt/omnara/omnarad")
		} else {
			require.NotContains(t, env, "OMNARA_TOOL_")
		}
	}
}

func TestProgramToolCallCLIThroughDaemonServer(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	stop, err := client.startProgramToolCallServer(t.Context())
	require.NoError(t, err)
	defer stop()
	approved := make(chan struct{})
	answerProgramToolCallOffers(t, client, func(offer daemonprotocol.ToolCallOffer) []daemonprotocol.ToolCallReport {
		assert.Equal(t, "storage_list", offer.Name)
		assert.JSONEq(t, `{"prefix":"x"}`, string(offer.Input))
		go func() {
			<-approved
			report := completedProgramToolCall(`{"files":["x/a"]}`)
			report.ProcessID, report.Key, report.OfferID = offer.ProcessID, offer.Key, offer.OfferID
			client.programToolCalls.report(report)
		}()
		return []daemonprotocol.ToolCallReport{{ProgramToolCallResult: daemonprotocol.ProgramToolCallResult{
			ToolCallID: "tc_1", State: daemonprotocol.ProgramToolCallStateAwaitingApproval}}}
	})
	assignment := ProcessAssignment{
		ID: processID, ProgrammaticToolCalls: true,
		Process: Process{ExecutionSpec: processcmd.ForShell("true", processcmd.ShellSH, processcmd.IOModePipe)},
	}
	client.prepareProgramToolCalls(&assignment)
	require.NotNil(t, assignment.ProgramToolHelper)
	entries, err := os.ReadDir(assignment.ProgramToolHelper.BinDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the directory added to PATH exposes only omnarad")
	require.Equal(t, "omnarad", strings.TrimSuffix(entries[0].Name(), filepath.Ext(entries[0].Name())))
	for _, entry := range programToolCallEnvironment(nil, processID, assignment.ProgramToolHelper) {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	stderr := &approvalNotice{waiting: approved}
	var stdout bytes.Buffer
	code := RunProgramToolCall(t.Context(), ProgramToolCallOptions{
		Tool: "storage_list", Input: `{"prefix":"x"}`, Timeout: time.Minute,
	}, nil, &stdout, stderr)
	require.Equal(t, ProgramToolCallExitSucceeded, code, stderr.String())
	require.Equal(t, `{"files":["x/a"]}`+"\n", stdout.String())
	require.Contains(t, stderr.String(), "waiting for approval of storage_list")

	stdout.Reset()
	t.Setenv(programToolProcessIDEnv, mustProcessID(t))
	var denied bytes.Buffer
	code = RunProgramToolCall(t.Context(), ProgramToolCallOptions{Tool: "storage_list", Timeout: time.Minute},
		nil, &stdout, &denied)
	require.Equal(t, ProgramToolCallExitUnavailable, code)
	require.Contains(t, denied.String(), "no running process can call tools here")
}

type approvalNotice struct {
	bytes.Buffer
	once    sync.Once
	waiting chan struct{}
}

func (n *approvalNotice) Write(p []byte) (int, error) {
	n.once.Do(func() { close(n.waiting) })
	return n.Buffer.Write(p)
}

func startAbandonedProgramToolCall(
	t *testing.T, handler *programToolCallHandler, processID string,
) (abandon func()) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost,
			server.URL+"/tool-calls/"+processID, strings.NewReader(`{"key":"k-1","name":"storage_list","input":{}}`))
		if !assert.NoError(t, err) {
			return
		}
		response, err := server.Client().Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()
	require.Eventually(t, func() bool { return len(handler.offers()) == 1 }, 5*time.Second, 10*time.Millisecond)
	return cancel
}

func nextProgramToolCallMessage(t *testing.T, transport *daemonSocketTransport) daemonprotocol.Message {
	t.Helper()
	select {
	case message := <-transport.toolSend:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("no message was sent")
		return daemonprotocol.Message{}
	}
}

func TestProgramToolCallServerDetachesAbandonedCall(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	handler := client.newProgramToolCallHandler()
	client.programToolCalls = handler
	transport := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	client.setTransport(transport)
	t.Cleanup(func() { client.clearTransport(transport) })

	abandon := startAbandonedProgramToolCall(t, handler, processID)
	offered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, daemonprotocol.MessageToolCallOffer, offered.Type)
	require.NotEmpty(t, offered.ToolCallOffer.OfferID)
	abandon()
	message := nextProgramToolCallMessage(t, transport)
	require.Equal(t, daemonprotocol.MessageToolCallCancel, message.Type)
	require.Equal(t, daemonprotocol.ToolCallCancel{ProcessID: processID, Key: "k-1",
		OfferID: offered.ToolCallOffer.OfferID}, *message.ToolCallCancel, "a detach names the offer it leaves")
	require.Eventually(t, func() bool { return len(handler.offers()) == 0 }, 5*time.Second, 10*time.Millisecond)
}

func TestProgramToolCallServerDoesNotReplayADetach(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	handler := client.newProgramToolCallHandler()
	client.programToolCalls = handler
	first := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	client.setTransport(first)

	abandon := startAbandonedProgramToolCall(t, handler, processID)
	nextProgramToolCallMessage(t, first)
	abandon()
	require.Equal(t, daemonprotocol.MessageToolCallCancel, nextProgramToolCallMessage(t, first).Type)
	client.clearTransport(first)

	transport := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	handler.resume(t.Context(), transport)
	require.Empty(t, transport.toolSend, "the call stays open on the server, so nothing is sent again")
}

func TestProgramToolCallServerAssemblesChunkedResults(t *testing.T) {
	handler, transport, server, processID := newProgramToolCallWaiterTest(t)
	body := `{"key":"k-1","name":"storage_list","input":{}}`
	content, err := json.Marshal([]daemonprotocol.ProgramToolCallContent{
		{Type: daemonprotocol.ProgramToolCallContentText, Text: strings.Repeat("x", 3*daemonprotocol.MaxMessageBytes)}})
	require.NoError(t, err)
	chunk := func(offerID string, index int, final bool, data []byte) daemonprotocol.ToolCallReport {
		return daemonprotocol.ToolCallReport{ProcessID: processID, Key: "k-1", OfferID: offerID,
			ProgramToolCallResult: daemonprotocol.ProgramToolCallResult{ToolCallID: "tc_1",
				State: daemonprotocol.ProgramToolCallStateCompleted, Outcome: daemonprotocol.ProgramToolCallOutcomeSucceeded},
			ContentChunk: &daemonprotocol.ToolCallContentChunk{Index: index, Final: final, Data: data}}
	}
	half := len(content) / 2

	call := streamProgramToolCall(t, server, processID, body)
	offered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, http.StatusOK, <-call.status)
	handler.report(chunk(offered.ToolCallOffer.OfferID, 0, false, content[:10]))
	handler.report(chunk(offered.ToolCallOffer.OfferID, 0, false, content[:half]))
	handler.report(chunk(offered.ToolCallOffer.OfferID, 1, true, content[half:]))
	report := call.next(t)
	require.Equal(t, daemonprotocol.ProgramToolCallOutcomeSucceeded, report.Outcome)
	require.Nil(t, report.ContentChunk)
	require.Len(t, report.Content, 1)
	require.Len(t, report.Content[0].Text, 3*daemonprotocol.MaxMessageBytes,
		"a restarted transfer replaces the partial one")
	call.ended(t)

	call = streamProgramToolCall(t, server, processID, body)
	offered = nextProgramToolCallMessage(t, transport)
	require.Equal(t, http.StatusOK, <-call.status)
	handler.report(chunk(offered.ToolCallOffer.OfferID, 0, false, content[:half]))
	handler.report(chunk(offered.ToolCallOffer.OfferID, 2, true, content[half:]))
	report = call.next(t)
	require.Equal(t, daemonprotocol.AckStatusTransientError, report.AckStatus)
	require.Equal(t, daemonprotocol.ErrorCodeToolCallResultUnavailable, report.ErrorCode,
		"a missing piece fails the transfer so the command can fetch the result again")
	call.ended(t)
}

func TestProgramToolCallServerRefusesOffersTooLargeToSend(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	handler := client.newProgramToolCallHandler()
	client.programToolCalls = handler
	for name, body := range map[string]string{
		"escaped input": `{"key":"k-1","name":"storage_read","input":{"path":"` + strings.Repeat("<", 200_000) + `"}}`,
		"long name":     `{"key":"k-1","name":"` + strings.Repeat("n", daemonprotocol.ProgramToolCallMaxNameBytes+1) + `","input":{}}`,
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/tool-calls/"+processID, strings.NewReader(body))
		handler.ServeHTTP(recorder, request)
		require.GreaterOrEqual(t, recorder.Code, 400, name)
		require.Less(t, recorder.Code, 500, name)
		require.Empty(t, handler.offers(), name)
	}
}

func TestProgramToolCallOfferWaitsForSendQueue(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	transport := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	for range cap(transport.toolSend) {
		transport.toolSend <- daemonprotocol.Message{Type: daemonprotocol.MessageToolCallOffer}
	}
	sent := make(chan bool, 1)
	go func() {
		sent <- transport.offerToolCall(t.Context(), daemonprotocol.ToolCallOffer{ProcessID: processID})
	}()
	select {
	case <-sent:
		t.Fatal("offer did not wait for room")
	case <-time.After(50 * time.Millisecond):
	}
	require.True(t, transport.enqueue(daemonprotocol.Message{Type: daemonprotocol.MessageHeartbeat}),
		"a heartbeat has room while offers wait")
	<-transport.toolSend
	require.True(t, <-sent)
	require.Empty(t, transport.fatal, "a full queue must not fail the websocket")

	go func() {
		sent <- transport.offerToolCall(t.Context(), daemonprotocol.ToolCallOffer{ProcessID: processID})
	}()
	close(transport.done)
	require.False(t, <-sent)
}

type heldMessageWriter struct {
	writing chan daemonprotocol.Message
	release chan struct{}
}

func (w *heldMessageWriter) Write(ctx context.Context, message daemonprotocol.Message) error {
	w.writing <- message
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *heldMessageWriter) Ping(context.Context) error { return nil }

func (w *heldMessageWriter) next(t *testing.T) daemonprotocol.Message {
	t.Helper()
	select {
	case message := <-w.writing:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was written")
		return daemonprotocol.Message{}
	}
}

func TestProgramToolCallOfferBurstLeavesHeartbeatsFlowing(t *testing.T) {
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	transport := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	wire := &heldMessageWriter{writing: make(chan daemonprotocol.Message, 1024), release: make(chan struct{})}
	ctx := t.Context()
	writer := make(chan error, 1)
	go func() { writer <- transport.writeLoop(ctx, wire) }()

	require.True(t, transport.enqueue(daemonprotocol.Message{Type: daemonprotocol.MessageReport}))
	require.Equal(t, daemonprotocol.MessageReport, wire.next(t).Type, "the writer is stuck on a large report")

	const burst = 5 * 16
	require.Greater(t, burst, daemonToolSendQueueSize)
	var offers sync.WaitGroup
	for i := range burst {
		offers.Go(func() {
			offer := daemonprotocol.ToolCallOffer{ProcessID: processID, OfferID: strconv.Itoa(i)}
			offer.Key = strconv.Itoa(i)
			assert.True(t, transport.offerToolCall(ctx, offer))
		})
	}
	require.Eventually(t, func() bool { return len(transport.toolSend) == cap(transport.toolSend) },
		5*time.Second, time.Millisecond, "the offers fill their queue")
	const heartbeats = 3
	for range heartbeats {
		require.True(t, transport.enqueue(daemonprotocol.Message{Type: daemonprotocol.MessageHeartbeat}),
			"a heartbeat still has room")
	}
	require.Empty(t, transport.fatal, "a burst of offers must not fail the websocket")

	wire.release <- struct{}{}
	for range heartbeats {
		require.Equal(t, daemonprotocol.MessageHeartbeat, wire.next(t).Type,
			"heartbeats are written before the offers ahead of them")
		wire.release <- struct{}{}
	}
	close(wire.release)
	offered := map[string]bool{}
	for range burst {
		message := wire.next(t)
		require.Equal(t, daemonprotocol.MessageToolCallOffer, message.Type)
		offered[message.ToolCallOffer.OfferID] = true
	}
	require.Len(t, offered, burst, "every offer is written once")
	offers.Wait()
	require.Empty(t, transport.fatal)
	select {
	case err := <-writer:
		t.Fatalf("the writer stopped: %v", err)
	default:
	}
}

type streamedProgramToolCall struct {
	status  chan int
	reports chan daemonprotocol.ToolCallReport
	body    chan string
	stop    context.CancelFunc
}

func streamProgramToolCall(t *testing.T, server *httptest.Server, processID, body string) *streamedProgramToolCall {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	call := &streamedProgramToolCall{status: make(chan int, 1), reports: make(chan daemonprotocol.ToolCallReport, 16),
		body: make(chan string, 1), stop: stop}
	go func() {
		defer close(call.reports)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/tool-calls/"+processID,
			strings.NewReader(body))
		if !assert.NoError(t, err) {
			return
		}
		response, err := server.Client().Do(request)
		if err != nil {
			return
		}
		defer func() { _ = response.Body.Close() }()
		call.status <- response.StatusCode
		if response.StatusCode != http.StatusOK {
			data, _ := io.ReadAll(response.Body)
			call.body <- string(data)
			return
		}
		decoder := json.NewDecoder(response.Body)
		for {
			var report daemonprotocol.ToolCallReport
			if decoder.Decode(&report) != nil {
				return
			}
			call.reports <- report
		}
	}()
	return call
}

func (c *streamedProgramToolCall) next(t *testing.T) daemonprotocol.ToolCallReport {
	t.Helper()
	select {
	case report, ok := <-c.reports:
		require.True(t, ok, "the request ended without another report")
		return report
	case <-time.After(5 * time.Second):
		t.Fatal("no report arrived")
		return daemonprotocol.ToolCallReport{}
	}
}

func (c *streamedProgramToolCall) ended(t *testing.T) {
	t.Helper()
	select {
	case report, ok := <-c.reports:
		require.False(t, ok, "unexpected report %+v", report)
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end")
	}
}

func programToolCallWaiters(handler *programToolCallHandler, processID, key string) int {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	call, ok := handler.calls[processID+"\x00"+key]
	if !ok {
		return 0
	}
	return len(call.waiters)
}

func newProgramToolCallWaiterTest(
	t *testing.T,
) (*programToolCallHandler, *daemonSocketTransport, *httptest.Server, string) {
	t.Helper()
	client, processID := newProgramToolCallTestClient(t, "http://unused.invalid")
	handler := client.newProgramToolCallHandler()
	client.programToolCalls = handler
	transport := newDaemonSocketTransport(client, DaemonRuntime{}, localStartupState{})
	client.setTransport(transport)
	t.Cleanup(func() { client.clearTransport(transport) })
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return handler, transport, server, processID
}

func TestProgramToolCallServerSharesACallInFlightBetweenWaiters(t *testing.T) {
	handler, transport, server, processID := newProgramToolCallWaiterTest(t)
	first := streamProgramToolCall(t, server, processID,
		`{"key":"k-1","name":"storage_list","input":{"prefix":"a","limit":2}}`)
	offered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, daemonprotocol.MessageToolCallOffer, offered.Type)
	require.Equal(t, http.StatusOK, <-first.status)
	awaiting := daemonprotocol.ToolCallReport{ProcessID: processID, Key: "k-1",
		OfferID: offered.ToolCallOffer.OfferID, ProgramToolCallResult: daemonprotocol.ProgramToolCallResult{
			ToolCallID: "tc_1", State: daemonprotocol.ProgramToolCallStateAwaitingApproval}}
	handler.report(awaiting)
	require.Equal(t, daemonprotocol.ProgramToolCallStateAwaitingApproval, first.next(t).State)

	second := streamProgramToolCall(t, server, processID,
		`{"key":"k-1","name":"storage_list","input":{ "limit": 2.0, "prefix": "a" }}`)
	require.Equal(t, http.StatusOK, <-second.status)
	replayed := second.next(t)
	require.Equal(t, daemonprotocol.ProgramToolCallStateAwaitingApproval, replayed.State,
		"a waiter that attaches late is told the state the call is already in")
	require.Equal(t, "tc_1", replayed.ToolCallID)
	require.Equal(t, 2, programToolCallWaiters(handler, processID, "k-1"))
	require.Empty(t, transport.toolSend, "the call is offered once however many requests wait for it")
	require.Len(t, handler.offers(), 1)

	done := completedProgramToolCall(`{"files":["a/1"]}`)
	done.ProcessID, done.Key, done.OfferID = processID, "k-1", offered.ToolCallOffer.OfferID
	handler.report(done)
	for _, waiter := range []*streamedProgramToolCall{first, second} {
		report := waiter.next(t)
		require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, report.State)
		require.JSONEq(t, `{"files":["a/1"]}`, string(report.Content[0].Value))
		waiter.ended(t)
	}
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 0 },
		5*time.Second, 10*time.Millisecond)
	require.Empty(t, handler.offers())
	require.Empty(t, transport.toolSend, "a finished call is not canceled")
	require.True(t, handler.acquire(processID), "slots must be released")
}

func TestProgramToolCallServerDetachesOnlyWhenTheLastWaiterLeaves(t *testing.T) {
	handler, transport, server, processID := newProgramToolCallWaiterTest(t)
	body := `{"key":"k-1","name":"storage_list","input":{}}`
	first := streamProgramToolCall(t, server, processID, body)
	offered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, http.StatusOK, <-first.status)
	second := streamProgramToolCall(t, server, processID, body)
	require.Equal(t, http.StatusOK, <-second.status)
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 2 },
		5*time.Second, 10*time.Millisecond)

	first.stop()
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 1 },
		5*time.Second, 10*time.Millisecond)
	select {
	case message := <-transport.toolSend:
		t.Fatalf("a waiter leaving detached the call another still waits for: %+v", message)
	case <-time.After(100 * time.Millisecond):
	}
	require.Len(t, handler.offers(), 1, "the call stays offered for the remaining waiter")

	done := completedProgramToolCall(`1`)
	done.ProcessID, done.Key, done.OfferID = processID, "k-1", offered.ToolCallOffer.OfferID
	handler.report(done)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, second.next(t).State)
	second.ended(t)

	third := streamProgramToolCall(t, server, processID, body)
	reoffered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, daemonprotocol.MessageToolCallOffer, reoffered.Type)
	require.Equal(t, http.StatusOK, <-third.status)
	fourth := streamProgramToolCall(t, server, processID, body)
	require.Equal(t, http.StatusOK, <-fourth.status)
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 2 },
		5*time.Second, 10*time.Millisecond)
	third.stop()
	fourth.stop()
	cancel := nextProgramToolCallMessage(t, transport)
	require.Equal(t, daemonprotocol.MessageToolCallCancel, cancel.Type)
	require.Equal(t, reoffered.ToolCallOffer.OfferID, cancel.ToolCallCancel.OfferID)
	require.Eventually(t, func() bool { return len(handler.offers()) == 0 }, 5*time.Second, 10*time.Millisecond)
	select {
	case message := <-transport.toolSend:
		t.Fatalf("the call was detached more than once: %+v", message)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestProgramToolBinDirConcurrent(t *testing.T) {
	client := New(Config{
		OmnaraHome: t.TempDir(), ExpectedInstallationID: "inst_test", ExpectedMachineID: "mch_test",
	}, nil, nil)
	executable := filepath.Join(t.TempDir(), "omnarad")
	require.NoError(t, os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o700))
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	dirs := make(chan string, 16)
	for range 16 {
		wg.Go(func() {
			dir, err := client.programToolBinDir(executable)
			if err != nil {
				errs <- err
				return
			}
			dirs <- dir
		})
	}
	wg.Wait()
	close(errs)
	close(dirs)
	for err := range errs {
		require.NoError(t, err)
	}
	var dir string
	for d := range dirs {
		require.NotEmpty(t, d)
		dir = d
	}
	target, err := os.Readlink(filepath.Join(dir, "omnarad"))
	require.NoError(t, err)
	require.Equal(t, executable, target)
}

func TestProgramToolCallServerRefusesAKeyInFlightForAnotherCall(t *testing.T) {
	handler, transport, server, processID := newProgramToolCallWaiterTest(t)
	first := streamProgramToolCall(t, server, processID, `{"key":"k-1","name":"storage_list","input":{"prefix":"a"}}`)
	offered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, http.StatusOK, <-first.status)
	for name, body := range map[string]string{
		"another tool":  `{"key":"k-1","name":"storage_read","input":{"prefix":"a"}}`,
		"another input": `{"key":"k-1","name":"storage_list","input":{"prefix":"b"}}`,
		"a wider input": `{"key":"k-1","name":"storage_list","input":{"prefix":"a","limit":1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			conflict := streamProgramToolCall(t, server, processID, body)
			require.Equal(t, http.StatusConflict, <-conflict.status)
			var apiError programToolCallError
			require.NoError(t, json.Unmarshal([]byte(<-conflict.body), &apiError))
			require.Equal(t, daemonprotocol.ErrorCodeIdempotencyConflict, apiError.Code)
		})
	}
	require.Equal(t, 1, programToolCallWaiters(handler, processID, "k-1"))
	require.Empty(t, transport.toolSend, "a refused request neither offers nor cancels")
	done := completedProgramToolCall(`"a"`)
	done.ProcessID, done.Key, done.OfferID = processID, "k-1", offered.ToolCallOffer.OfferID
	handler.report(done)
	report := first.next(t)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, report.State)
	require.JSONEq(t, `"a"`, string(report.Content[0].Value))
}

func TestProgramToolCallServerDeliversOfferAfterFirstWaiterLeavesFullQueue(t *testing.T) {
	handler, transport, server, processID := newProgramToolCallWaiterTest(t)
	for i := range cap(transport.toolSend) {
		transport.toolSend <- daemonprotocol.Message{
			Type:          daemonprotocol.MessageToolCallOffer,
			ToolCallOffer: &daemonprotocol.ToolCallOffer{ProcessID: processID, OfferID: "fill-" + strconv.Itoa(i)},
		}
	}

	body := `{"key":"k-1","name":"storage_list","input":{"prefix":"a"}}`
	first := streamProgramToolCall(t, server, processID, body)
	require.Equal(t, http.StatusOK, <-first.status)
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 1 },
		5*time.Second, 10*time.Millisecond)

	second := streamProgramToolCall(t, server, processID, body)
	require.Equal(t, http.StatusOK, <-second.status)
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 2 },
		5*time.Second, 10*time.Millisecond)

	first.stop()
	require.Eventually(t, func() bool { return programToolCallWaiters(handler, processID, "k-1") == 1 },
		5*time.Second, 10*time.Millisecond)

	for range cap(transport.toolSend) {
		filler := nextProgramToolCallMessage(t, transport)
		require.Equal(t, daemonprotocol.MessageToolCallOffer, filler.Type)
		require.True(t, strings.HasPrefix(filler.ToolCallOffer.OfferID, "fill-"))
	}

	offered := nextProgramToolCallMessage(t, transport)
	require.Equal(t, daemonprotocol.MessageToolCallOffer, offered.Type)
	require.Equal(t, "k-1", offered.ToolCallOffer.Key)

	done := completedProgramToolCall(`{"files":["a/1"]}`)
	done.ProcessID, done.Key, done.OfferID = processID, "k-1", offered.ToolCallOffer.OfferID
	handler.report(done)
	report := second.next(t)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, report.State)
	require.JSONEq(t, `{"files":["a/1"]}`, string(report.Content[0].Value))
	second.ended(t)
}
