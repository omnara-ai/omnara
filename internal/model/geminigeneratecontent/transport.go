package geminigeneratecontent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
)

type geminiEndpoint struct {
	BaseURL           string
	Path              string
	ProviderModelSlug string
}

func (e geminiEndpoint) resolvedBaseURL() string {
	baseURL := strings.TrimRight(strings.TrimSpace(e.BaseURL), "/")
	if baseURL == "" {
		return defaultBaseURL
	}
	return baseURL
}

func (e geminiEndpoint) URL() (string, error) {
	baseURL := e.resolvedBaseURL()
	if baseURL == "" {
		return "", route.SetupError{Err: errors.New("model endpoint base URL is required")}
	}
	modelSlug := normalizedModelSlug(e.ProviderModelSlug)
	if modelSlug == "" {
		return "", route.SetupError{Err: errors.New("gemini-generate-content provider model slug is required")}
	}
	path := strings.TrimSpace(e.Path)
	if path == "" {
		return "", route.SetupError{Err: errors.New("model endpoint path is required")}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	escapedModel, err := escapeModelSlug(modelSlug)
	if err != nil {
		return "", route.SetupError{Err: err}
	}
	switch {
	case strings.Contains(path, "{model}"):
		path = strings.ReplaceAll(path, "{model}", escapedModel)
		if !strings.Contains(path, ":streamGenerateContent") && !strings.Contains(path, ":generateContent") {
			path += ":streamGenerateContent"
		}
	case strings.Contains(path, ":streamGenerateContent") || strings.Contains(path, ":generateContent"):
		return "", route.SetupError{
			Err: errors.New(
				"gemini-generate-content endpoint_path with :generateContent or :streamGenerateContent must include {model}",
			),
		}
	default:
		path = strings.TrimRight(path, "/") + "/" + escapedModel + ":streamGenerateContent"
	}
	endpoint := baseURL + path
	if strings.HasSuffix(path, ":streamGenerateContent") {
		endpoint += "?alt=sse"
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", route.SetupError{Err: fmt.Errorf("model endpoint URL is invalid: %w", err)}
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", route.SetupError{Err: fmt.Errorf("model endpoint URL must use http or https: %s", endpoint)}
	}
	if parsed.Host == "" {
		return "", route.SetupError{Err: fmt.Errorf("model endpoint URL must include a host: %s", endpoint)}
	}
	return endpoint, nil
}

func normalizedModelSlug(slug string) string {
	slug = strings.TrimSpace(slug)
	return strings.TrimPrefix(slug, "models/")
}

func escapeModelSlug(slug string) (string, error) {
	segments := strings.Split(slug, "/")
	escaped := make([]string, len(segments))
	for i, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("gemini-generate-content provider model slug %q is invalid", slug)
		}
		escaped[i] = url.PathEscape(segment)
	}
	return strings.Join(escaped, "/"), nil
}

func (c Client) endpoint() geminiEndpoint {
	return geminiEndpoint{
		BaseURL:           c.BaseURL,
		Path:              c.EndpointPath,
		ProviderModelSlug: c.ProviderModelSlug,
	}
}

func (c Client) routeClient() route.Client {
	return route.Client{
		ProviderModelSlug: c.RequestedProviderModelSlug(),
		ModelCapabilities: c.ModelCapabilities,
		Endpoint:          c.endpoint(),
		Auth:              c.Auth,
		Credentials:       c.Credentials,
		Transport: route.HTTPTransport{
			Client:      c.HTTPClient,
			Method:      http.MethodPost,
			IdleTimeout: c.IdleTimeout,
		},
		Protocol: protocol{client: c},
	}
}

func (c Client) Prepare(ctx context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	if strings.TrimSpace(c.EndpointPath) == "" {
		return model.PreparedRequest{}, route.SetupError{Err: errors.New("model endpoint path is required")}
	}
	return c.prepareWithinRequestBodyLimit(ctx, input, geminiGenerateContentRequestBodyLimit)
}

func (c Client) Respond(ctx context.Context, input model.Request) (model.Response, error) {
	if strings.TrimSpace(c.EndpointPath) == "" {
		return model.Response{}, route.SetupError{Err: errors.New("model endpoint path is required")}
	}
	return c.routeClient().RespondStream(ctx, input)
}
