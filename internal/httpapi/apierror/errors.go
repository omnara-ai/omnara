package apierror

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/httpapi/httpjson"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type definition struct {
	status  int
	message string
}

var definitions = map[openapi.ErrorCode]definition{
	openapi.ErrorCodeAgentBacklogFull:        {http.StatusConflict, storeerr.AgentBacklogFullMessage},
	openapi.ErrorCodeInvalidRequest:          {http.StatusBadRequest, "invalid request"},
	openapi.ErrorCodeUnauthorized:            {http.StatusUnauthorized, "unauthorized"},
	openapi.ErrorCodeForbidden:               {http.StatusForbidden, "forbidden"},
	openapi.ErrorCodeNotFound:                {http.StatusNotFound, "not found"},
	openapi.ErrorCodeConflict:                {http.StatusConflict, "conflict"},
	openapi.ErrorCodeFileContentConflict:     {http.StatusConflict, "file content conflict"},
	openapi.ErrorCodeFileReadOnly:            {http.StatusConflict, "file access is read-only"},
	openapi.ErrorCodeExpectedDigestRequired:  {http.StatusConflict, "expected_digest is required"},
	openapi.ErrorCodeNotAFile:                {http.StatusBadRequest, "path is not a file"},
	openapi.ErrorCodePathNotFound:            {http.StatusNotFound, "path not found"},
	openapi.ErrorCodeGone:                    {http.StatusGone, "gone"},
	openapi.ErrorCodeRequestTooLarge:         {http.StatusRequestEntityTooLarge, "request too large"},
	openapi.ErrorCodeUnsupportedMediaType:    {http.StatusUnsupportedMediaType, "unsupported media type"},
	openapi.ErrorCodeUnprocessable:           {http.StatusUnprocessableEntity, "unprocessable request"},
	openapi.ErrorCodeUpstreamUnavailable:     {http.StatusFailedDependency, "upstream unavailable"},
	openapi.ErrorCodeConcurrencyLimited:      {http.StatusTooManyRequests, "too many concurrent requests"},
	openapi.ErrorCodeRateLimited:             {http.StatusTooManyRequests, "too many requests"},
	openapi.ErrorCodeInternalError:           {http.StatusInternalServerError, "internal server error"},
	openapi.ErrorCodeServiceUnavailable:      {http.StatusServiceUnavailable, "service unavailable"},
	openapi.ErrorCodeIdempotencyKeyConflict:  {http.StatusConflict, "idempotency key conflict"},
	openapi.ErrorCodeStateTransitionConflict: {http.StatusConflict, "state transition conflict"},
	openapi.ErrorCodeManagedWorkAdmissionDenied: {
		http.StatusConflict,
		storeerr.InsufficientOmnaraCreditsMessage,
	},
	openapi.ErrorCodeDaemonRuntimeUnregistered: {
		http.StatusGone,
		"daemon runtime is no longer registered for this machine",
	},
	openapi.ErrorCodeMachineTokenNotInjected: {
		http.StatusUnauthorized,
		"provider-injected is a placeholder, not a credential",
	},
	openapi.ErrorCodeToolCallAlreadyCompleted:  {http.StatusConflict, "tool call already completed"},
	openapi.ErrorCodeEditConflict:              {http.StatusConflict, "edit conflict"},
	openapi.ErrorCodeValidationFailed:          {http.StatusBadRequest, "validation failed"},
	openapi.ErrorCodeCsrfCheckFailed:           {http.StatusForbidden, "csrf check failed"},
	openapi.ErrorCodeAuthenticationUnavailable: {http.StatusServiceUnavailable, "authentication unavailable"},
}

type sentinelMapping struct {
	sentinel error
	code     openapi.ErrorCode
	opaque   bool
}

// ErrUnauthorized maps to 403/forbidden here because FromError classifies
// authorization failures; the authentication middleware maps the same sentinel
// to 401/unauthorized before requests reach handlers.
var sentinelCodes = []sentinelMapping{
	{storeerr.ErrAgentBacklogFull, openapi.ErrorCodeAgentBacklogFull, true},
	{storeerr.ErrAgentScheduledInputsFull, openapi.ErrorCodeAgentBacklogFull, true},
	{storeerr.ErrNotFound, openapi.ErrorCodeNotFound, false},
	{storeerr.ErrInvalidRequest, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrNoClaimableAgentWakeup, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrAgentNotAdvanceable, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrRuntimeLockInactive, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrToolCallInProgress, openapi.ErrorCodeConflict, false},
	{storeerr.ErrInvalidToolCallDisposition, openapi.ErrorCodeInternalError, true},
	{storeerr.ErrNoOnlineDaemonRuntime, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrProcessTerminal, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrProcessTerminating, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrProcessAlreadyStopped, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrProcessStateUnknown, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrInvalidSecretRequest, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrInvalidActorRequest, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrInvalidModelProviderConfig, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrConflict, openapi.ErrorCodeConflict, false},
	{storeerr.ErrIdempotencyConflict, openapi.ErrorCodeIdempotencyKeyConflict, false},
	{storeerr.ErrAuthConnectorImmutable, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrAuthConnectorIdentityConflict, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrInvalidDeviceAuthFlow, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrDaemonRuntimeUnregistered, openapi.ErrorCodeDaemonRuntimeUnregistered, false},
	{storeerr.ErrDaemonInstanceSuperseded, openapi.ErrorCodeGone, false},
	{storeerr.ErrProcessActionReportBlocked, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrToolCallCompleted, openapi.ErrorCodeToolCallAlreadyCompleted, false},
	{storeerr.ErrStateTransitionConflict, openapi.ErrorCodeStateTransitionConflict, false},
	{storeerr.ErrManagedWorkAdmissionDenied, openapi.ErrorCodeManagedWorkAdmissionDenied, true},
	{storeerr.ErrMachineProviderUnavailable, openapi.ErrorCodeServiceUnavailable, true},
	{storeerr.ErrModelGrantUnavailable, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrUnauthorized, openapi.ErrorCodeForbidden, false},
	{storeerr.ErrMCPOAuthFlowConsumed, openapi.ErrorCodeInvalidRequest, false},
	{storeerr.ErrIntegrationOAuthFlowConsumed, openapi.ErrorCodeInvalidRequest, false},
}

type ResponseError struct {
	Status            int
	Code              openapi.ErrorCode
	Message           string
	Issues            []openapi.AgentConfigErrorIssue
	CurrentDigest     *string
	RetryAfterSeconds *int
	cause             error
}

func (err ResponseError) Error() string {
	return err.Message
}

func (err ResponseError) Unwrap() error {
	return err.cause
}

func (err ResponseError) WithRetryAfter(delay time.Duration) ResponseError {
	if delay > 0 {
		seconds := int((delay-1)/time.Second) + 1
		err.RetryAfterSeconds = &seconds
	}
	return err
}

func (err ResponseError) WithCause(cause error) ResponseError {
	err.cause = cause
	return err
}

func FromCode(code openapi.ErrorCode, additionalText string) ResponseError {
	def, ok := definitions[code]
	if !ok {
		def = definitions[openapi.ErrorCodeInternalError]
		return ResponseError{Status: def.status, Code: openapi.ErrorCodeInternalError, Message: def.message}
	}
	message := def.message
	if additionalText != "" && additionalText != message {
		message += ": " + additionalText
	}
	return ResponseError{Status: def.status, Code: code, Message: message}
}

func WithIssues(code openapi.ErrorCode, additionalText string, issues []openapi.AgentConfigErrorIssue) ResponseError {
	responseError := FromCode(code, additionalText)
	if len(issues) > 0 {
		responseError.Issues = issues
	}
	return responseError
}

func (err ResponseError) Body() openapi.Error {
	body := openapi.Error{
		Error: err.Message, Code: err.Code, CurrentDigest: err.CurrentDigest, RetryAfterSeconds: err.RetryAfterSeconds,
	}
	if len(err.Issues) > 0 {
		issues := append([]openapi.AgentConfigErrorIssue(nil), err.Issues...)
		body.Issues = &issues
	}
	return body
}

func FromError(err error) ResponseError {
	responseErr := FromCode(openapi.ErrorCodeInternalError, "")
	var fileConflict *storeerr.FileContentConflictError
	if code := storeerr.FileErrorCode(err); code != "" {
		responseErr = FromCode(openapi.ErrorCode(code), err.Error())
		if errors.As(err, &fileConflict) && fileConflict.CurrentDigest != "" {
			responseErr.CurrentDigest = &fileConflict.CurrentDigest
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		responseErr = FromCode(openapi.ErrorCodeNotFound, err.Error())
	} else {
		for _, mapping := range sentinelCodes {
			if !errors.Is(err, mapping.sentinel) {
				continue
			}
			if mapping.opaque {
				responseErr = FromCode(mapping.code, "")
			} else {
				responseErr = FromCode(mapping.code, err.Error())
			}
			break
		}
	}
	responseErr.cause = err
	return responseErr
}

func UserScoped(err error) ResponseError {
	return FromError(err)
}

func OrgScoped(err error) ResponseError {
	return FromError(err)
}

func ProjectScoped(err error) ResponseError {
	return FromError(err)
}

func Body(code openapi.ErrorCode, additionalText ...string) openapi.Error {
	detail := ""
	if len(additionalText) > 0 {
		detail = additionalText[0]
	}
	return FromCode(code, detail).Body()
}

func Write(w http.ResponseWriter, code openapi.ErrorCode, additionalText ...string) {
	detail := ""
	if len(additionalText) > 0 {
		detail = additionalText[0]
	}
	FromCode(code, detail).write(w)
}

func WriteError(w http.ResponseWriter, err error) {
	var responseError ResponseError
	if !errors.As(err, &responseError) {
		responseError = FromCode(openapi.ErrorCodeInternalError, "")
	}
	responseError.write(w)
}

func (err ResponseError) write(w http.ResponseWriter) {
	def, ok := definitions[err.Code]
	if !ok || def.status != err.Status {
		err = FromCode(openapi.ErrorCodeInternalError, "")
	} else if err.Message == "" {
		err.Message = def.message
	}
	if err.RetryAfterSeconds != nil {
		w.Header().Set("Retry-After", strconv.Itoa(*err.RetryAfterSeconds))
	}
	httpjson.Write(w, err.Status, err.Body())
}
