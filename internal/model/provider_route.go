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

func (r ProviderRoute) isBedrock() bool {
	return r.APIVariant == modelprotocol.APIVariantBedrock ||
		modelprotocol.ParseBedrockHost(hostname(r.BaseURL)).Service != ""
}

type ImageModels struct {
	slugs             []string
	anthropicMessages bool
	multiModel        bool
	maxImageBytes     int
}

// https://platform.claude.com/docs/en/build-with-claude/vision#request-limits
const (
	anthropicImageBytes = 10_000_000 / 4 * 3
	bedrockImageBytes   = 5_000_000 / 4 * 3
)

func (r ProviderRoute) ImageModels(options json.RawMessage) ImageModels {
	router := r.isOpenRouter()
	if !router && r.APIFormat == modelprotocol.APIFormatAnthropicMessages {
		m := ImageModels{slugs: []string{r.ProviderModelSlug}, anthropicMessages: true}
		switch {
		case r.isBedrock():
			m.maxImageBytes = bedrockImageBytes
		case IsAnthropicHost(r.BaseURL), IsClaudeFamilyModelSlug(r.ProviderModelSlug):
			m.maxImageBytes = anthropicImageBytes
		}
		return m
	}

	slugs := []string{r.ProviderModelSlug}
	if router {
		slugs = r.openRouterModels(options)
	}
	auto := slices.ContainsFunc(slugs, isAutoRouter)
	m := ImageModels{slugs: slugs, multiModel: auto || len(slugs) > 1}
	if auto || slices.ContainsFunc(slugs, IsClaudeFamilyModelSlug) {
		m.maxImageBytes = bedrockImageBytes
	}
	return m
}

// https://openrouter.ai/docs/guides/routing/routers/auto-router
func isAutoRouter(slug string) bool {
	name, _, _ := strings.Cut(normalizedProviderModelSlug(slug), ":")
	return name == "openrouter/auto" || name == "openrouter/auto-code" || name == "openrouter/auto-beta"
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
