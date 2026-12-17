package geminiinteractions

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
)

func normalizedModelSlug(slug string) string {
	slug = strings.TrimSpace(slug)
	return strings.TrimPrefix(slug, "models/")
}

func (c Client) endpoint() route.StaticEndpoint {
	return route.StaticEndpoint{
		BaseURL:        c.BaseURL,
		DefaultBaseURL: defaultBaseURL,
		Path:           strings.TrimSpace(c.EndpointPath),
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
	return c.prepareWithinRequestBodyLimit(ctx, input, geminiInteractionsRequestBodyLimit)
}

func (c Client) Respond(ctx context.Context, input model.Request) (model.Response, error) {
	if strings.TrimSpace(c.EndpointPath) == "" {
		return model.Response{}, route.SetupError{Err: errors.New("model endpoint path is required")}
	}
	return c.routeClient().RespondStream(ctx, input)
}
