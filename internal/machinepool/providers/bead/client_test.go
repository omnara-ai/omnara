package bead

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRESTClient(t *testing.T, handler http.HandlerFunc) *restClient {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	base, ok := server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	transport := base.Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	transport.TLSClientConfig.InsecureSkipVerify = true
	client := &http.Client{Transport: transport}
	return newRESTClient("https://api.bead.test", "api-key", client, client)
}

func connectFrame(flags byte, payload string) []byte {
	frame := make([]byte, 5, 5+len(payload))
	frame[0] = flags
	binary.BigEndian.PutUint32(frame[1:], uint32(len(payload)))
	return append(frame, payload...)
}

func commandOutputFrame(output string) []byte {
	return connectFrame(0, `{"event":{"data":{"stdout":"`+base64.StdEncoding.EncodeToString([]byte(output))+`"}}}`)
}

func TestRESTClientUsesBeadEndpoints(t *testing.T) {
	var startBody startProcessRequest
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.Host + r.URL.Path
		if strings.HasPrefix(r.Host, "49983-") {
			assert.Equal(t, "envd-token", r.Header.Get("X-Access-Token"), route)
			assert.Empty(t, r.Header.Get("X-API-Key"), route)
		} else {
			assert.Equal(t, "api-key", r.Header.Get("X-Api-Key"), route)
			assert.Empty(t, r.Header.Get("X-Access-Token"), route)
		}
		switch route {
		case "POST api.bead.test/v2/sandboxes/sbx1/connect":
			assert.JSONEq(t, `{"timeout":86400}`, readBody(t, r))
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","domain":"bead.run","envdAccessToken":"envd-token"}`))
		case "POST api.bead.test/v2/sandboxes":
			assert.Equal(t, "omnara-mch-example", r.Header.Get("Idempotency-Key"))
			assert.JSONEq(t, `{"templateID":"base","cpuCount":2,"memoryMB":4096,"timeout":86400,
				"autoPause":true,"autoResume":{"enabled":true},"metadata":{"omnara-machine":"mch_x"}}`, readBody(t, r))
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","envdAccessToken":"envd-token","metadata":[]}`))
		case "GET api.bead.test/v2/sandboxes":
			assert.Equal(t, "running,paused", r.URL.Query().Get("state"))
			assert.Equal(t, "2", r.URL.Query().Get("limit"))
			assert.Equal(t, "omnara-machine=mch_x", r.URL.Query().Get("metadata"))
			if r.URL.Query().Get("nextToken") == "" {
				w.Header().Set("X-Next-Token", "next")
				_, _ = w.Write([]byte(`[{"sandboxID":"sbx1","state":"running","metadata":{"omnara-machine":"mch_x"}}]`))
			} else {
				assert.Equal(t, "next", r.URL.Query().Get("nextToken"))
				_, _ = w.Write([]byte(`[{"sandboxID":"sbx2","state":"paused","metadata":{"omnara-machine":"mch_x"}}]`))
			}
		case "GET api.bead.test/sandboxes/sbx1":
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","state":"running","cpuCount":2,"memoryMB":4096,` +
				`"domain":"bead.run","envdAccessToken":"envd-token"}`))
		case "GET api.bead.test/sandboxes/gone", "DELETE api.bead.test/sandboxes/gone":
			w.WriteHeader(http.StatusNotFound)
		case "DELETE api.bead.test/sandboxes/sbx1":
			w.WriteHeader(http.StatusNoContent)
		case "POST 49983-sbx1.bead.run/process.Process/Start":
			assert.Equal(t, "application/connect+json", r.Header.Get("Content-Type"))
			raw, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, uint32(len(raw)-5), binary.BigEndian.Uint32(raw[1:5]))
			assert.NoError(t, json.Unmarshal(raw[5:], &startBody))
			_, _ = w.Write(append(connectFrame(0, `{"event":{"start":{"pid":42}}}`), commandOutputFrame("omnara-launcher-active\n")...))
		default:
			t.Errorf("unexpected request %s", route)
			w.WriteHeader(http.StatusTeapot)
		}
	})
	ctx := t.Context()

	connected, err := client.ConnectSandbox(ctx, "sbx1")
	require.NoError(t, err)
	require.Equal(t, "envd-token", connected.EnvdAccessToken)

	created, err := client.CreateSandbox(ctx, "omnara-mch-example", createSandboxRequest{
		TemplateID: "base",
		CPUCount:   2,
		MemoryMB:   4096,
		Timeout:    86400,
		AutoPause:  true,
		AutoResume: sandboxAutoResumeConfig{Enabled: true},
		Metadata:   map[string]string{"omnara-machine": "mch_x"},
	})
	require.NoError(t, err)
	require.Equal(t, "sbx1", created)
	found, err := client.FindSandboxes(ctx, map[string]string{"omnara-machine": "mch_x"})
	require.NoError(t, err)
	require.Len(t, found, 2)
	target, ok, err := client.GetSandbox(ctx, "sbx1")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "envd-token", target.EnvdAccessToken)
	_, ok, err = client.GetSandbox(ctx, "gone")
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, client.StartProcess(ctx, target, startProcessRequest{
		Process: processConfig{Cmd: "/bin/sh", Args: []string{"-c", "true"}, Envs: map[string]string{"A": "b"}},
		Tag:     daemonProcessTag,
	}))
	require.Equal(t, daemonProcessTag, startBody.Tag)
	require.False(t, startBody.Stdin)
	require.Equal(t, map[string]string{"A": "b"}, startBody.Process.Envs)

	require.NoError(t, client.DeleteSandbox(ctx, "sbx1"))
	require.NoError(t, client.DeleteSandbox(ctx, "gone"))
}

func TestRESTClientUsesTheSandboxDomainForEnvd(t *testing.T) {
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Host + r.URL.Path {
		case "api.bead.test/v2/sandboxes/sbx1/connect":
			_, _ = w.Write([]byte(`{"sandboxID":"sbx1","domain":"sandbox.region.test","envdAccessToken":"envd-token"}`))
		case "49983-sbx1.sandbox.region.test/process.Process/Start":
			assert.Equal(t, "envd-token", r.Header.Get("X-Access-Token"))
			assert.Empty(t, r.Header.Get("X-API-Key"))
			_, _ = w.Write(append(connectFrame(0, `{"event":{"start":{"pid":42}}}`), commandOutputFrame("omnara-launcher-active\n")...))
		default:
			t.Errorf("unexpected request to %s%s", r.Host, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	})
	target, err := client.ConnectSandbox(t.Context(), "sbx1")
	require.NoError(t, err)
	err = client.StartProcess(t.Context(), target, startProcessRequest{})
	require.NoError(t, err)
}

func TestRESTClientDoesNotRedirectCredentialedRequests(t *testing.T) {
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "redirect.test" {
			t.Errorf("followed redirect to %s", r.Host)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("Location", "https://redirect.test/other")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	ctx := t.Context()
	target := sandbox{SandboxID: "sbx1", Domain: "bead.run", EnvdAccessToken: "envd-token"}
	_, err := client.CreateSandbox(ctx, "example", createSandboxRequest{})
	assert.Equal(t, http.StatusTemporaryRedirect, apiStatusCode(err), "create")
	_, _, err = client.GetSandbox(ctx, target.SandboxID)
	assert.Equal(t, http.StatusTemporaryRedirect, apiStatusCode(err), "get")
	_, err = client.ConnectSandbox(ctx, target.SandboxID)
	assert.Equal(t, http.StatusTemporaryRedirect, apiStatusCode(err), "connect")
	err = client.StartProcess(ctx, target, startProcessRequest{})
	assert.Equal(t, http.StatusTemporaryRedirect, apiStatusCode(err), "process start")
}

func readBody(t *testing.T, r *http.Request) string {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	assert.NoError(t, err)
	return string(body)
}

func TestRESTClientRequiresBeadCommandEndpointAndToken(t *testing.T) {
	client := testRESTClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusTeapot)
	})
	for _, target := range []sandbox{
		{SandboxID: "sbx1", EnvdAccessToken: "envd-token"},
		{SandboxID: "sbx1", Domain: "bead.run"},
		{SandboxID: "sbx1", Domain: "bead.run/route", EnvdAccessToken: "envd-token"},
		{SandboxID: "sbx1", Domain: "bead.run:443", EnvdAccessToken: "envd-token"},
		{SandboxID: "sbx1", Domain: "*.bead.run", EnvdAccessToken: "envd-token"},
		{SandboxID: "sbx1", Domain: strings.Repeat(strings.Repeat("a", 60)+".", 4) + "bead.run", EnvdAccessToken: "envd-token"},
	} {
		err := client.StartProcess(t.Context(), target, startProcessRequest{})
		require.Error(t, err)
	}
}

func TestRESTClientDoesNotExposeErrorBodies(t *testing.T) {
	client := testRESTClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"secret upstream detail"}`))
	})
	_, err := client.CreateSandbox(t.Context(), "example", createSandboxRequest{TemplateID: "claude"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
	require.Equal(t, http.StatusTooManyRequests, apiStatusCode(err))
	delay, ok := providers.RetryAfter(err)
	require.True(t, ok)
	require.Equal(t, "7s", delay.String())
	err = client.StartProcess(t.Context(), sandbox{SandboxID: "sbx1", Domain: "bead.run", EnvdAccessToken: "envd-token"}, startProcessRequest{})
	require.Equal(t, http.StatusTooManyRequests, apiStatusCode(err))
}

func TestReadLauncherConfirmation(t *testing.T) {
	start := connectFrame(0, `{"event":{"start":{"pid":42}}}`)
	confirmed := commandOutputFrame("omnara-launcher-active\n")
	oversized := make([]byte, 5)
	binary.BigEndian.PutUint32(oversized[1:], maxStartFrameBytes+1)
	for _, test := range []struct {
		name   string
		stream []byte
		want   string
	}{
		{name: "confirmed", stream: bytes.Join([][]byte{start, confirmed}, nil)},
		{name: "split confirmation", stream: bytes.Join([][]byte{start, commandOutputFrame("omnara-launcher-"), commandOutputFrame("active\nextra output")}, nil)},
		{name: "shell start only", stream: start, want: "ended before the launcher confirmed"},
		{name: "shell exits", stream: bytes.Join([][]byte{start, connectFrame(0, `{"event":{"end":{"exitCode":1}}}`)}, nil), want: "ended before the launcher confirmed"},
		{name: "unrelated output", stream: bytes.Join([][]byte{start, commandOutputFrame("hello\n"), confirmed}, nil), want: "unexpected launcher output"},
		{name: "end stream first", stream: connectFrame(connectEndStreamFlag, `{"error":{"code":"internal"}}`),
			want: "ended before the launcher confirmed"},
		{name: "eof", stream: nil, want: "ended before the launcher confirmed"},
		{name: "truncated header", stream: start[:3], want: "ended before the launcher confirmed"},
		{name: "truncated payload", stream: start[:len(start)-2], want: "truncated"},
		{name: "oversized", stream: oversized, want: "exceeds"},
		{name: "not json", stream: connectFrame(0, `nope`), want: "decode"},
	} {
		err := readLauncherConfirmation(bytes.NewReader(test.stream))
		if test.want == "" {
			require.NoError(t, err, test.name)
			continue
		}
		require.ErrorContains(t, err, test.want, test.name)
	}
}
