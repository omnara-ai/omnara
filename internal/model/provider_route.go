package model

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type ProviderRoute struct {
	APIFormat         modelprotocol.APIFormat
	APIVariant        modelprotocol.APIVariant
	BaseURL           string
	ProviderModelSlug string
}

func ProviderRouteForClient(client Client, baseURL string) ProviderRoute {
	return ProviderRoute{
		APIFormat:         client.APIFormat(),
		APIVariant:        client.ModelAPIVariant(),
		BaseURL:           baseURL,
		ProviderModelSlug: client.RequestedProviderModelSlug(),
	}
}

func (r ProviderRoute) isOpenRouter() bool {
	return r.APIVariant == modelprotocol.APIVariantOpenRouter || IsOpenRouterHost(r.BaseURL)
}

func (r ProviderRoute) IsBedrock() bool {
	return r.APIVariant == modelprotocol.APIVariantBedrock ||
		modelprotocol.ParseBedrockHost(hostname(r.BaseURL)).Service != ""
}

type ImageModels struct {
	slugs             []string
	anthropicMessages bool
	multiModel        bool
}

func (r ProviderRoute) ImageModels(options json.RawMessage) ImageModels {
	router := r.isOpenRouter()
	if !router && r.APIFormat == modelprotocol.APIFormatAnthropicMessages {
		return ImageModels{slugs: []string{r.ProviderModelSlug}, anthropicMessages: true}
	}

	slugs := []string{r.ProviderModelSlug}
	if router {
		slugs = r.openRouterModels(options)
		for i, slug := range slugs {
			slugs[i], _, _ = strings.Cut(slug, "@preset/")
		}
	}
	dynamic := slices.ContainsFunc(slugs, func(slug string) bool {
		name, routed := strings.CutPrefix(normalizedProviderModelSlug(slug), "openrouter/")
		return slug == "" || routed && !strings.Contains(name, "/")
	})
	return ImageModels{slugs: slugs, multiModel: dynamic || len(slugs) > 1}
}

func (r ProviderRoute) openRouterModels(options json.RawMessage) []string {
	models := []string{r.ProviderModelSlug}
	var routing struct {
		Models    []string        `json:"models"`
		Fallbacks json.RawMessage `json:"fallbacks"`
	}
	if len(options) == 0 || json.Unmarshal(options, &routing) != nil {
		return models
	}
	if r.APIFormat == modelprotocol.APIFormatAnthropicMessages && len(routing.Fallbacks) != 0 {
		var fallbacks []struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(routing.Fallbacks, &fallbacks) != nil {
			return models
		}
		for _, fallback := range fallbacks {
			routing.Models = append(routing.Models, fallback.Model)
		}
	}
	for _, slug := range routing.Models {
		if slug = strings.TrimSpace(slug); slug != "" && !slices.Contains(models, slug) {
			models = append(models, slug)
		}
	}
	return models
}
