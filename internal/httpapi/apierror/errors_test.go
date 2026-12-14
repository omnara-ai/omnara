package apierror

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

func TestEverySentinelCodeHasDefinition(t *testing.T) {
	for _, mapping := range sentinelCodes {
		_, ok := definitions[mapping.code]
		assert.True(t, ok, "sentinel %q maps to undefined code %q", mapping.sentinel, mapping.code)
	}
}

func TestFromError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   openapi.ErrorCode
	}{
		{
			"sentinel",
			storeerr.ErrStateTransitionConflict,
			http.StatusConflict,
			openapi.ErrorCodeStateTransitionConflict,
		},
		{
			"wrapped sentinel",
			fmt.Errorf("advance agent: %w", storeerr.ErrAgentNotAdvanceable),
			http.StatusBadRequest,
			openapi.ErrorCodeInvalidRequest,
		},
		{
			"tagged invalid request",
			storeerr.InvalidRequest(errors.New("name is required")),
			http.StatusBadRequest,
			openapi.ErrorCodeInvalidRequest,
		},
		{
			"tagged device auth flow",
			storeerr.Tag(storeerr.ErrInvalidDeviceAuthFlow, errors.New("name cannot include control characters")),
			http.StatusBadRequest,
			openapi.ErrorCodeInvalidRequest,
		},
		{"not found sentinel", storeerr.ErrNotFound, http.StatusNotFound, openapi.ErrorCodeNotFound},
		{"read-only", storeerr.Tag(storeerr.ErrFileReadOnly, storeerr.ErrConflict),
			http.StatusConflict, openapi.ErrorCodeFileReadOnly},
		{"directory read", storeerr.InvalidRequest(storeerr.ErrNotAFile),
			http.StatusBadRequest, openapi.ErrorCodeNotAFile},
		{
			"wrapped pgx no rows",
			fmt.Errorf("load agent: %w", pgx.ErrNoRows),
			http.StatusNotFound,
			openapi.ErrorCodeNotFound,
		},
		{
			"idempotency conflict",
			storeerr.ErrIdempotencyConflict,
			http.StatusConflict,
			openapi.ErrorCodeIdempotencyKeyConflict,
		},
		{"unauthorized maps to forbidden", storeerr.ErrUnauthorized, http.StatusForbidden, openapi.ErrorCodeForbidden},
		{
			"daemon runtime unregistered",
			storeerr.ErrDaemonRuntimeUnregistered,
			http.StatusGone,
			openapi.ErrorCodeDaemonRuntimeUnregistered,
		},
		{
			"managed work admission denied",
			storeerr.ErrManagedWorkAdmissionDenied,
			http.StatusConflict,
			openapi.ErrorCodeManagedWorkAdmissionDenied,
		},
		{
			"unclassified",
			errors.New("pq: connection reset"),
			http.StatusInternalServerError,
			openapi.ErrorCodeInternalError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FromError(tt.err)
			require.Equal(t, tt.wantStatus, got.Status, "FromError(%v)", tt.err)
			require.Equal(t, tt.wantCode, got.Code, "FromError(%v)", tt.err)
			require.ErrorIs(t, got, tt.err, "FromError(%v) does not preserve its cause", tt.err)
		})
	}
}

func TestFileConflictCodesAndDigest(t *testing.T) {
	for _, code := range []openapi.ErrorCode{
		openapi.ErrorCodeFileContentConflict, openapi.ErrorCodeExpectedDigestRequired,
	} {
		for _, digest := range []string{"", "sha256:current"} {
			var err error = &storeerr.FileContentConflictError{CurrentDigest: digest}
			if code == openapi.ErrorCodeExpectedDigestRequired {
				err = storeerr.Tag(storeerr.ErrExpectedDigestRequired, err)
			}
			got := FromError(err)
			if got.Status != http.StatusConflict || got.Code != code || (got.CurrentDigest != nil) != (digest != "") ||
				(got.CurrentDigest != nil && *got.CurrentDigest != digest) {
				t.Fatalf("error = %+v, want %s with digest %q", got, code, digest)
			}
		}
	}
}

func TestFromErrorHidesUnrecognizedMessages(t *testing.T) {
	got := FromError(errors.New("pq: duplicate key value violates unique constraint"))
	require.Equal(t, http.StatusInternalServerError, got.Status, "FromError unrecognized")
	require.Equal(t, "internal server error", got.Message, "FromError unrecognized")
}

func TestFromErrorHidesOpaqueSentinelDetail(t *testing.T) {
	err := fmt.Errorf("provision machine: provider says quota exceeded: %w", storeerr.ErrMachineProviderUnavailable)
	got := FromError(err)
	if got.Status != http.StatusServiceUnavailable || got.Code != openapi.ErrorCodeServiceUnavailable {
		t.Fatalf("FromError(%v) = %+v, want service unavailable", err, got)
	}
	require.Equal(t, "service unavailable", got.Message, "FromError(%v)", err)
	admission := FromError(fmt.Errorf("operator policy detail: %w", storeerr.ErrManagedWorkAdmissionDenied))
	require.Equal(t, "Insufficient Omnara credits.", admission.Message, "managed admission message")
}

func TestScopedMappersUseSentinels(t *testing.T) {
	crossScopeErr := fmt.Errorf("machine does not belong to project: %w", storeerr.ErrNotFound)
	for name, mapper := range map[string]func(error) ResponseError{
		"user":    UserScoped,
		"org":     OrgScoped,
		"project": ProjectScoped,
	} {
		t.Run(name, func(t *testing.T) {
			got := mapper(crossScopeErr)
			if got.Status != http.StatusNotFound || got.Code != openapi.ErrorCodeNotFound {
				t.Fatalf("mapper(%v) = %+v, want not-found response", crossScopeErr, got)
			}
		})
	}
}

func TestFromErrorDoesNotClassifyByMessage(t *testing.T) {
	err := errors.New("machine does not belong to project")
	got := FromError(err)
	if got.Status != http.StatusInternalServerError || got.Code != openapi.ErrorCodeInternalError {
		t.Fatalf("FromError(%v) = %+v, want opaque internal error", err, got)
	}
}

func TestFromCodeDeterminesHTTPStatus(t *testing.T) {
	tests := []struct {
		code        openapi.ErrorCode
		wantStatus  int
		wantMessage string
	}{
		{openapi.ErrorCodeValidationFailed, http.StatusBadRequest, "validation failed: field is required"},
		{openapi.ErrorCodeIdempotencyKeyConflict, http.StatusConflict, "idempotency key conflict: field is required"},
		{
			openapi.ErrorCodeDaemonRuntimeUnregistered,
			http.StatusGone,
			"daemon runtime is no longer registered for this machine: field is required",
		},
		{
			openapi.ErrorCodeAuthenticationUnavailable,
			http.StatusServiceUnavailable,
			"authentication unavailable: field is required",
		},
	}
	for _, tt := range tests {
		t.Run(string(tt.code), func(t *testing.T) {
			got := FromCode(tt.code, "field is required")
			require.Equal(t, tt.wantStatus, got.Status, "FromCode(%q)", tt.code)
			require.Equal(t, tt.wantMessage, got.Message, "FromCode(%q)", tt.code)
		})
	}
}

func TestFromCodeUsesDefinitionMessageWithoutAdditionalText(t *testing.T) {
	got := FromCode(openapi.ErrorCodeForbidden, "")
	require.Equal(t, http.StatusForbidden, got.Status, "FromCode(forbidden) = %+v, want mapped default response", got)
	require.Equal(t, "forbidden", got.Message, "FromCode(forbidden) = %+v, want mapped default response", got)
}

func TestWriteUsesCodeDefinitionAndOptionalDetail(t *testing.T) {
	tests := []struct {
		name        string
		code        openapi.ErrorCode
		detail      string
		wantStatus  int
		wantMessage string
	}{
		{
			name:        "base message",
			code:        openapi.ErrorCodeUnauthorized,
			wantStatus:  http.StatusUnauthorized,
			wantMessage: "unauthorized",
		},
		{
			name:        "contextual detail",
			code:        openapi.ErrorCodeValidationFailed,
			detail:      "name is required",
			wantStatus:  http.StatusBadRequest,
			wantMessage: "validation failed: name is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			if tt.detail == "" {
				Write(recorder, tt.code)
			} else {
				Write(recorder, tt.code, tt.detail)
			}
			require.Equal(t, tt.wantStatus, recorder.Code, "status")
			var response openapi.Error
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), "decode response")
			require.Equal(t, tt.code, response.Code, "response = %+v", response)
			require.Equal(t, tt.wantMessage, response.Error, "response = %+v", response)
		})
	}
}

func TestBodyMatchesWriteShape(t *testing.T) {
	body := Body(openapi.ErrorCodeServiceUnavailable, "event stream unavailable")
	if body.Code != openapi.ErrorCodeServiceUnavailable ||
		body.Error != "service unavailable: event stream unavailable" {
		t.Fatalf("Body = %+v, want service unavailable with detail", body)
	}
	opaque := Body(openapi.ErrorCodeInternalError)
	require.Equal(t, openapi.ErrorCodeInternalError, opaque.Code, "Body(internal) = %+v, want opaque base message", opaque)
	require.Equal(t, "internal server error", opaque.Error, "Body(internal) = %+v, want opaque base message", opaque)
}

func TestUnknownCodeIsOpaque(t *testing.T) {
	got := FromCode(openapi.ErrorCode("unknown_code"), "sensitive detail")
	if got.Status != http.StatusInternalServerError || got.Code != openapi.ErrorCodeInternalError ||
		got.Message != "internal server error" {
		t.Fatalf("FromCode(unknown) = %+v, want opaque internal error", got)
	}
}

func TestWithIssuesWritesFieldLevelIssues(t *testing.T) {
	line := 4
	err := WithIssues(openapi.ErrorCodeInvalidRequest, "agent config is invalid: model.name: required field is missing",
		[]openapi.AgentConfigErrorIssue{{Path: "/model/name", Message: "required field is missing", Line: &line}})
	recorder := httptest.NewRecorder()
	WriteError(recorder, err)
	require.Equal(t, http.StatusBadRequest, recorder.Code, "status")
	var response openapi.Error
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), "decode response")
	require.Equal(t, "invalid request: agent config is invalid: model.name: required field is missing", response.Error,
		"message")
	require.NotNil(t, response.Issues, "issues")
	require.Len(t, *response.Issues, 1, "issues")
	issue := (*response.Issues)[0]
	if issue.Path != "/model/name" || issue.Line == nil || *issue.Line != 4 || issue.Column != nil {
		t.Fatalf("issue = %+v", issue)
	}
	require.Nil(t, Body(openapi.ErrorCodeInvalidRequest, "x").Issues, "issue-less body should omit issues")
}

func TestAgentBacklogFullError(t *testing.T) {
	got := FromError(fmt.Errorf("receive content: %w", storeerr.ErrAgentBacklogFull))
	require.Equal(t, http.StatusConflict, got.Status)
	require.Equal(t, openapi.ErrorCodeAgentBacklogFull, got.Code)
	require.Equal(t, storeerr.AgentBacklogFullMessage, got.Message)
}

func TestAgentWriteQueueFullError(t *testing.T) {
	got := ProjectScoped(fmt.Errorf("submit tool result: %w", storeerr.ErrAgentWriteQueueFull))
	require.Equal(t, http.StatusTooManyRequests, got.Status)
	require.Equal(t, openapi.ErrorCodeRateLimited, got.Code)
}
