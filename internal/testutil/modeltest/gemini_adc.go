package modeltest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/omnara-ai/omnara/internal/model/route"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const googleCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

type LiveGeminiADC struct {
	TokenSource  oauth2.TokenSource
	BaseURL      string
	EndpointPath string
	ModelSlug    string
	ProjectID    string
	QuotaProject string
}

type tokenSourceAuth struct {
	tokenSource oauth2.TokenSource
	headers     map[string]string
}

func (a tokenSourceAuth) Apply(req *http.Request) error {
	if a.tokenSource == nil {
		return errors.New("oauth2 token source is required")
	}
	token, err := a.tokenSource.Token()
	if err != nil {
		return fmt.Errorf("fetch oauth2 access token: %w", err)
	}
	accessToken := strings.TrimSpace(token.AccessToken)
	if accessToken == "" {
		return errors.New("oauth2 access token is empty")
	}
	if !httpguts.ValidHeaderFieldValue(accessToken) {
		return errors.New("oauth2 access token is not a valid header value")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	for key, value := range a.headers {
		if key == "" || value == "" {
			continue
		}
		if !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
			return fmt.Errorf("invalid oauth2 header %q", key)
		}
		req.Header.Set(key, value)
	}
	return nil
}

func ResolveLiveGeminiADC(ctx context.Context) (LiveGeminiADC, error) {
	creds, err := findLiveGoogleCredentials(ctx)
	if err != nil {
		return LiveGeminiADC{}, err
	}
	quotaFromJSON := quotaProjectFromCredentialsJSON(creds.JSON)
	projectID := strings.TrimSpace(cmp.Or(
		os.Getenv("GOOGLE_CLOUD_PROJECT"),
		os.Getenv("GCLOUD_PROJECT"),
		creds.ProjectID,
		quotaFromJSON,
	))
	quotaProject := strings.TrimSpace(cmp.Or(
		os.Getenv("GOOGLE_CLOUD_QUOTA_PROJECT"),
		quotaFromJSON,
	))
	baseURL, endpointPath := resolveLiveGeminiEndpoint(
		os.Getenv("GEMINI_BASE_URL"),
		os.Getenv("GEMINI_ENDPOINT_PATH"),
		projectID,
		os.Getenv("GOOGLE_CLOUD_LOCATION"),
	)
	modelSlug := strings.TrimSpace(cmp.Or(
		os.Getenv("GEMINI_LIVE_MODEL"),
		LiveGeminiProviderModelSlug,
	))
	return LiveGeminiADC{
		TokenSource:  creds.TokenSource,
		BaseURL:      baseURL,
		EndpointPath: endpointPath,
		ModelSlug:    modelSlug,
		ProjectID:    projectID,
		QuotaProject: quotaProject,
	}, nil
}

func (a LiveGeminiADC) Headers() map[string]string {
	if a.QuotaProject == "" {
		return nil
	}
	return map[string]string{"x-goog-user-project": a.QuotaProject}
}

func (a LiveGeminiADC) Auth() route.Auth {
	return tokenSourceAuth{
		tokenSource: a.TokenSource,
		headers:     a.Headers(),
	}
}

func (a LiveGeminiADC) AccessToken() (string, error) {
	if a.TokenSource == nil {
		return "", errors.New("google ADC token source is required")
	}
	token, err := a.TokenSource.Token()
	if err != nil {
		return "", fmt.Errorf("fetch Google ADC access token: %w", err)
	}
	accessToken := strings.TrimSpace(token.AccessToken)
	if accessToken == "" {
		return "", errors.New("google ADC returned an empty access token")
	}
	return accessToken, nil
}

func findLiveGoogleCredentials(ctx context.Context) (*google.Credentials, error) {
	if rawJSON := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS_JSON")); rawJSON != "" {
		credType, err := parseGoogleCredentialsType([]byte(rawJSON))
		if err != nil {
			return nil, fmt.Errorf("GOOGLE_APPLICATION_CREDENTIALS_JSON: %w", err)
		}
		creds, err := google.CredentialsFromJSONWithType(ctx, []byte(rawJSON), credType, googleCloudPlatformScope)
		if err != nil {
			return nil, fmt.Errorf("load GOOGLE_APPLICATION_CREDENTIALS_JSON: %w", err)
		}
		return creds, nil
	}
	creds, err := google.FindDefaultCredentials(ctx, googleCloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("find Google Application Default Credentials: %w", err)
	}
	return creds, nil
}

func parseGoogleCredentialsType(raw []byte) (google.CredentialsType, error) {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return "", fmt.Errorf("invalid credentials JSON: %w", err)
	}
	switch google.CredentialsType(strings.TrimSpace(header.Type)) {
	case google.ServiceAccount:
		return google.ServiceAccount, nil
	case google.AuthorizedUser:
		return google.AuthorizedUser, nil
	case google.ExternalAccount:
		return google.ExternalAccount, nil
	case google.ImpersonatedServiceAccount:
		return google.ImpersonatedServiceAccount, nil
	default:
		return "", fmt.Errorf("unsupported Google credentials type %q", header.Type)
	}
}

func quotaProjectFromCredentialsJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var fields struct {
		QuotaProjectID string `json:"quota_project_id"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	return strings.TrimSpace(fields.QuotaProjectID)
}

func resolveLiveGeminiEndpoint(baseURL, endpointPath, projectID, location string) (string, string) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	endpointPath = strings.TrimSpace(endpointPath)
	if baseURL != "" {
		if endpointPath == "" {
			if strings.Contains(strings.ToLower(baseURL), "aiplatform.googleapis.com") {
				endpointPath = "/publishers/google/models"
			} else {
				endpointPath = "/models"
			}
		}
		return baseURL, endpointPath
	}
	if projectID != "" {
		location = strings.TrimSpace(location)
		if location == "" {
			location = "global"
		}
		escapedProject := url.PathEscape(projectID)
		escapedLocation := url.PathEscape(location)
		if strings.EqualFold(location, "global") {
			baseURL = fmt.Sprintf(
				"https://aiplatform.googleapis.com/v1/projects/%s/locations/global",
				escapedProject,
			)
		} else {
			baseURL = fmt.Sprintf(
				"https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s",
				escapedLocation,
				escapedProject,
				escapedLocation,
			)
		}
		if endpointPath == "" {
			endpointPath = "/publishers/google/models"
		}
		return baseURL, endpointPath
	}
	if endpointPath == "" {
		endpointPath = "/models"
	}
	return "https://generativelanguage.googleapis.com/v1beta", endpointPath
}
