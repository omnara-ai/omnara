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
		details        parsedGeminiErrorDetails
		message        string
		retryAfter     = model.RetryAfterFromHeader(header)
	)
	if body != nil {
		providerStatus = body.Code
		statusText = strings.TrimSpace(body.Status)
		message = strings.TrimSpace(body.Message)
		details = parseErrorDetails(body.Details, retryAfter)
		retryAfter = details.retryAfter
	}
	if message == "" {
		message = fallbackMessage
	}
	code := firstNonEmpty(details.reason, statusText)
	kind := providererrors.Classify(
		statusCode,
		providerStatus,
		message,
		details.reason,
		statusText,
	)
	effectiveStatus := providererrors.EffectiveStatusCode(statusCode, providerStatus)
	// Recoverable per-minute/per-second Gemini RESOURCE_EXHAUSTED responses often include
	// generic billing-help prose alongside RetryInfo or short-window QuotaFailure violations.
	if kind == model.ErrorKindBillingAccount &&
		(effectiveStatus == http.StatusTooManyRequests || strings.EqualFold(statusText, "RESOURCE_EXHAUSTED")) &&
		(details.shortWindowQuota || (details.hasRetryInfo && !details.longWindowQuota)) {
		kind = model.ErrorKindRateLimit
	}
	// Gemini thoughtSignature errors arrive as 400 INVALID_ARGUMENT with thought_signature prose.
	if (kind == model.ErrorKindInvalidRequest || kind == model.ErrorKindUnknown) &&
		hasGeminiThoughtSignatureMarker(message) {
		kind = model.ErrorKindReplayRejected
	}
	userCode := providererrors.UserFacingCode(code, message)
	if (effectiveStatus == http.StatusNotFound || strings.EqualFold(statusText, "NOT_FOUND")) &&
		isGeminiModelNotFoundMessage(message) {
		userCode = providererrors.ModelNotFoundCode
	}
	return model.ProviderError{
		Kind:       kind,
		Source:     source,
		StatusCode: effectiveStatus,
		Code:       userCode,
		Message:    providererrors.UserFacingMessage(message),
		RequestID:  model.RequestIDFromHeader(header),
		RetryAfter: retryAfter,
		Retryable:  model.ShouldRetryFromHeader(header),
	}
}

func isGeminiModelNotFoundMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	hasModelRef := strings.Contains(lower, "models/") ||
		strings.Contains(lower, "publisher model") ||
		strings.Contains(lower, "model")
	hasUnavailablePhrase := strings.Contains(lower, "not found") ||
		strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "does not exist") ||
		strings.Contains(lower, "no longer available")
	return hasModelRef && hasUnavailablePhrase
}

type parsedGeminiErrorDetails struct {
	reason           string
	retryAfter       *model.RetryAfter
	hasRetryInfo     bool
	shortWindowQuota bool
	longWindowQuota  bool
}

func parseErrorDetails(details []json.RawMessage, retryAfter *model.RetryAfter) parsedGeminiErrorDetails {
	out := parsedGeminiErrorDetails{retryAfter: retryAfter}
	fallbackReason := ""
	for _, raw := range details {
		var detail struct {
			Type       string `json:"@type"`
			Reason     string `json:"reason"`
			RetryDelay string `json:"retryDelay"`
			Violations []struct {
				QuotaID     string `json:"quotaId"`
				QuotaMetric string `json:"quotaMetric"`
				Description string `json:"description"`
			} `json:"violations"`
		}
		if json.Unmarshal(raw, &detail) != nil {
			continue
		}
		typeName := strings.TrimSpace(detail.Type)
		switch {
		case strings.HasSuffix(typeName, "/google.rpc.ErrorInfo") || typeName == "google.rpc.ErrorInfo":
			if out.reason == "" && strings.TrimSpace(detail.Reason) != "" {
				out.reason = strings.TrimSpace(detail.Reason)
			}
		case strings.HasSuffix(typeName, "/google.rpc.RetryInfo") || typeName == "google.rpc.RetryInfo":
			if parsed := parseProtobufDurationRetryAfter(detail.RetryDelay); parsed != nil {
				out.hasRetryInfo = true
				if out.retryAfter == nil {
					out.retryAfter = parsed
				}
			}
		case strings.HasSuffix(typeName, "/google.rpc.QuotaFailure") || typeName == "google.rpc.QuotaFailure":
			for _, v := range detail.Violations {
				combined := strings.ToLower(v.QuotaID + " " + v.QuotaMetric + " " + v.Description)
				if strings.Contains(combined, "perminute") ||
					strings.Contains(combined, "per_minute") ||
					strings.Contains(combined, "per minute") ||
					strings.Contains(combined, "persecond") ||
					strings.Contains(combined, "per_second") ||
					strings.Contains(combined, "per second") ||
					strings.Contains(combined, "requestsperminute") ||
					strings.Contains(combined, "tokensperminute") {
					out.shortWindowQuota = true
				}
				if strings.Contains(combined, "perday") ||
					strings.Contains(combined, "per_day") ||
					strings.Contains(combined, "per day") ||
					strings.Contains(combined, "permonth") ||
					strings.Contains(combined, "per_month") {
					out.longWindowQuota = true
				}
			}
		default:
			if fallbackReason == "" && strings.TrimSpace(detail.Reason) != "" {
				fallbackReason = strings.TrimSpace(detail.Reason)
			}
			if out.retryAfter == nil && strings.TrimSpace(detail.RetryDelay) != "" {
				if parsed := parseProtobufDurationRetryAfter(detail.RetryDelay); parsed != nil {
					out.hasRetryInfo = true
					out.retryAfter = parsed
				}
			}
		}
	}
	if out.reason == "" {
		out.reason = fallbackReason
	}
	return out
}

func hasGeminiThoughtSignatureMarker(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	return strings.Contains(lower, "thought_signature") ||
		strings.Contains(lower, "thoughtsignature") ||
		strings.Contains(lower, "thought signature")
}

func parseProtobufDurationRetryAfter(value string) *model.RetryAfter {
	d, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || d <= 0 {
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
