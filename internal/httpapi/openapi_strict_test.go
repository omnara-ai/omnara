package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/stretchr/testify/require"
)

func TestWriteOpenAPIRequestErrorClassifiesOversizedBody(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantCode    openapi.ErrorCode
		wantMessage string
	}{
		{
			name:        "oversized body",
			err:         &http.MaxBytesError{Limit: 1048576},
			wantStatus:  http.StatusRequestEntityTooLarge,
			wantCode:    openapi.ErrorCodeRequestTooLarge,
			wantMessage: "request too large",
		},
		{
			name:        "wrapped oversized body",
			err:         fmt.Errorf("decode request body: %w", &http.MaxBytesError{Limit: 1048576}),
			wantStatus:  http.StatusRequestEntityTooLarge,
			wantCode:    openapi.ErrorCodeRequestTooLarge,
			wantMessage: "request too large",
		},
		{
			name:        "malformed body",
			err:         fmt.Errorf("field is required"),
			wantStatus:  http.StatusBadRequest,
			wantCode:    openapi.ErrorCodeValidationFailed,
			wantMessage: "validation failed: field is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
			writeOpenAPIRequestError(recorder, req, tt.err, "")
			require.Equal(t, tt.wantStatus, recorder.Code, "status")
			var response openapi.Error
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), "decode response")
			require.Equal(t, tt.wantCode, response.Code, "response = %+v", response)
			require.Equal(t, tt.wantMessage, response.Error, "response = %+v", response)
		})
	}
}
