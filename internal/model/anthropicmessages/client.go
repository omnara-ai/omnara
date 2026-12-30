package anthropicmessages

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

const APIVersion = "2023-06-01"

const thinkingBindingControlsBeta = "thinking-binding-controls-2026-08-01"

const midConversationOutputConfigBeta = "mid-conversation-output-config-2026-07-01"

type Client struct {
	ModelProviderConfigID string
	Auth                  route.Auth
	Credentials           []route.Auth
	BaseURL               string
	EndpointPath          string
	ProviderModelSlug     string
	HTTPClient            *http.Client
	IdleTimeout           time.Duration
	ModelCapabilities     model.Capabilities
	APIVariant            modelprotocol.APIVariant
	APIVariantOptions     json.RawMessage
	BedrockGateway        bool
}

var _ modelcontext.MediaProjector = Client{}
var _ model.Client = Client{}

func (c Client) RequestedProviderModelSlug() string {
	return c.ProviderModelSlug
}

func (c Client) APIFormat() modelprotocol.APIFormat {
	return modelprotocol.APIFormatAnthropicMessages
}

func (c Client) ModelAPIVariant() modelprotocol.APIVariant {
	return normalizeAPIVariant(c.APIVariant)
}

func (c Client) supportsThinkingBindingControls() bool {
	return model.IsClaudeFamilyModelSlug(c.ProviderModelSlug)
}

// Bedrock InvokeModel takes betas in the body rather than a header.
func (c Client) supportsPerMessageEffort() bool {
	if c.BedrockGateway || c.ModelAPIVariant() != modelprotocol.APIVariantDefault {
		return false
	}
	if model.IsOpenRouterHost(c.endpoint().ResolvedBaseURL()) {
		return model.OpenRouterSupportsConfigurationUpdate(c.ProviderModelSlug)
	}
	return model.ClaudeSupportsPerMessageEffort(c.ProviderModelSlug)
}

func (c Client) providerRoute() model.ProviderRoute {
	r := model.ProviderRouteForClient(c, c.endpoint().ResolvedBaseURL())
	r.BedrockGateway = c.BedrockGateway
	return r
}

func (c Client) Capabilities() model.Capabilities {
	return c.ModelCapabilities
}

func (c Client) ProjectRenderedMedia(bundle modelcontext.Bundle) []modelcontext.RenderedMedia {
	media, _ := (protocol{client: c}).ProjectMedia(bundle)
	return media
}

type protocol struct {
	client Client
}

func (p protocol) APIFormat() modelprotocol.APIFormat {
	return modelprotocol.APIFormatAnthropicMessages
}

func (p protocol) ModelAPIVariant() modelprotocol.APIVariant {
	return p.client.ModelAPIVariant()
}

func normalizeAPIVariant(value modelprotocol.APIVariant) modelprotocol.APIVariant {
	value = modelprotocol.APIVariant(strings.TrimSpace(string(value)))
	if value == "" {
		return modelprotocol.APIVariantDefault
	}
	return value
}
