package geminiinteractions

import (
	"context"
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
	return string(modelprotocol.APIFormatGeminiInteractions)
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
	Code    any               `json:"code,omitempty"`
	Message string            `json:"message,omitempty"`
	Status  string            `json:"status,omitempty"`
	Details []json.RawMessage `json:"details,omitempty"`
}

func (e *geminiErrorBody) present() bool {
	if e == nil {
		return false
	}
	return providererrors.CodeText(e.Code) != "" ||
		strings.TrimSpace(e.Status) != "" ||
		strings.TrimSpace(e.Message) != ""
}

func classifyHTTPError(source string, statusCode int, header http.Header, body []byte) model.ProviderError {
	var payload geminiErrorEnvelope
	if err := json.Unmarshal(body, &payload); err != nil || !payload.Error.present() {
		var wrapped []geminiErrorEnvelope
		if json.Unmarshal(body, &wrapped) == nil && len(wrapped) > 0 && wrapped[0].Error.present() {
			return interactionsProviderError(source, statusCode, header, wrapped[0].Error, "")
		}
		return interactionsProviderError(source, statusCode, header, nil, strings.TrimSpace(string(body)))
	}
	return interactionsProviderError(source, statusCode, header, payload.Error, "")
}

func interactionsProviderError(
	source string,
	statusCode int,
	header http.Header,
	body *geminiErrorBody,
	fallbackMessage string,
) model.ProviderError {
	var (
		providerStatus int
		codeText       string
		statusText     string
		details        parsedGeminiErrorDetails
		message        string
		retryAfter     = model.RetryAfterFromHeader(header)
		known          interactionsErrorCode
		isKnown        bool
	)
	if body != nil {
		providerStatus = providererrors.StatusCode(body.Code)
		if providerStatus == 0 {
			codeText = providererrors.CodeText(body.Code)
			known, isKnown = lookupInteractionsErrorCode(codeText)
		}
		statusText = strings.TrimSpace(body.Status)
		if providerStatus == 0 && isKnown {
			providerStatus = known.status
		}
		if providerStatus == 0 {
			providerStatus = interactionsErrorHTTPStatus(codeText, statusText)
		}
		message = strings.TrimSpace(body.Message)
		details = parseErrorDetails(body.Details, retryAfter)
		retryAfter = details.retryAfter
	}
	if message == "" {
		message = fallbackMessage
	}
	code := firstNonEmpty(details.reason, codeText, statusText)
	kind := providererrors.Classify(
		statusCode,
		providerStatus,
		message,
		details.reason,
		codeText,
		statusText,
	)
	if isKnown && known.kind != "" {
		kind = known.kind
	}
	effectiveStatus := providererrors.EffectiveStatusCode(statusCode, providerStatus)
	if kind == model.ErrorKindBillingAccount {
		shortWindow := false
		switch {
		case strings.EqualFold(codeText, "quota_exceeded"):
			// The code itself means the daily quota is exhausted, so only an explicit short window overrides it.
			shortWindow = details.shortWindowQuota && !details.longWindowQuota
		case effectiveStatus == http.StatusTooManyRequests || strings.EqualFold(statusText, "RESOURCE_EXHAUSTED"):
			shortWindow = details.shortWindowQuota || (details.hasRetryInfo && !details.longWindowQuota)
		}
		if shortWindow {
			kind = model.ErrorKindRateLimit
		}
	}
	if (kind == model.ErrorKindInvalidRequest || kind == model.ErrorKindUnknown) &&
		hasGeminiThoughtSignatureMarker(message) {
		kind = model.ErrorKindReplayRejected
	}
	userCode := providererrors.UserFacingCode(code, message)
	if strings.EqualFold(codeText, providererrors.ModelNotFoundCode) ||
		(effectiveStatus == http.StatusNotFound ||
			strings.EqualFold(statusText, "NOT_FOUND") ||
			strings.EqualFold(codeText, "not_found")) &&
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

// preserveCallerCancellation keeps a provider-reported cancellation from being retried when the caller caused it.
func preserveCallerCancellation(ctx context.Context, err model.ProviderError) model.ProviderError {
	if ctxErr := ctx.Err(); ctxErr != nil && strings.EqualFold(err.Code, interactionsCancelledCode) {
		err.Retryable = new(false)
		err.Cause = ctxErr
	}
	return err
}

const interactionsCancelledCode = "cancelled"

type interactionsErrorCode struct {
	status int
	kind   model.ErrorKind
}

var (
	interactionsInvalidRequestCode = interactionsErrorCode{
		status: http.StatusBadRequest,
		kind:   model.ErrorKindInvalidRequest,
	}
	interactionsRateLimitCode = interactionsErrorCode{
		status: http.StatusTooManyRequests,
		kind:   model.ErrorKindRateLimit,
	}
	interactionsTransientGenerationCode = interactionsErrorCode{
		status: http.StatusInternalServerError,
		kind:   model.ErrorKindTransient,
	}
)

var interactionsErrorCodes = map[string]interactionsErrorCode{
	"parameter_unknown":         interactionsInvalidRequestCode,
	"already_exists":            {status: http.StatusConflict, kind: model.ErrorKindInvalidRequest},
	"unimplemented":             {status: http.StatusNotImplemented, kind: model.ErrorKindInvalidRequest},
	"too_many_requests":         interactionsRateLimitCode,
	"rate_limit_exceeded":       interactionsRateLimitCode,
	"quota_exceeded":            {status: http.StatusTooManyRequests, kind: model.ErrorKindBillingAccount},
	"model_not_found":           {status: http.StatusNotFound, kind: model.ErrorKindInvalidRequest},
	interactionsCancelledCode:   {status: 499, kind: model.ErrorKindTransient},
	"api_error":                 {status: http.StatusInternalServerError},
	"gateway_timeout":           {status: http.StatusGatewayTimeout, kind: model.ErrorKindTransient},
	"safety":                    interactionsInvalidRequestCode,
	"recitation":                interactionsInvalidRequestCode,
	"language":                  interactionsInvalidRequestCode,
	"prohibited_content":        interactionsInvalidRequestCode,
	"spii":                      interactionsInvalidRequestCode,
	"blocklist":                 interactionsInvalidRequestCode,
	"content_blocked":           interactionsInvalidRequestCode,
	"malformed_function_call":   interactionsTransientGenerationCode,
	"malformed_tool_call":       interactionsTransientGenerationCode,
	"unexpected_tool_call":      interactionsTransientGenerationCode,
	"too_many_tool_calls":       interactionsTransientGenerationCode,
	"missing_thought_signature": {status: http.StatusBadRequest, kind: model.ErrorKindReplayRejected},
}

func lookupInteractionsErrorCode(code string) (interactionsErrorCode, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	if known, ok := interactionsErrorCodes[code]; ok {
		return known, true
	}
	if strings.HasPrefix(code, "image_") {
		return interactionsInvalidRequestCode, true
	}
	return interactionsErrorCode{}, false
}

func interactionsErrorHTTPStatus(codes ...string) int {
	for _, raw := range codes {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "invalid_request", "invalid_argument", "failed_precondition", "out_of_range":
			return http.StatusBadRequest
		case "unauthorized", "unauthenticated":
			return http.StatusUnauthorized
		case "forbidden", "permission_denied":
			return http.StatusForbidden
		case "not_found":
			return http.StatusNotFound
		case "resource_exhausted":
			return http.StatusTooManyRequests
		case "internal_error", "internal", "server_error":
			return http.StatusInternalServerError
		case "service_unavailable", "unavailable", "overloaded":
			return http.StatusServiceUnavailable
		case "deadline_exceeded", "timeout":
			return http.StatusGatewayTimeout
		}
	}
	return 0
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
