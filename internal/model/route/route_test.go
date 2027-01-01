package route

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/observability/metrics"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

type fakeProtocol struct {
	buildBody      json.RawMessage
	seen           Response
	consumedStream bool
	requestBuilds  int
	streamAccept   string
	streamResponse string
	parseErr       error
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type readErrorBody struct {
	read bool
}

func (b *readErrorBody) Read(p []byte) (int, error) {
	if b.read {
		return 0, io.ErrUnexpectedEOF
	}
	b.read = true
	return copy(p, `{"partial":`), nil
}

func (*readErrorBody) Close() error {
	return nil
}

type closeErrorBody struct {
	io.Reader
}

func (*closeErrorBody) Close() error {
	return errors.New("close response body")
}

func (p *fakeProtocol) APIFormat() modelprotocol.APIFormat {
	return "fake-format"
}

func (p *fakeProtocol) ModelAPIVariant() modelprotocol.APIVariant {
	return "default"
}

func (p *fakeProtocol) BuildPayload(model.PrepareInput) (any, error) {
	p.requestBuilds++
	return p.buildBody, nil
}

func (p *fakeProtocol) ProjectMedia(modelcontext.Bundle) ([]modelcontext.RenderedMedia, model.ImageModels) {
	return nil, model.ImageModels{}
}

func (p *fakeProtocol) ParseResponse(_ context.Context, response Response) (model.Response, error) {
	p.seen = response
	return model.Response{ID: "parsed"}, p.parseErr
}

func (p *fakeProtocol) StreamAccept() string {
	if p.streamAccept != "" {
		return p.streamAccept
	}
	return ServerSentEventsMediaType
}

func (p *fakeProtocol) IsStreamingResponse(contentType string) bool {
	expected := p.streamResponse
	if expected == "" {
		expected = ServerSentEventsMediaType
	}
	return MatchesMediaType(contentType, expected)
}

func (p *fakeProtocol) ConsumeStream(
	_ context.Context,
	body io.Reader,
	_ int,
	_ http.Header,
	_ model.StreamSink,
) (model.Response, error) {
	p.consumedStream = true
	_, _ = io.ReadAll(body)
	return model.Response{ID: "streamed"}, nil
}

func TestClientPrepareDelegatesToProtocol(t *testing.T) {
	protocol := &fakeProtocol{buildBody: json.RawMessage(`{"model":"fake","input":"prepared","stream":true}`)}
	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: "https://example.test", Path: "/respond"},
		Protocol:          protocol,
	}
	prepared, err := client.Prepare(context.Background(), model.PrepareInput{})
	require.NoError(t, err, "prepare")
	var body map[string]any
	require.NoError(t, json.Unmarshal(prepared.Body, &body), "decode prepared body")
	if body["model"] != "fake" || body["input"] != "prepared" || body["stream"] != true {
		t.Fatalf("prepared wire body = %+v, want protocol fields plus stream=true", body)
	}
	require.Equal(t, 1, protocol.requestBuilds, "protocol request builds")
	require.Greater(t, prepared.InputTokenEstimate, 0, "prepared input token estimate")
	require.NotContains(t, string(prepared.Body), "secret-token",
		"prepared provider body must not include auth material: %s", prepared.Body)
}

func TestClientValidatesRequestsBeforeProviderIO(t *testing.T) {
	roundTrips := 0
	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: "https://example.test", Path: "/respond"},
		Auth:              Chain{BearerToken{Token: "secret-token"}, Headers{"X-Provider-Version": "2026-05-10"}},
		Transport: HTTPTransport{Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			roundTrips++
			return nil, errors.New("unexpected provider I/O")
		})}},
		Protocol: &fakeProtocol{buildBody: json.RawMessage(`{"input":"prepared"}`)},
	}
	_, err := client.Prepare(t.Context(), model.PrepareInput{})
	require.NoError(t, err, "prepare")
	require.Zero(t, roundTrips, "preparation reached the provider")

	_, err = client.RespondStream(t.Context(), model.Request{ProviderRequest: json.RawMessage(`{"input":`)})
	require.ErrorAs(t, err, &SetupError{})
	require.ErrorContains(t, err, "not valid JSON")
	require.Zero(t, roundTrips, "malformed request reached the provider")
}

func TestClientPrepareRejectsDeterministicRouteErrors(t *testing.T) {
	tests := []struct {
		name     string
		endpoint Endpoint
		auth     Auth
		body     json.RawMessage
		want     string
		wantKind model.ErrorKind
	}{
		{
			name:     "endpoint",
			endpoint: StaticEndpoint{BaseURL: "api.example.test"},
			want:     "model endpoint URL must use http or https: api.example.test",
			wantKind: model.ErrorKindInvalidRequest,
		},
		{
			name:     "credential",
			endpoint: StaticEndpoint{BaseURL: "https://example.test"},
			auth:     BearerToken{},
			want:     "bearer token is required",
			wantKind: model.ErrorKindAuth,
		},
		{
			name:     "header value",
			endpoint: StaticEndpoint{BaseURL: "https://example.test"},
			auth:     Headers{"X-Test": "bad\nvalue"},
			want:     `invalid value for model route header "X-Test"`,
			wantKind: model.ErrorKindInvalidRequest,
		},
		{
			name:     "request body",
			endpoint: StaticEndpoint{BaseURL: "https://example.test"},
			body:     json.RawMessage(`{"input":`),
			want:     "model protocol built an invalid JSON request",
			wantKind: model.ErrorKindInvalidRequest,
		},
		{
			name:     "duplicate request field",
			endpoint: StaticEndpoint{BaseURL: "https://example.test"},
			body:     json.RawMessage(`{"input":{"text":"first","text":"second"}}`),
			want:     "model protocol built an invalid JSON request",
			wantKind: model.ErrorKindInvalidRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.body
			if len(body) == 0 {
				body = json.RawMessage(`{"input":"x"}`)
			}
			client := Client{Endpoint: tt.endpoint, Auth: tt.auth, Protocol: &fakeProtocol{buildBody: body}}
			_, err := client.Prepare(t.Context(), model.PrepareInput{})
			require.ErrorAs(t, err, &SetupError{})
			providerErr, ok := model.ClassifyError(err)
			require.True(t, ok)
			require.Equal(t, tt.wantKind, providerErr.Kind)
			require.Equal(t, tt.want, providerErr.Message)
			require.NotNil(t, providerErr.Cause)
			require.False(t, model.IsAmbiguousProviderOutcome(err), "preflight error is ambiguous: %v", err)
		})
	}
}

func TestReadSSEEventsAcceptsLargeDataLine(t *testing.T) {
	large := strings.Repeat("x", 5*1024*1024)
	stream := "event: response.completed\n" + "data: " + large + "\n\n"

	var got []SSEEvent
	require.NoError(t, ReadSSEEvents(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
		got = append(got, ev)
		return nil
	}), "read sse events")
	require.Equal(t, 1, len(got), "events")
	if got[0].Event != "response.completed" || got[0].Data != large {
		t.Fatalf("unexpected event: name=%q data_len=%d", got[0].Event, len(got[0].Data))
	}
}

func TestReadSSEEventsDiscardsFinalEventWithoutBlankLine(t *testing.T) {
	stream := "event: message_stop\ndata: {\"ok\":true}"

	var got []SSEEvent
	require.NoError(t, ReadSSEEvents(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
		got = append(got, ev)
		return nil
	}), "read sse events")
	require.Len(t, got, 0, "unterminated SSE event was dispatched")
}

func TestReadSSEEventsDoesNotDispatchEventWithoutData(t *testing.T) {
	stream := "event: keepalive\n\nevent: response.completed\ndata: {\"ok\":true}\n\n"

	var got []SSEEvent
	require.NoError(t, ReadSSEEvents(context.Background(), strings.NewReader(stream), func(ev SSEEvent) error {
		got = append(got, ev)
		return nil
	}), "read sse events")
	if len(got) != 1 || got[0].Event != "response.completed" || got[0].Data != `{"ok":true}` {
		t.Fatalf("dispatched SSE events = %+v, want only the data-bearing event", got)
	}
}

func TestReadAllAndCloseDistinguishesExactLimitFromOverflow(t *testing.T) {
	exact, exceeded, err := ReadAllAndClose(StreamingResponse{Body: io.NopCloser(strings.NewReader("1234"))}, 4)
	if err != nil || exceeded || string(exact) != "1234" {
		t.Fatalf("exact limited body = %q exceeded=%v err=%v", exact, exceeded, err)
	}
	overflow, exceeded, err := ReadAllAndClose(StreamingResponse{Body: io.NopCloser(strings.NewReader("12345"))}, 4)
	if err != nil || !exceeded || string(overflow) != "1234" {
		t.Fatalf("overflow limited body = %q exceeded=%v err=%v", overflow, exceeded, err)
	}
}

func TestClientRespondStreamSendsStoredRequestWithRouteHeaders(t *testing.T) {
	var sentBody map[string]any
	var sentBytes []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/respond" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if r.Header.Get("Authorization") != "Bearer secret-token" || r.Header.Get("X-Provider-Version") != "2026-05-10" {
			t.Errorf("missing route headers: %+v", r.Header)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		if err := json.Unmarshal(body, &sentBody); err != nil {
			t.Errorf("decode sent body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		sentBytes = body
		w.Header().Set("X-Request-ID", "req_route")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	protocol := &fakeProtocol{}
	stored := json.RawMessage(`{"b":2,"a":1,"stream":true}`)
	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: server.URL + "/", Path: "v1/respond"},
		Auth:              Chain{BearerToken{Token: "secret-token"}, Headers{"X-Provider-Version": "2026-05-10"}},
		Transport:         HTTPTransport{Client: server.Client()},
		Protocol:          protocol,
	}
	resp, err := client.RespondStream(context.Background(), model.Request{ProviderRequest: stored})
	require.NoError(t, err, "respond")
	if sentBody["a"] != float64(1) || sentBody["b"] != float64(2) || sentBody["stream"] != true {
		t.Fatalf("sent stream body = %+v, want exact prepared fields", sentBody)
	}
	require.Equal(t, string(stored), string(sentBytes), "sent bytes = %s, want exact prepared bytes %s", sentBytes, stored)
	require.Equal(t, 0, protocol.requestBuilds, "respond rebuilt the provider request")
	if resp.ID != "parsed" || resp.ProviderRequestID != "req_route" ||
		protocol.seen.Header.Get("X-Request-ID") != "req_route" ||
		string(protocol.seen.Body) != `{"ok":true}` {
		t.Fatalf("response was not parsed from transport evidence: resp=%+v seen=%+v", resp, protocol.seen)
	}
}

func TestClientRespondStreamEnrichesProviderErrorsWithRetryDirectives(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After-Ms", "30000.25")
		w.Header().Set("X-Should-Retry", "true")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"retry explicitly"}`))
	}))
	defer server.Close()

	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL},
		Transport: HTTPTransport{Client: server.Client()},
		Protocol: &fakeProtocol{parseErr: model.ProviderError{
			Kind:    model.ErrorKindInvalidRequest,
			Code:    "bad_request",
			Message: "bad request",
		}},
	}
	_, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Retryable == nil || !*providerErr.Retryable ||
		providerErr.RetryAfter == nil || providerErr.RetryAfter.DelayMilliseconds == nil ||
		*providerErr.RetryAfter.DelayMilliseconds != 30001 {
		t.Fatalf("provider retry directives = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestClientRespondStreamDoesNotFollowProviderRedirect(t *testing.T) {
	firstRequests := 0
	redirectedRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first":
			firstRequests++
			w.Header().Set("Location", "/second")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = w.Write([]byte(`{"redirect":true}`))
		case "/second":
			redirectedRequests++
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
	}))
	defer server.Close()

	protocol := &fakeProtocol{}
	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL, Path: "/first"},
		Transport: HTTPTransport{Client: server.Client()},
		Protocol:  protocol,
	}
	_, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	require.NoError(t, err, "respond")
	require.Equal(t, 1, firstRequests, "first provider requests")
	require.Equal(t, 0, redirectedRequests, "redirected provider requests")
	require.Equal(t, http.StatusTemporaryRedirect, protocol.seen.StatusCode, "observed status")
}

func TestClientRespondStreamParsesNonEventStreamResponse(t *testing.T) {
	var sentBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sentBody); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	protocol := &fakeProtocol{}
	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: server.URL},
		Transport:         HTTPTransport{Client: server.Client()},
		Protocol:          protocol,
	}
	resp, err := client.RespondStream(context.Background(),
		model.Request{ProviderRequest: json.RawMessage(`{"input":"x","stream":true}`)})
	require.NoError(t, err, "respond stream")
	require.Equal(t, "parsed", resp.ID, "response id")
	require.False(t, protocol.consumedStream, "non-event-stream response should use ParseResponse, not ConsumeStream")
	require.Equal(t, `{"ok":true}`, string(protocol.seen.Body), "parse response evidence = %+v", protocol.seen)
	require.Equal(t, "application/json", protocol.seen.Header.Get("Content-Type"), "parse response evidence = %+v",
		protocol.seen)
	if sentBody["stream"] != true {
		t.Fatalf("stream request body = %+v, want stream true", sentBody)
	}
}

func TestClientRespondStreamUsesProtocolMediaType(t *testing.T) {
	const (
		acceptMediaType   = "application/vnd.example.eventstream"
		responseMediaType = "application/x-example.eventstream"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != acceptMediaType {
			t.Errorf("Accept = %q, want %q", got, acceptMediaType)
			http.Error(w, "test handler failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", responseMediaType+"; charset=binary")
		_, _ = w.Write([]byte("stream frame"))
	}))
	defer server.Close()

	protocol := &fakeProtocol{streamAccept: acceptMediaType, streamResponse: responseMediaType}
	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL},
		Transport: HTTPTransport{Client: server.Client()},
		Protocol:  protocol,
	}
	response, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x","stream":true}`),
	})
	require.NoError(t, err, "respond custom stream")
	require.True(t, protocol.consumedStream, "custom stream response = %+v", response)
	require.Equal(t, "streamed", response.ID, "custom stream response = %+v", response)
}

func TestClientRespondStreamAppliesResponseLimitAfterDecompression(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		compressed := gzip.NewWriter(w)
		_, _ = compressed.Write([]byte(strings.Repeat("x", 1024)))
		_ = compressed.Close()
	}))
	defer server.Close()

	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL},
		Transport: HTTPTransport{Client: server.Client(), MaxResponseBytes: 64},
		Protocol:  &fakeProtocol{},
	}
	_, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown ||
		providerErr.Code != "provider_response_too_large" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("compressed oversized response = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestClientRespondStreamRejectsOversizedEventStreamResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Repeat("x", 32)))
	}))
	defer server.Close()

	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL},
		Transport: HTTPTransport{Client: server.Client(), MaxResponseBytes: 16},
		Protocol:  &fakeProtocol{},
	}
	_, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindUnknown ||
		providerErr.Code != "provider_response_too_large" || !model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("oversized stream response = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestClientRespondStreamBoundsOversizedProviderErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(strings.Repeat("x", 32)))
	}))
	defer server.Close()

	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL},
		Transport: HTTPTransport{Client: server.Client(), MaxErrorResponseBytes: 16},
		Protocol:  &fakeProtocol{},
	}
	_, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindRateLimit ||
		providerErr.Code != "provider_error_body_too_large" ||
		providerErr.RetryAfter == nil || providerErr.RetryAfter.DeltaSeconds == nil ||
		*providerErr.RetryAfter.DeltaSeconds != 17 || model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("oversized error response = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestClientRespondStreamKeepsOversizedTransientHTTPErrorRetryable(t *testing.T) {
	for _, statusCode := range []int{http.StatusRequestTimeout, http.StatusConflict} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(statusCode)
				_, _ = w.Write([]byte(strings.Repeat("x", 32)))
			}))
			defer server.Close()

			client := Client{
				Endpoint:  StaticEndpoint{BaseURL: server.URL},
				Transport: HTTPTransport{Client: server.Client(), MaxErrorResponseBytes: 16},
				Protocol:  &fakeProtocol{},
			}
			_, err := client.RespondStream(context.Background(), model.Request{
				ProviderRequest: json.RawMessage(`{"input":"x"}`),
			})
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Kind != model.ErrorKindTransient ||
				providerErr.RetryAfter == nil || providerErr.RetryAfter.DeltaSeconds == nil ||
				*providerErr.RetryAfter.DeltaSeconds != 17 || model.IsAmbiguousProviderOutcome(err) {
				t.Fatalf("oversized transient response = %+v ok=%v err=%v", providerErr, ok, err)
			}
		})
	}
}

func TestClientRespondStreamParsesCompleteErrorJSONFromBoundedPrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"slow down"}` + strings.Repeat(" ", 32)))
	}))
	defer server.Close()

	parsedErr := model.ProviderError{
		Kind:       model.ErrorKindRateLimit,
		StatusCode: http.StatusTooManyRequests,
		Code:       "parsed_prefix",
		Message:    "slow down",
	}
	client := Client{
		Endpoint:  StaticEndpoint{BaseURL: server.URL},
		Transport: HTTPTransport{Client: server.Client(), MaxErrorResponseBytes: 24},
		Protocol:  &fakeProtocol{parseErr: parsedErr},
	}
	_, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Code != "parsed_prefix" || model.IsAmbiguousProviderOutcome(err) {
		t.Fatalf("bounded parsed error prefix = %+v ok=%v err=%v", providerErr, ok, err)
	}
}

func TestClientRespondStreamLabelsHTTPMetricsWithObservedClientPathLabel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	metricSet := metrics.New()
	recorder := metrics.NewHTTPClientRecorder(metricSet, metrics.SubsystemHTTPClient)
	httpClient := metrics.NewObservedHTTPClient(server.Client(), recorder, metrics.WithHTTPClientPathLabel("/v1/respond"))

	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: server.URL, Path: "/actual/provider/path"},
		Transport:         HTTPTransport{Client: httpClient},
		Protocol:          &fakeProtocol{},
	}
	body := json.RawMessage(`{"input":"x"}`)
	_, err := client.RespondStream(context.Background(), model.Request{ProviderRequest: body})
	require.NoError(t, err, "respond")

	req := httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil)
	resp := httptest.NewRecorder()
	metricSet.Handler().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, "scrape status")
	host := strings.TrimPrefix(server.URL, "http://")
	want := `omnara_http_client_requests_total{code="200",error_kind="none",host="` +
		host +
		`",method="POST",path="/v1/respond",result="success"} 1`
	require.Contains(t, resp.Body.String(), want, "metrics missing")
	require.NotContains(t, resp.Body.String(), "/actual/provider/path", "raw provider path leaked into metrics")
}

func TestClientRespondStreamClassifiesAuthSetupErrorWithoutTransportAmbiguity(t *testing.T) {
	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: "https://example.test"},
		Auth:              BearerToken{},
		Protocol:          &fakeProtocol{},
	}
	_, err := client.RespondStream(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.Error(t, err, "expected direct auth setup error")
	require.Equal(t, "bearer token is required", err.Error(), "expected direct auth setup error")
	providerErr, ok := model.ClassifyError(err)
	require.True(t, ok, "auth setup error classification = %+v", providerErr)
	require.Equal(t, model.ErrorKindAuth, providerErr.Kind, "auth setup error classification = %+v", providerErr)
	require.False(t, model.IsAmbiguousProviderOutcome(err), "auth setup error is ambiguous: %v", err)
}

func TestClientRespondStreamClassifiesEndpointSetupErrorWithoutTransportAmbiguity(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		path    string
	}{
		{name: "missing scheme with path", baseURL: "api.openai.com/v1", path: "/respond"},
		{name: "unsupported scheme with path", baseURL: "ftp://example.test", path: "/respond"},
		{name: "missing scheme without path", baseURL: "api.openai.com/v1"},
		{name: "missing host without path", baseURL: "https://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := Client{
				ProviderModelSlug: "m",
				Endpoint:          StaticEndpoint{BaseURL: tt.baseURL, Path: tt.path},
				Protocol:          &fakeProtocol{},
			}
			_, err := client.RespondStream(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
			require.Error(t, err, "expected endpoint setup error")
			require.Contains(t, err.Error(), "model endpoint URL", "expected endpoint setup error")
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Kind != model.ErrorKindInvalidRequest {
				t.Fatalf("endpoint setup error classification = %+v ok=%v", providerErr, ok)
			}
			require.False(t, model.IsAmbiguousProviderOutcome(err), "endpoint setup error is ambiguous: %v", err)
		})
	}
}

func TestClientRespondStreamClassifiesNetworkSendFailureAsTransient(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "listen")
	addr := listener.Addr().String()
	require.NoError(t, listener.Close(), "close listener")
	endpoint := "http://" + addr + "/respond"
	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: "http://" + addr, Path: "/respond"},
		Protocol:          &fakeProtocol{},
	}
	_, err = client.RespondStream(context.Background(), model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	providerErr, ok := model.ClassifyError(err)
	if !ok || providerErr.Kind != model.ErrorKindTransient || providerErr.Source != endpoint {
		t.Fatalf("expected transient provider error for network send failure, got %+v ok=%v err=%v", providerErr, ok, err)
	}
	require.True(t, model.IsAmbiguousProviderOutcome(err), "network send failure = %T %v, want ambiguous outcome", err,
		err)
}

func TestClientRespondStreamPreservesCanceledContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	client := Client{
		ProviderModelSlug: "m",
		Endpoint:          StaticEndpoint{BaseURL: server.URL, Path: "/respond"},
		Transport:         HTTPTransport{Client: server.Client()},
		Protocol:          &fakeProtocol{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.RespondStream(ctx, model.Request{ProviderRequest: json.RawMessage(`{"input":"x"}`)})
	require.ErrorIs(t, err, context.Canceled, "respond error = %v, want context.Canceled", err)
	require.True(t, model.IsAmbiguousProviderOutcome(err), "canceled request = %T %v, want ambiguous outcome", err, err)
	if providerErr, ok := model.ClassifyError(err); !ok || providerErr.Kind != model.ErrorKindTransient {
		t.Fatalf("canceled request classification = %+v ok=%v", providerErr, ok)
	}
}

func TestClientRespondStreamClassifiesUnreadableErrorBodyFromHTTPStatus(t *testing.T) {
	tests := []struct {
		statusCode int
		wantKind   model.ErrorKind
	}{
		{statusCode: http.StatusBadRequest, wantKind: model.ErrorKindInvalidRequest},
		{statusCode: http.StatusUnauthorized, wantKind: model.ErrorKindAuth},
		{statusCode: http.StatusTooManyRequests, wantKind: model.ErrorKindRateLimit},
		{statusCode: http.StatusServiceUnavailable, wantKind: model.ErrorKindProviderUnavailable},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.statusCode), func(t *testing.T) {
			roundTrips := 0
			client := Client{
				Endpoint: StaticEndpoint{BaseURL: "https://example.test", Path: "/respond"},
				Transport: HTTPTransport{Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					roundTrips++
					return &http.Response{
						StatusCode: tt.statusCode,
						Header: http.Header{
							"X-Request-Id":   []string{"req_read"},
							"Retry-After":    []string{"23"},
							"X-Should-Retry": []string{"false"},
						},
						Body: &readErrorBody{},
					}, nil
				})}},
				Protocol: &fakeProtocol{},
			}
			_, err := client.RespondStream(context.Background(), model.Request{
				ProviderRequest: json.RawMessage(`{"input":"x"}`),
			})
			providerErr, ok := model.ClassifyError(err)
			if !ok || providerErr.Kind != tt.wantKind || providerErr.StatusCode != tt.statusCode ||
				providerErr.Code != "provider_error_body_read_failed" ||
				providerErr.RequestID != "req_read" || providerErr.RetryAfter == nil ||
				providerErr.RetryAfter.DeltaSeconds == nil ||
				*providerErr.RetryAfter.DeltaSeconds != 23 || providerErr.Retryable == nil ||
				*providerErr.Retryable {
				t.Fatalf("body read provider evidence = %+v ok=%v err=%v", providerErr, ok, err)
			}
			require.False(t, model.IsAmbiguousProviderOutcome(err), "known HTTP error status became ambiguous: %v", err)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF, "body read cause was lost: %v", err)
			require.Equal(t, 1, roundTrips, "provider round trips")
		})
	}
}

func TestClientRespondStreamParsesFullyReadBodyDespiteCloseError(t *testing.T) {
	protocol := &fakeProtocol{}
	client := Client{
		Endpoint: StaticEndpoint{BaseURL: "https://example.test", Path: "/respond"},
		Transport: HTTPTransport{Client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       &closeErrorBody{Reader: strings.NewReader(`{"ok":true}`)},
			}, nil
		})}},
		Protocol: protocol,
	}
	resp, err := client.RespondStream(context.Background(), model.Request{
		ProviderRequest: json.RawMessage(`{"input":"x"}`),
	})
	require.NoError(t, err, "fully read response")
	require.Equal(t, "parsed", resp.ID, "parsed response = %+v seen=%+v", resp, protocol.seen)
	require.Equal(t, `{"ok":true}`, string(protocol.seen.Body), "parsed response = %+v seen=%+v", resp, protocol.seen)
}

type keyTestProtocol struct {
	fakeProtocol
}

func (p *keyTestProtocol) ParseResponse(_ context.Context, response Response) (model.Response, error) {
	if response.StatusCode < http.StatusBadRequest {
		return model.Response{ID: "parsed"}, nil
	}
	providerErr := model.ProviderError{
		Kind:       model.ErrorKindFromHTTPStatus(response.StatusCode),
		StatusCode: response.StatusCode,
		Message:    string(response.Body),
	}
	fields := strings.Fields(string(response.Body))
	for i, field := range fields {
		switch {
		case field == "replay":
			providerErr.Kind = model.ErrorKindReplayRejected
		case strings.HasPrefix(field, "code="):
			providerErr.Code = strings.TrimPrefix(field, "code=")
		case field == "afford" && i+1 < len(fields):
			affordable, err := strconv.Atoi(fields[i+1])
			if err != nil {
				return model.Response{}, err
			}
			providerErr.AffordableOutputTokens = &affordable
		}
	}
	return model.Response{}, providerErr
}

func (p *keyTestProtocol) ConsumeStream(
	ctx context.Context,
	body io.Reader,
	_ int,
	_ http.Header,
	sink model.StreamSink,
) (model.Response, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return model.Response{}, err
	}
	emit := model.NewStreamEmitter(sink)
	fields := strings.Fields(string(data))
	if slices.Contains(fields, "output") {
		emit.TextDelta(ctx, 0, "partial")
	}
	var partial model.Response
	if index := slices.Index(fields, "cost"); index >= 0 {
		partial.ProviderReportedCostUSD = modelenvelope.ProviderReportedCostUSD(fields[index+1])
	}
	if slices.Contains(fields, "tokens") {
		partial.Usage = model.Usage{
			InputTokens: modelenvelope.Reported(17), OutputTokens: modelenvelope.Reported(3),
			Incomplete: slices.Contains(fields, "partial"),
		}
	}
	if slices.Contains(fields, "reasoning") {
		partial.Usage.ReasoningTokens = modelenvelope.Reported(37)
	}
	if index := slices.Index(fields, "refuse"); index >= 0 {
		emit.Error(ctx, "refused "+fields[index+1])
		return partial, model.ProviderError{
			Kind:       model.ErrorKindBillingAccount,
			StatusCode: http.StatusPaymentRequired,
			Message:    "refused " + fields[index+1],
		}
	}
	return model.Response{ID: "streamed"}, nil
}

type keyResponse struct {
	status      int
	body        string
	shouldRetry string
}

type recordedEvents []model.StreamEvent

func (r *recordedEvents) Emit(_ context.Context, event model.StreamEvent) {
	*r = append(*r, event)
}

var errClearFailed = errors.New("clear generation failed")

type failingAuth struct{}

func (failingAuth) Apply(*http.Request) error {
	return errors.New("credential unavailable")
}

func TestClientRespondStreamTriesCredentialsInOrder(t *testing.T) {
	refused := func(status int, key string) keyResponse {
		return keyResponse{status: status, body: "refused " + key}
	}
	for _, tc := range []struct {
		name           string
		responses      map[string]keyResponse
		credentials    []Auth
		resends        bool
		callClosed     bool
		clearErr       error
		wantSent       []string
		wantClears     int
		wantError      model.ErrorKind
		wantMessage    string
		wantEvents     []model.StreamEventKind
		wantErr        error
		wantAffordable int
		wantLogged     map[string]any
	}{
		{
			name:       "rejected key falls back",
			responses:  map[string]keyResponse{"k1": refused(http.StatusUnauthorized, "k1")},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
			wantLogged: map[string]any{
				"level": "warn", "model_call.agent_turn.outcome": "success",
				"model_call.agent_turn.status_code":               float64(http.StatusOK),
				"model_call.agent_turn.credentials.0.status_code": float64(http.StatusUnauthorized),
				"model_call.agent_turn.credentials.0.error_kind":  "auth",
				"model_call.agent_turn.credentials.1.outcome":     "success",
			},
		},
		{
			name:       "empty balance falls back",
			responses:  map[string]keyResponse{"k1": refused(http.StatusPaymentRequired, "k1")},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name: "missing model access falls back",
			responses: map[string]keyResponse{
				"k1": {status: http.StatusNotFound, body: "refused k1 code=model_not_found"},
			},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name: "other not found errors do not change keys",
			responses: map[string]keyResponse{
				"k1": {status: http.StatusNotFound, body: "refused k1 code=image_not_found"},
			},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindInvalidRequest,
			wantMessage: "refused k1 code=image_not_found",
		},
		{
			name:        "replay rejection does not change keys",
			responses:   map[string]keyResponse{"k1": {status: http.StatusBadRequest, body: "replay k1"}},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindReplayRejected,
			wantMessage: "replay k1",
		},
		{
			name:        "a refusal without fallbacks keeps its generation",
			responses:   map[string]keyResponse{"k1": refused(http.StatusUnauthorized, "k1")},
			credentials: []Auth{BearerToken{Token: "k1"}},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindAuth,
			wantMessage: "refused k1",
		},
		{
			name:        "rate limit stays on the key",
			responses:   map[string]keyResponse{"k1": refused(http.StatusTooManyRequests, "k1")},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindRateLimit,
			wantMessage: "refused k1",
			wantLogged: map[string]any{
				"model_call.agent_turn.status_code":               float64(http.StatusTooManyRequests),
				"model_call.agent_turn.credentials.0.status_code": float64(http.StatusTooManyRequests),
				"model_call.agent_turn.credentials.1.outcome":     nil,
			},
		},
		{
			name: "refusal the provider marks retryable stays on the key",
			responses: map[string]keyResponse{
				"k1": {status: http.StatusPaymentRequired, body: "refused k1", shouldRetry: "true"},
			},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
		},
		{
			name:           "affordable credit stays on the key for a smaller resend",
			responses:      map[string]keyResponse{"k1": {status: http.StatusPaymentRequired, body: "k1 afford 9000"}},
			resends:        true,
			wantSent:       []string{"k1"},
			wantError:      model.ErrorKindBillingAccount,
			wantMessage:    "k1 afford 9000",
			wantAffordable: 9000,
		},
		{
			name:       "affordable credit falls back without a smaller resend",
			responses:  map[string]keyResponse{"k1": {status: http.StatusPaymentRequired, body: "k1 afford 9000"}},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name:       "credit below the minimum output falls back",
			responses:  map[string]keyResponse{"k1": {status: http.StatusPaymentRequired, body: "k1 afford 100"}},
			resends:    true,
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name: "main key refusal is returned when every key refuses",
			responses: map[string]keyResponse{
				"k1": refused(http.StatusPaymentRequired, "k1"),
				"k2": refused(http.StatusForbidden, "k2"),
				"k3": refused(http.StatusUnauthorized, "k3"),
			},
			wantSent:    []string{"k1", "k2", "k3"},
			wantClears:  3,
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
			wantLogged: map[string]any{
				"level": "warn", "model_call.agent_turn.error_kind": "billing_account",
				"model_call.agent_turn.status_code":               float64(http.StatusPaymentRequired),
				"model_call.agent_turn.credentials.0.status_code": float64(http.StatusPaymentRequired),
				"model_call.agent_turn.credentials.1.status_code": float64(http.StatusForbidden),
				"model_call.agent_turn.credentials.2.status_code": float64(http.StatusUnauthorized),
			},
		},
		{
			name:        "provider failure does not change keys",
			responses:   map[string]keyResponse{"k1": refused(http.StatusInternalServerError, "k1")},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindProviderUnavailable,
			wantMessage: "refused k1",
		},
		{
			name:        "invalid request does not change keys",
			responses:   map[string]keyResponse{"k1": refused(http.StatusBadRequest, "k1")},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindInvalidRequest,
			wantMessage: "refused k1",
		},
		{
			name:       "refusal inside a stream before output falls back",
			responses:  map[string]keyResponse{"k1": {status: http.StatusOK, body: "refuse k1"}},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name:        "refusal inside a stream after output does not change keys",
			responses:   map[string]keyResponse{"k1": {status: http.StatusOK, body: "output refuse k1"}},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
			wantEvents:  []model.StreamEventKind{model.StreamEventTextDelta, model.StreamEventError},
		},
		{
			name:        "refusal inside a stream the provider billed does not change keys",
			responses:   map[string]keyResponse{"k1": {status: http.StatusOK, body: "cost 0.02 refuse k1"}},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
			wantEvents:  []model.StreamEventKind{model.StreamEventError},
		},
		{
			name:        "refusal inside a stream with complete usage does not change keys",
			responses:   map[string]keyResponse{"k1": {status: http.StatusOK, body: "tokens refuse k1"}},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
			wantEvents:  []model.StreamEventKind{model.StreamEventError},
		},
		{
			name:        "refusal with only final reasoning tokens does not change keys",
			responses:   map[string]keyResponse{"k1": {status: http.StatusOK, body: "reasoning refuse k1"}},
			wantSent:    []string{"k1"},
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
			wantEvents:  []model.StreamEventKind{model.StreamEventError},
		},
		{
			name:       "refusal inside a stream with partial usage falls back",
			responses:  map[string]keyResponse{"k1": {status: http.StatusOK, body: "partial tokens refuse k1"}},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name:       "refusal inside a stream reporting zero cost falls back",
			responses:  map[string]keyResponse{"k1": {status: http.StatusOK, body: "cost 0 refuse k1"}},
			wantSent:   []string{"k1", "k2"},
			wantClears: 1,
		},
		{
			name: "main key stream refusal is returned with only its own errors",
			responses: map[string]keyResponse{
				"k1": {status: http.StatusOK, body: "refuse k1"},
				"k2": refused(http.StatusUnauthorized, "k2"),
				"k3": {status: http.StatusOK, body: "refuse k3"},
			},
			wantSent:    []string{"k1", "k2", "k3"},
			wantClears:  3,
			wantError:   model.ErrorKindBillingAccount,
			wantMessage: "refused k1",
			wantEvents:  []model.StreamEventKind{model.StreamEventError},
		},
		{
			name: "returned refusal keeps only its own stream errors",
			responses: map[string]keyResponse{
				"k1": refused(http.StatusUnauthorized, "k1"),
				"k2": {status: http.StatusOK, body: "refuse k2"},
				"k3": refused(http.StatusTooManyRequests, "k3"),
			},
			wantSent:    []string{"k1", "k2", "k3"},
			wantClears:  2,
			wantError:   model.ErrorKindRateLimit,
			wantMessage: "refused k3",
		},
		{
			name:        "credential that cannot be applied is skipped",
			credentials: []Auth{failingAuth{}, BearerToken{Token: "k2"}},
			wantSent:    []string{"k2"},
			wantClears:  1,
			wantLogged: map[string]any{
				"level": "warn", "model_call.agent_turn.outcome": "success",
				"model_call.agent_turn.credentials.0.error_kind": "auth",
				"model_call.agent_turn.credentials.1.outcome":    "success",
			},
		},
		{
			name:     "main key that serves logs only its own result",
			wantSent: []string{"k1"},
			wantLogged: map[string]any{
				"level": "info", "model_call.agent_turn.credentials.0.outcome": "success",
				"model_call.agent_turn.credentials.1.outcome": nil,
			},
		},
		{
			name:        "middle key that cannot sign is logged before the last key serves",
			credentials: []Auth{BearerToken{Token: "k1"}, failingAuth{}, BearerToken{Token: "k3"}},
			responses:   map[string]keyResponse{"k1": refused(http.StatusUnauthorized, "k1")},
			wantSent:    []string{"k1", "k3"},
			wantClears:  2,
			wantLogged: map[string]any{
				"level": "warn", "model_call.agent_turn.outcome": "success",
				"model_call.agent_turn.credentials.0.status_code": float64(http.StatusUnauthorized),
				"model_call.agent_turn.credentials.1.error_kind":  "auth",
				"model_call.agent_turn.credentials.1.status_code": nil,
				"model_call.agent_turn.credentials.2.outcome":     "success",
			},
		},
		{
			name:        "first and last keys that cannot sign are logged around a refusal",
			credentials: []Auth{failingAuth{}, BearerToken{Token: "k2"}, failingAuth{}},
			responses:   map[string]keyResponse{"k2": refused(http.StatusForbidden, "k2")},
			wantSent:    []string{"k2"},
			wantClears:  3,
			wantError:   model.ErrorKindAuth,
			wantMessage: "credential unavailable",
			wantLogged: map[string]any{
				"level": "warn", "model_call.agent_turn.error_kind": "auth", "model_call.agent_turn.status_code": nil,
				"model_call.agent_turn.credentials.0.error_kind":  "auth",
				"model_call.agent_turn.credentials.1.status_code": float64(http.StatusForbidden),
				"model_call.agent_turn.credentials.2.error_kind":  "auth",
				"model_call.agent_turn.credentials.2.status_code": nil,
			},
		},
		{
			name:        "main key that cannot sign is returned when the backup refuses",
			credentials: []Auth{failingAuth{}, BearerToken{Token: "k2"}},
			responses:   map[string]keyResponse{"k2": refused(http.StatusPaymentRequired, "k2")},
			wantSent:    []string{"k2"},
			wantClears:  2,
			wantError:   model.ErrorKindAuth,
			wantMessage: "credential unavailable",
			wantLogged: map[string]any{
				"model_call.agent_turn.error_kind": "auth", "model_call.agent_turn.status_code": nil,
				"model_call.agent_turn.credentials.0.error_kind":  "auth",
				"model_call.agent_turn.credentials.1.status_code": float64(http.StatusPaymentRequired),
			},
		},
		{
			name:        "closed call stops before the next key",
			responses:   map[string]keyResponse{"k1": refused(http.StatusUnauthorized, "k1")},
			callClosed:  true,
			wantSent:    []string{"k1"},
			wantClears:  1,
			wantError:   model.ErrorKindAuth,
			wantMessage: "refused k1",
		},
		{
			name:       "failed clear stops with the clear error",
			responses:  map[string]keyResponse{"k1": {status: http.StatusOK, body: "refuse k1"}},
			clearErr:   errClearFailed,
			wantSent:   []string{"k1"},
			wantClears: 1,
			wantEvents: []model.StreamEventKind{model.StreamEventError},
			wantErr:    errClearFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				sent = append(sent, key+":"+r.Header.Get("Anthropic-Version"))
				response, ok := tc.responses[key]
				if !ok {
					response = keyResponse{status: http.StatusOK}
				}
				if response.shouldRetry != "" {
					w.Header().Set("X-Should-Retry", response.shouldRetry)
				}
				if response.status == http.StatusOK {
					w.Header().Set("Content-Type", ServerSentEventsMediaType)
				}
				w.WriteHeader(response.status)
				_, _ = w.Write([]byte(response.body))
			}))
			defer server.Close()

			credentials := tc.credentials
			if credentials == nil {
				credentials = []Auth{BearerToken{Token: "k1"}, BearerToken{Token: "k2"}, BearerToken{Token: "k3"}}
			}
			client := Client{
				Endpoint:    StaticEndpoint{BaseURL: server.URL},
				Auth:        Headers{"Anthropic-Version": "2023-06-01"},
				Credentials: credentials,
				Transport:   HTTPTransport{Client: server.Client()},
				Protocol:    &keyTestProtocol{},
			}
			var events recordedEvents
			clears := 0
			var logs bytes.Buffer
			ctx := log.WithLogger(t.Context(), slog.New(log.NewJSONHandler(&logs, nil)))
			ctx, event := log.Start(model.WithCallScope(ctx, model.CallScope{Purpose: model.CallPurposeAgentTurn}), "test.call")
			response, err := client.RespondStream(ctx, model.Request{
				ProviderRequest: json.RawMessage(`{}`),
				DeltaSink:       &events,
				ClearGenerationID: func(context.Context) (bool, error) {
					clears++
					return !tc.callClosed, tc.clearErr
				},
				ResendsWithAffordableOutput: tc.resends,
			})
			event.Done(ctx)
			var logged map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &logged), "wide event")
			for field, want := range tc.wantLogged {
				require.Equal(t, want, logged[field], field)
			}
			want := make([]string, len(tc.wantSent))
			for i, key := range tc.wantSent {
				want[i] = key + ":2023-06-01"
			}
			require.Equal(t, want, sent)
			require.Equal(t, tc.wantClears, clears, "generation clears")
			kinds := make([]model.StreamEventKind, len(events))
			for i, event := range events {
				kinds[i] = event.Kind
			}
			if len(tc.wantEvents) == 0 {
				require.Empty(t, kinds, "stream events")
			} else {
				require.Equal(t, tc.wantEvents, kinds, "stream events")
			}
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			if tc.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, "streamed", response.ID)
				return
			}
			providerErr, ok := model.ClassifyError(err)
			require.True(t, ok, "error = %v", err)
			require.Equal(t, tc.wantError, providerErr.Kind)
			require.Equal(t, tc.wantMessage, providerErr.Message)
			if tc.wantAffordable == 0 {
				require.Nil(t, providerErr.AffordableOutputTokens)
			} else {
				require.Equal(t, new(tc.wantAffordable), providerErr.AffordableOutputTokens)
			}
		})
	}
}

func TestClientPrepareValidatesWithFirstUsableCredential(t *testing.T) {
	for _, tc := range []struct {
		name        string
		credentials []Auth
		wantErr     string
	}{
		{name: "first credential", credentials: []Auth{BearerToken{Token: "k1"}, failingAuth{}}},
		{name: "unavailable primary", credentials: []Auth{failingAuth{}, BearerToken{Token: "k2"}}},
		{
			name:        "no credential is available",
			credentials: []Auth{failingAuth{}, failingAuth{}},
			wantErr:     "credential unavailable",
		},
		{
			name:        "malformed primary",
			credentials: []Auth{BearerToken{Token: "k1\n"}, BearerToken{Token: "k2"}},
			wantErr:     "invalid value for model route header",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{
				Endpoint:    StaticEndpoint{BaseURL: "https://example.test"},
				Credentials: tc.credentials,
				Protocol:    &fakeProtocol{buildBody: json.RawMessage(`{}`)},
			}
			_, err := client.Prepare(t.Context(), model.PrepareInput{})
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

type cancelingAuth struct {
	cancel context.CancelFunc
}

func (a cancelingAuth) Apply(*http.Request) error {
	a.cancel()
	return context.Canceled
}

type recordingAuth struct {
	applied *bool
}

func (a recordingAuth) Apply(*http.Request) error {
	*a.applied = true
	return nil
}

func TestClientStopsTryingCredentialsOnceTheCallIsCanceled(t *testing.T) {
	for _, tc := range []struct {
		name          string
		prepare       bool
		cancelOnClear bool
	}{
		{name: "send canceled while the next key signs"},
		{name: "send canceled while clearing the generation", cancelOnClear: true},
		{name: "prepare canceled while the next key signs", prepare: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			nextApplied := false
			credentials := []Auth{failingAuth{}, cancelingAuth{cancel: cancel}, recordingAuth{applied: &nextApplied}}
			if tc.cancelOnClear {
				credentials = []Auth{failingAuth{}, recordingAuth{applied: &nextApplied}}
			}
			client := Client{
				Endpoint:    StaticEndpoint{BaseURL: "https://example.test"},
				Credentials: credentials,
				Protocol:    &fakeProtocol{buildBody: json.RawMessage(`{}`)},
			}
			var err error
			if tc.prepare {
				_, err = client.Prepare(ctx, model.PrepareInput{})
			} else {
				_, err = client.RespondStream(ctx, model.Request{
					ProviderRequest: json.RawMessage(`{}`),
					ClearGenerationID: func(context.Context) (bool, error) {
						if tc.cancelOnClear {
							cancel()
						}
						return true, nil
					},
				})
			}
			require.ErrorIs(t, err, context.Canceled)
			require.False(t, nextApplied, "a canceled call does not try the next credential")
		})
	}
}
