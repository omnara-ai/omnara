package geminigeneratecontent

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/providererrors"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

func (p protocol) errorSource() string {
	if strings.TrimSpace(p.client.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(p.client.BaseURL), "/")
	}
	return string(modelprotocol.APIFormatGeminiGenerateContent)
}

func (p protocol) invalidResponseError(
	resp route.Response,
	cause error,
) error {
	return model.AmbiguousProviderOutcome(model.ProviderError{
		Kind:       model.ErrorKindUnknown,
		Source:     p.errorSource(),
		StatusCode: resp.StatusCode,
		Code:       "malformed_success_response",
		Message:    cause.Error(),
		RequestID:  model.RequestIDFromHeader(resp.Header),
		RetryAfter: model.RetryAfterFromHeader(resp.Header),
		Cause:      cause,
	})
}

type geminiErrorEnvelope struct {
	Error *geminiErrorBody `json:"error,omitempty"`
}

type geminiErrorBody struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Status  string            `json:"status"`
	Details []json.RawMessage `json:"details"`
}

func (e *geminiErrorBody) present() bool {
	return e != nil && (e.Code != 0 || strings.TrimSpace(e.Status) != "" || strings.TrimSpace(e.Message) != "")
}

func classifyHTTPError(source string, statusCode int, header http.Header, body []byte) model.ProviderError {
	var payload geminiErrorEnvelope
	if err := json.Unmarshal(body, &payload); err != nil || !payload.Error.present() {
		// Some streaming error endpoints return an array wrapping the error envelope.
		var wrapped []geminiErrorEnvelope
		if json.Unmarshal(body, &wrapped) == nil && len(wrapped) > 0 && wrapped[0].Error.present() {
			return geminiProviderError(source, statusCode, header, wrapped[0].Error, "")
		}
		return geminiProviderError(source, statusCode, header, nil, strings.TrimSpace(string(body)))
	}
	return geminiProviderError(source, statusCode, header, payload.Error, "")
}

func geminiProviderError(
	source string,
	statusCode int,
	header http.Header,
	body *geminiErrorBody,
	fallbackMessage string,
) model.ProviderError {
	var (
		providerStatus int
		statusText     string
		reason         string
		message        string
		retryAfter     = model.RetryAfterFromHeader(header)
	)
	if body != nil {
		providerStatus = body.Code
		statusText = strings.TrimSpace(body.Status)
		message = strings.TrimSpace(body.Message)
		reason, retryAfter = parseErrorDetails(body.Details, retryAfter)
	}
	if message == "" {
		message = fallbackMessage
	}
	code := firstNonEmpty(reason, statusText)
	kind := providererrors.Classify(
		statusCode,
		providerStatus,
		message,
		reason,
		statusText,
	)
	effectiveStatus := providererrors.EffectiveStatusCode(statusCode, providerStatus)
	return model.ProviderError{
		Kind:       kind,
		Source:     source,
		StatusCode: effectiveStatus,
		Code:       providererrors.UserFacingCode(code, message),
		Message:    providererrors.UserFacingMessage(message),
		RequestID:  model.RequestIDFromHeader(header),
		RetryAfter: retryAfter,
		Retryable:  model.ShouldRetryFromHeader(header),
	}
}

func parseErrorDetails(details []json.RawMessage, retryAfter *model.RetryAfter) (string, *model.RetryAfter) {
	reason := ""
	for _, raw := range details {
		var detail struct {
			Type       string `json:"@type"`
			Reason     string `json:"reason"`
			RetryDelay string `json:"retryDelay"`
		}
		if json.Unmarshal(raw, &detail) != nil {
			continue
		}
		if reason == "" && strings.TrimSpace(detail.Reason) != "" {
			reason = strings.TrimSpace(detail.Reason)
		}
		if retryAfter == nil && strings.TrimSpace(detail.RetryDelay) != "" {
			if parsed := parseProtobufDurationRetryAfter(detail.RetryDelay); parsed != nil {
				retryAfter = parsed
			}
		}
	}
	return reason, retryAfter
}

func parseProtobufDurationRetryAfter(value string) *model.RetryAfter {
	d, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || d < 0 {
		return nil
	}
	ms := int64(math.Ceil(float64(d) / float64(time.Millisecond)))
	return &model.RetryAfter{DelayMilliseconds: &ms}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
