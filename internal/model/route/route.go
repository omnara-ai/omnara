package route

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/providererrors"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/observability/metrics"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/oauth2"
)

type Protocol interface {
	APIFormat() modelprotocol.APIFormat
	ModelAPIVariant() modelprotocol.APIVariant
	BuildPayload(model.PrepareInput) (any, error)
	ProjectMedia(modelcontext.Bundle) ([]modelcontext.RenderedMedia, model.ImageModels)
	ParseResponse(context.Context, Response) (model.Response, error)
}

type StreamProtocol interface {
	StreamAccept() string
	IsStreamingResponse(contentType string) bool
	ConsumeStream(
		ctx context.Context,
		body io.Reader,
		statusCode int,
		header http.Header,
		sink model.StreamSink,
	) (model.Response, error)
}

type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

type Endpoint interface {
	URL() (string, error)
}

type StaticEndpoint struct {
	BaseURL        string
	DefaultBaseURL string
	Path           string
}

func (e StaticEndpoint) ResolvedBaseURL() string {
	baseURL := strings.TrimRight(e.BaseURL, "/")
	if baseURL == "" {
		return strings.TrimRight(e.DefaultBaseURL, "/")
	}
	return baseURL
}

func (e StaticEndpoint) URL() (string, error) {
	baseURL := e.ResolvedBaseURL()
	if baseURL == "" {
		return "", SetupError{Err: errors.New("model endpoint base URL is required")}
	}
	endpoint := baseURL
	if e.Path != "" {
		path := e.Path
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		endpoint += path
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", SetupError{Err: fmt.Errorf("model endpoint URL is invalid: %w", err)}
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", SetupError{Err: fmt.Errorf("model endpoint URL must use http or https: %s", endpoint)}
	}
	if parsed.Host == "" {
		return "", SetupError{Err: fmt.Errorf("model endpoint URL must include a host: %s", endpoint)}
	}
	return endpoint, nil
}

// Auth implementations must tolerate Apply running during validation and again before sending.
type Auth interface {
	Apply(*http.Request) error
}

type BearerToken struct {
	Token string
}

func (a BearerToken) Apply(req *http.Request) error {
	if a.Token == "" {
		return errors.New("bearer token is required")
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	return nil
}

type HeaderAuth struct {
	Header string
	Value  string
}

func (a HeaderAuth) Apply(req *http.Request) error {
	if a.Header == "" {
		return errors.New("auth header name is required")
	}
	if a.Value == "" {
		return fmt.Errorf("%s is required", a.Header)
	}
	req.Header.Set(a.Header, a.Value)
	return nil
}

// TokenSourceAuth attaches an OAuth2 bearer access token fetched from TokenSource
// (for example, Google Application Default Credentials) along with optional headers
// such as x-goog-user-project.
type TokenSourceAuth struct {
	TokenSource oauth2.TokenSource
	Headers     map[string]string
}

func (a TokenSourceAuth) Apply(req *http.Request) error {
	if a.TokenSource == nil {
		return errors.New("oauth2 token source is required")
	}
	token, err := a.TokenSource.Token()
	if err != nil {
		return fmt.Errorf("fetch oauth2 access token: %w", err)
	}
	accessToken := strings.TrimSpace(token.AccessToken)
	if accessToken == "" {
		return errors.New("oauth2 access token is empty")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	for key, value := range a.Headers {
		if key != "" && value != "" {
			req.Header.Set(key, value)
		}
	}
	return nil
}

type Headers map[string]string

func (h Headers) Apply(req *http.Request) error {
	for key, value := range h {
		if key == "" {
			return errors.New("header name is required")
		}
		req.Header.Set(key, value)
	}
	return nil
}

type Chain []Auth

func (c Chain) Apply(req *http.Request) error {
	for _, auth := range c {
		if auth == nil {
			continue
		}
		if err := auth.Apply(req); err != nil {
			return err
		}
	}
	return nil
}

func CredentialAuths(shared Auth, credentials []Auth) []Auth {
	if len(credentials) == 0 {
		return []Auth{shared}
	}
	auths := make([]Auth, len(credentials))
	for i, credential := range credentials {
		auths[i] = Chain{shared, credential}
	}
	return auths
}

type heldErrorSink struct {
	next   model.StreamSink
	output bool
	errors []model.StreamEvent
}

func (s *heldErrorSink) Emit(ctx context.Context, event model.StreamEvent) {
	if event.Kind == model.StreamEventError {
		s.errors = append(s.errors, event)
		return
	}
	s.output = true
	if s.next != nil {
		s.next.Emit(ctx, event)
	}
}

type credentialAttempt struct {
	response model.Response
	err      error
	sink     *heldErrorSink
	record   *logent.ModelCallRecord
}

func (a credentialAttempt) releaseErrors(ctx context.Context) {
	if a.sink.next != nil {
		for _, event := range a.sink.errors {
			a.sink.next.Emit(ctx, event)
		}
	}
}

func (a credentialAttempt) result(ctx context.Context) (model.Response, error) {
	a.releaseErrors(ctx)
	return a.response, a.err
}

func (a credentialAttempt) final() bool {
	return a.sink.output || a.response.Billed()
}

func (a credentialAttempt) refused(resendsAffordable bool) bool {
	if a.err == nil || a.final() || model.IsAmbiguousProviderOutcome(a.err) {
		return false
	}
	if errors.As(a.err, &SetupError{}) {
		return credentialUnavailable(a.err)
	}
	providerErr, ok := model.ClassifyError(a.err)
	if !ok || providerErr.Retryable != nil && *providerErr.Retryable {
		return false
	}
	if _, affordable := model.AffordableOutputTokens(a.err); affordable && resendsAffordable {
		return false
	}
	switch providerErr.Kind {
	case model.ErrorKindAuth, model.ErrorKindBillingAccount:
		return true
	default:
		return providerErr.Code == providererrors.ModelNotFoundCode
	}
}

func credentialUnavailable(err error) bool {
	setupErr := SetupError{}
	return errors.As(err, &setupErr) && setupErr.Kind == model.ErrorKindAuth
}

type HTTPTransport struct {
	Client                *http.Client
	IdleTimeout           time.Duration
	Method                string
	MaxResponseBytes      int64
	MaxErrorResponseBytes int64
}

const (
	defaultProviderRequestTimeout = time.Hour
	defaultProviderIdleTimeout    = 5 * time.Minute

	defaultMaxProviderResponseBytes      int64 = 64 * 1024 * 1024
	defaultMaxProviderErrorResponseBytes int64 = 64 * 1024
	providerErrorCodeBodyReadFailed            = "provider_error_body_read_failed"
)

func (t HTTPTransport) responseByteLimit() int64 {
	if t.MaxResponseBytes > 0 {
		return t.MaxResponseBytes
	}
	return defaultMaxProviderResponseBytes
}

func (t HTTPTransport) errorResponseByteLimit() int64 {
	if t.MaxErrorResponseBytes > 0 {
		return t.MaxErrorResponseBytes
	}
	return defaultMaxProviderErrorResponseBytes
}

type SetupError struct {
	Kind    model.ErrorKind
	Message string
	Err     error
}

func (e SetupError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err == nil {
		return "model route setup failed"
	}
	return e.Err.Error()
}

func (e SetupError) Unwrap() error {
	return e.Err
}

func (e SetupError) ProviderErrorClassification() model.ProviderError {
	kind := e.Kind
	if kind == "" {
		kind = model.ErrorKindInvalidRequest
	}
	return model.ProviderError{
		Kind:    kind,
		Message: e.Error(),
		Cause:   e.Err,
	}
}

func (t HTTPTransport) newRequest(
	ctx context.Context,
	endpoint string,
	body json.RawMessage,
	auth Auth,
	streamMediaType string,
) (*http.Request, error) {
	method := t.Method
	if method == "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, SetupError{Err: err}
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return nil, SetupError{Err: fmt.Errorf("model endpoint URL must use http or https: %s", endpoint)}
	}
	if req.URL.Host == "" {
		return nil, SetupError{Err: fmt.Errorf("model endpoint URL must include a host: %s", endpoint)}
	}
	req.Header.Set("Content-Type", "application/json")
	if streamMediaType != "" {
		req.Header.Set("Accept", streamMediaType)
	}
	if auth != nil {
		if err := auth.Apply(req); err != nil {
			return nil, SetupError{Kind: model.ErrorKindAuth, Err: err}
		}
	}
	for name, values := range req.Header {
		if !httpguts.ValidHeaderFieldName(name) {
			return nil, SetupError{Err: fmt.Errorf("invalid model route header name %q", name)}
		}
		for _, value := range values {
			if !httpguts.ValidHeaderFieldValue(value) {
				return nil, SetupError{Err: fmt.Errorf("invalid value for model route header %q", name)}
			}
		}
	}
	return req, nil
}

func (t HTTPTransport) httpClient() *http.Client {
	if t.Client == nil {
		return outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{
			DisableResponseHeaderTimeout: true,
			Timeout:                      defaultProviderRequestTimeout,
		})
	}
	return outboundhttp.CloneWithoutRedirects(t.Client)
}

type Client struct {
	ProviderModelSlug string
	ModelCapabilities model.Capabilities
	Endpoint          Endpoint
	Auth              Auth
	Credentials       []Auth
	Transport         HTTPTransport
	Protocol          Protocol
}

func (c Client) RequestedProviderModelSlug() string {
	return c.ProviderModelSlug
}

func (c Client) APIFormat() modelprotocol.APIFormat {
	if c.Protocol == nil {
		return ""
	}
	return c.Protocol.APIFormat()
}

func (c Client) ModelAPIVariant() modelprotocol.APIVariant {
	if c.Protocol == nil {
		return ""
	}
	return c.Protocol.ModelAPIVariant()
}

func (c Client) Capabilities() model.Capabilities {
	return c.ModelCapabilities
}

func (c Client) Prepare(ctx context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	prepared, err := c.Project(ctx, input)
	if err != nil {
		return model.PreparedRequest{}, err
	}
	endpoint, err := c.Endpoint.URL()
	if err != nil {
		return model.PreparedRequest{}, SetupError{Err: err}
	}
	streamMediaType := ""
	if streamProtocol, ok := c.Protocol.(StreamProtocol); ok {
		streamMediaType = streamProtocol.StreamAccept()
	}
	if err := c.validateWithCredentials(ctx, endpoint, prepared.Body, streamMediaType); err != nil {
		return model.PreparedRequest{}, err
	}
	return prepared, nil
}

func (c Client) Project(ctx context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	if err := ctx.Err(); err != nil {
		return model.PreparedRequest{}, err
	}
	if c.Protocol == nil {
		return model.PreparedRequest{}, SetupError{Err: errors.New("model route protocol is required")}
	}
	if c.Endpoint == nil {
		return model.PreparedRequest{}, SetupError{Err: errors.New("model route endpoint is required")}
	}
	endpoint, err := c.Endpoint.URL()
	if err != nil {
		return model.PreparedRequest{}, SetupError{Err: err}
	}
	media, models := c.Protocol.ProjectMedia(input.Context)
	omissions, err := models.RenderImages(ctx, media, input.Context)
	if err != nil {
		return model.PreparedRequest{}, err
	}
	input.Context.RenderedMedia = media
	payload, err := c.Protocol.BuildPayload(input)
	if err != nil {
		return model.PreparedRequest{}, SetupError{Err: err}
	}
	body, estimate, err := modelcontext.MarshalRequest(payload)
	var fingerprint string
	if err == nil {
		fingerprint, err = model.RequestInputFingerprint(body, endpoint)
	}
	if err != nil {
		return model.PreparedRequest{}, SetupError{Message: "model protocol built an invalid JSON request", Err: err}
	}
	if streamProtocol, ok := c.Protocol.(StreamProtocol); ok {
		streamMediaType := streamProtocol.StreamAccept()
		if strings.TrimSpace(streamMediaType) == "" {
			return model.PreparedRequest{}, SetupError{Err: errors.New("model stream media type is required")}
		}
	}
	sent := slices.DeleteFunc(media, func(part modelcontext.RenderedMedia) bool { return part.OmissionReason != "" })
	return model.PreparedRequest{
		Body: body, InputTokenEstimate: estimate, RenderedMedia: sent,
		InputFingerprint: fingerprint, MediaOmissions: omissions,
	}, nil
}

func (c Client) validateWithCredentials(
	ctx context.Context,
	endpoint string,
	body json.RawMessage,
	streamMediaType string,
) error {
	auths := CredentialAuths(c.Auth, c.Credentials)
	_, err := c.Transport.newRequest(ctx, endpoint, body, auths[0], streamMediaType)
	if !credentialUnavailable(err) {
		return err
	}
	for _, auth := range auths[1:] {
		if ctx.Err() != nil {
			break
		}
		if _, authErr := c.Transport.newRequest(ctx, endpoint, body, auth, streamMediaType); authErr == nil {
			return nil
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func (c Client) RespondStream(ctx context.Context, input model.Request) (model.Response, error) {
	auths := CredentialAuths(c.Auth, c.Credentials)
	var primary *credentialAttempt
	tried := 0
	for _, auth := range auths {
		tried++
		sink := &heldErrorSink{next: input.DeltaSink}
		attemptInput := input
		attemptInput.DeltaSink = sink
		c.Auth = auth
		response, record, err := c.respondAttempt(ctx, attemptInput, tried-1, len(auths))
		attempt := &credentialAttempt{response: response, err: err, sink: sink, record: record}
		if !attempt.refused(input.ResendsWithAffordableOutput) {
			return attempt.result(ctx)
		}
		if primary == nil {
			primary = attempt
		}
		if ctx.Err() != nil {
			break
		}
		if errors.As(err, &SetupError{}) && len(auths) > 1 {
			logent.ModelCall(ctx, *record)
		}
		if len(auths) == 1 || input.ClearGenerationID == nil {
			continue
		}
		open, clearErr := input.ClearGenerationID(ctx)
		if clearErr != nil {
			attempt.releaseErrors(ctx)
			return model.Response{}, clearErr
		}
		if !open || ctx.Err() != nil {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return model.Response{}, err
	}
	if tried > 1 {
		logent.ModelCall(ctx, *primary.record)
	}
	return primary.result(ctx)
}

func (c Client) respondAttempt(
	ctx context.Context,
	input model.Request,
	credentialIndex int,
	credentialCount int,
) (model.Response, *logent.ModelCallRecord, error) {
	attempt := &callAttempt{started: time.Now()}
	response, err := c.respondStream(context.WithValue(ctx, callAttemptKey{}, attempt), input, attempt)
	duration := time.Since(attempt.started)
	outcome, providerErr := modelCallOutcome(ctx, err)
	scope := model.CallScopeFromContext(ctx)
	host := endpointHost(c.Endpoint)
	record := logent.ModelCallRecord{
		CallID:                      uuid.NewString(),
		Purpose:                     string(scope.Purpose),
		ModelCallContextID:          scope.ModelCallContextID,
		Attempt:                     scope.Attempt,
		CredentialIndex:             credentialIndex,
		CredentialCount:             credentialCount,
		SourceExcerptReductionCount: scope.SourceExcerptReductionCount,
		APIFormat:                   string(c.APIFormat()),
		APIVariant:                  string(c.ModelAPIVariant()),
		Model:                       c.ProviderModelSlug,
		ServedModel:                 response.ServedProviderModelSlug,
		EndpointHost:                host,
		ProviderRequestID:           cmp.Or(response.ProviderRequestID, providerErr.RequestID),
		Streamed:                    attempt.streamed,
		StatusCode:                  cmp.Or(attempt.statusCode, providerErr.StatusCode),
		Outcome:                     outcome,
		ErrorKind:                   string(providerErr.Kind),
		ErrorCode:                   providerErr.Code,
		RequestBytes:                len(input.ProviderRequest),
		Usage:                       response.Usage,
		StartedAt:                   attempt.started,
		Headers:                     attempt.headers,
		TTFT:                        attempt.ttft,
		StreamComplete:              attempt.streamComplete,
		Duration:                    duration,
	}
	if setupErr := (SetupError{}); errors.As(err, &setupErr) {
		return response, &record, err
	}
	logent.ModelCall(ctx, record)
	if recorder, ok := ctx.Value(modelCallMetricsKey{}).(*metrics.ModelCallRecorder); ok {
		_, cacheReported := record.CacheRatio()
		recorder.Observe(metrics.ModelCallSample{
			APIFormat:         record.APIFormat,
			APIVariant:        record.APIVariant,
			EndpointHost:      host,
			Model:             record.Model,
			Purpose:           record.Purpose,
			Outcome:           string(outcome),
			ErrorKind:         record.ErrorKind,
			RequestBytes:      record.RequestBytes,
			UsageReported:     record.UsageReported(),
			InputTokens:       response.Usage.InputTokens.Count,
			CachedInputTokens: response.Usage.CacheReadTokens.Count,
			CacheWriteTokens:  response.Usage.CacheWriteTokens.Count,
			CacheReported:     cacheReported,
			OutputTokens:      response.Usage.OutputTokens.Count,
			ReasoningTokens:   response.Usage.ReasoningTokens.Count,
			TTFT:              attempt.ttft,
			Duration:          duration,
		})
	}
	return response, &record, err
}

func (c Client) respondStream(
	ctx context.Context,
	input model.Request,
	attempt *callAttempt,
) (model.Response, error) {
	if c.Protocol == nil {
		return model.Response{}, SetupError{Err: errors.New("model route protocol is required")}
	}
	streamProto, ok := c.Protocol.(StreamProtocol)
	if !ok {
		return model.Response{}, SetupError{Err: errors.New("model route protocol does not support streaming")}
	}
	if c.Endpoint == nil {
		return model.Response{}, SetupError{Err: errors.New("model route endpoint is required")}
	}
	endpoint, err := c.Endpoint.URL()
	if err != nil {
		return model.Response{}, SetupError{Err: err}
	}
	streamMediaType := streamProto.StreamAccept()
	if strings.TrimSpace(streamMediaType) == "" {
		return model.Response{}, SetupError{Err: errors.New("model stream media type is required")}
	}
	resp, err := c.Transport.StreamingDo(
		ctx,
		endpoint,
		input.ProviderRequest,
		c.Auth,
		streamMediaType,
	)
	if err != nil {
		var setupErr SetupError
		if errors.As(err, &setupErr) {
			return model.Response{}, setupErr
		}
		attempt.statusCode = resp.StatusCode
		return model.Response{}, ambiguousTransportError(endpoint, resp.StatusCode, resp.Header, err)
	}
	attempt.markHeaders()
	attempt.statusCode = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, exceeded, readErr := ReadAllAndClose(resp, c.Transport.errorResponseByteLimit())
		if readErr != nil {
			return model.Response{}, providerErrorBodyReadError(
				endpoint,
				resp.StatusCode,
				resp.Header,
				readErr,
			)
		}
		if exceeded {
			if prefix, ok := firstCompleteJSONValue(errBody); ok {
				parsed, parseErr := c.parseResponse(ctx, endpoint, Response{
					StatusCode: resp.StatusCode,
					Header:     resp.Header,
					Body:       prefix,
				})
				if parseErr != nil {
					return parsed, parseErr
				}
			}
			return model.Response{}, oversizedProviderResponseError(
				endpoint,
				resp.StatusCode,
				resp.Header,
				"provider_error_body_too_large",
				"The model provider returned an error body larger than the supported limit.",
			)
		}
		return c.parseResponse(ctx, endpoint, Response{
			StatusCode: resp.StatusCode,
			Header:     resp.Header,
			Body:       errBody,
		})
	}
	if !streamProto.IsStreamingResponse(resp.Header.Get("Content-Type")) {
		respBody, exceeded, readErr := ReadAllAndClose(resp, c.Transport.responseByteLimit())
		if readErr != nil {
			return model.Response{}, ambiguousTransportError(endpoint, resp.StatusCode, resp.Header, readErr)
		}
		if exceeded {
			return model.Response{}, model.AmbiguousProviderOutcome(oversizedProviderResponseError(
				endpoint,
				resp.StatusCode,
				resp.Header,
				"provider_response_too_large",
				"The model provider returned a response larger than the supported limit.",
			))
		}
		parsed, parseErr := c.parseResponse(ctx, endpoint, Response{
			StatusCode: resp.StatusCode,
			Header:     resp.Header,
			Body:       respBody,
		})
		if parseErr == nil {
			attempt.markComplete()
		}
		return parsed, parseErr
	}
	attempt.streamed = true
	defer func() { _ = resp.Body.Close() }()
	limitedBody := &responseLimitReader{
		reader:    resp.Body,
		remaining: c.Transport.responseByteLimit(),
	}
	response, consumeErr := streamProto.ConsumeStream(
		ctx,
		limitedBody,
		resp.StatusCode,
		resp.Header,
		timingSink{next: input.DeltaSink, attempt: attempt},
	)
	if consumeErr == nil {
		attempt.markComplete()
	}
	response.ProviderRequestID = model.RequestIDFromHeader(resp.Header)
	if limitedBody.exceeded || errors.Is(consumeErr, ErrProviderResponseTooLarge) {
		return response, model.AmbiguousProviderOutcome(oversizedProviderResponseError(
			endpoint,
			resp.StatusCode,
			resp.Header,
			"provider_response_too_large",
			"The model provider returned a streamed response larger than the supported limit.",
		))
	}
	return response, enrichProviderErrorFromHeader(consumeErr, resp.Header)
}

func firstCompleteJSONValue(body []byte) (json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	var value json.RawMessage
	if err := decoder.Decode(&value); err != nil || !json.Valid(value) {
		return nil, false
	}
	return value, true
}

func oversizedProviderResponseError(
	source string,
	statusCode int,
	header http.Header,
	code, message string,
) error {
	kind := model.ErrorKindFromHTTPStatus(statusCode)
	return model.ProviderError{
		Kind:       kind,
		Source:     source,
		StatusCode: statusCode,
		Code:       code,
		Message:    message,
		RequestID:  model.RequestIDFromHeader(header),
		RetryAfter: model.RetryAfterFromHeader(header),
		Retryable:  model.ShouldRetryFromHeader(header),
		Cause:      ErrProviderResponseTooLarge,
	}
}

func providerErrorBodyReadError(
	source string,
	statusCode int,
	header http.Header,
	cause error,
) error {
	return model.ProviderError{
		Kind:       model.ErrorKindFromHTTPStatus(statusCode),
		Source:     source,
		StatusCode: statusCode,
		Code:       providerErrorCodeBodyReadFailed,
		Message: fmt.Sprintf(
			"The model provider returned HTTP status %d, but its error body could not be read.",
			statusCode,
		),
		RequestID:  model.RequestIDFromHeader(header),
		RetryAfter: model.RetryAfterFromHeader(header),
		Retryable:  model.ShouldRetryFromHeader(header),
		Cause:      cause,
	}
}

func (c Client) parseResponse(ctx context.Context, source string, response Response) (model.Response, error) {
	out, err := c.Protocol.ParseResponse(ctx, response)
	out.ProviderRequestID = model.RequestIDFromHeader(response.Header)
	if err == nil {
		return out, nil
	}
	if _, ok := model.ClassifyError(err); ok || model.IsAmbiguousProviderOutcome(err) {
		return out, enrichProviderErrorFromHeader(err, response.Header)
	}
	return out, model.ProviderError{
		Kind:       model.ErrorKindUnknown,
		Source:     source,
		StatusCode: response.StatusCode,
		Message:    err.Error(),
		RequestID:  model.RequestIDFromHeader(response.Header),
		RetryAfter: model.RetryAfterFromHeader(response.Header),
		Retryable:  model.ShouldRetryFromHeader(response.Header),
		Cause:      err,
	}
}

func enrichProviderErrorFromHeader(err error, header http.Header) error {
	if err == nil {
		return nil
	}
	providerErr, ok := model.ClassifyError(err)
	if !ok {
		return err
	}
	changed := false
	if providerErr.Code == "" && errors.Is(err, errProviderIdleTimeout) {
		providerErr.Code = "provider_idle_timeout"
		changed = true
	}
	if providerErr.RequestID == "" {
		providerErr.RequestID = model.RequestIDFromHeader(header)
		changed = changed || providerErr.RequestID != ""
	}
	if providerErr.RetryAfter == nil {
		providerErr.RetryAfter = model.RetryAfterFromHeader(header)
		changed = changed || providerErr.RetryAfter != nil
	}
	if providerErr.Retryable == nil {
		providerErr.Retryable = model.ShouldRetryFromHeader(header)
		changed = changed || providerErr.Retryable != nil
	}
	if !changed {
		return err
	}
	if providerErr.Cause == nil {
		providerErr.Cause = err
	}
	enriched := error(providerErr)
	if model.IsAmbiguousProviderOutcome(err) {
		enriched = model.AmbiguousProviderOutcome(enriched)
	}
	return enriched
}

func ambiguousTransportError(source string, statusCode int, header http.Header, cause error) error {
	return enrichProviderErrorFromHeader(model.AmbiguousProviderOutcome(model.ProviderError{
		Kind:       model.ErrorKindTransient,
		Source:     source,
		StatusCode: statusCode,
		Message:    cause.Error(),
		RequestID:  model.RequestIDFromHeader(header),
		RetryAfter: model.RetryAfterFromHeader(header),
		Retryable:  model.ShouldRetryFromHeader(header),
		Cause:      cause,
	}), header)
}

func MatchesMediaType(contentType, expected string) bool {
	mediaType, _, _ := strings.Cut(strings.ToLower(contentType), ";")
	return strings.TrimSpace(mediaType) == strings.ToLower(strings.TrimSpace(expected))
}

type callAttempt struct {
	started        time.Time
	statusCode     int
	streamed       bool
	headers        *time.Duration
	ttft           *time.Duration
	streamComplete *time.Duration
}

func (a *callAttempt) since() *time.Duration {
	elapsed := time.Since(a.started)
	return &elapsed
}

func (a *callAttempt) markHeaders() {
	a.headers = a.since()
}

func (a *callAttempt) markToken(payload string) {
	if payload != "" && a.ttft == nil {
		a.ttft = a.since()
	}
}

func (a *callAttempt) markComplete() {
	a.streamComplete = a.since()
}

type callAttemptKey struct{}

type modelCallMetricsKey struct{}

func WithModelCallMetrics(ctx context.Context, recorder *metrics.ModelCallRecorder) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, modelCallMetricsKey{}, recorder)
}

func MarkToken(ctx context.Context, payload string) {
	if attempt, ok := ctx.Value(callAttemptKey{}).(*callAttempt); ok {
		attempt.markToken(payload)
	}
}

func endpointHost(endpoint Endpoint) string {
	if endpoint == nil {
		return ""
	}
	raw, err := endpoint.URL()
	if err != nil {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

func modelCallOutcome(ctx context.Context, err error) (logent.ModelCallOutcome, model.ProviderError) {
	switch {
	case err == nil:
		return logent.ModelCallSuccess, model.ProviderError{}
	case ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		return logent.ModelCallCanceled, model.ProviderError{}
	}
	if providerErr, ok := model.ClassifyError(err); ok {
		return logent.ModelCallError, providerErr
	}
	return logent.ModelCallError, model.ProviderError{Kind: model.ErrorKindUnknown}
}

type timingSink struct {
	next    model.StreamSink
	attempt *callAttempt
}

func (s timingSink) Emit(ctx context.Context, event model.StreamEvent) {
	switch event.Kind {
	case model.StreamEventTextDelta, model.StreamEventThinkingDelta, model.StreamEventToolArgsDelta:
		s.attempt.markToken(event.Delta)
	case model.StreamEventBlockStart:
		if event.Block != nil && event.Block.Kind == model.StreamBlockToolUse {
			s.attempt.markToken(event.Block.ToolName)
		}
	case model.StreamEventBlockStop, model.StreamEventMessageStop, model.StreamEventError:
	}
	if s.next != nil {
		s.next.Emit(ctx, event)
	}
}
