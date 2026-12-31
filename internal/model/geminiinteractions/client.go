package geminiinteractions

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

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1"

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
}

var _ modelcontext.MediaProjector = Client{}
var _ model.Client = Client{}

func (c Client) RequestedProviderModelSlug() string {
	return c.ProviderModelSlug
}

func (c Client) APIFormat() modelprotocol.APIFormat {
	return modelprotocol.APIFormatGeminiInteractions
}

func (c Client) ModelAPIVariant() modelprotocol.APIVariant {
	return normalizeAPIVariant(c.APIVariant)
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
	run    *continuationRun
}

func (p protocol) APIFormat() modelprotocol.APIFormat {
	return modelprotocol.APIFormatGeminiInteractions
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
