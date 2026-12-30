package anthropicmessages

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"

	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

const anthropicMessagesRequestBodyLimit = 32_000_000 - 1024

// https://platform.claude.com/docs/en/build-with-claude/vision#request-limits
const (
	anthropicMessagesImageBase64Limit = 10_000_000
	anthropicBedrockImageBase64Limit  = 5_000_000
)

func imageBase64Limit(provider model.ProviderRoute) int {
	if provider.IsBedrock() {
		return anthropicBedrockImageBase64Limit
	}
	return anthropicMessagesImageBase64Limit
}

func (c Client) prepareWithinRequestBodyLimit(
	ctx context.Context,
	input model.PrepareInput,
	limit int,
) (model.PreparedRequest, error) {
	return c.buildWithinRequestBodyLimit(ctx, input, limit, c.routeClient().Prepare)
}

func (c Client) buildWithinRequestBodyLimit(
	ctx context.Context,
	input model.PrepareInput,
	limit int,
	build func(context.Context, model.PrepareInput) (model.PreparedRequest, error),
) (model.PreparedRequest, error) {
	imageLimit := imageBase64Limit(c.providerRoute())
	occurrences := mediaOccurrences(input.Context, imageLimit)
	historical := occurrences[:0]
	for _, occurrence := range occurrences {
		if !occurrence.Opening {
			historical = append(historical, occurrence)
			continue
		}
		media := occurrence.Media
		if media.Kind == modelcontext.AttachmentKindImage && media.ExceedsBase64Limit(imageLimit) {
			return model.PreparedRequest{}, route.SetupError{
				Kind: model.ErrorKindInvalidRequest,
				Err: fmt.Errorf("current image %s exceeds Anthropic's %d byte base64 image limit",
					occurrence.Media.ArtifactID, imageLimit),
			}
		}
	}
	omittedArtifacts := map[string]bool{}
	oversizedBodyBytes := 0
	for {
		prepared, err := build(ctx, input)
		if err != nil {
			return model.PreparedRequest{}, err
		}
		if limit <= 0 || len(prepared.Body) <= limit {
			logent.ModelRequestMediaOmittedForBodyLimit(
				ctx,
				len(omittedArtifacts),
				oversizedBodyBytes,
				limit,
			)
			prepared.MediaPrunedForBodyLimit = len(omittedArtifacts) > 0
			return prepared, nil
		}
		if len(historical) == 0 {
			return model.PreparedRequest{}, route.SetupError{
				Kind: model.ErrorKindInvalidRequest,
				Err: fmt.Errorf(
					"anthropic-messages request body exceeds the %d byte provider limit",
					limit,
				),
			}
		}
		if oversizedBodyBytes == 0 {
			oversizedBodyBytes = len(prepared.Body)
			input.Context.Messages = slices.Clone(input.Context.Messages)
			input.Context.ToolResults = slices.Clone(input.Context.ToolResults)
		}
		occurrence := historical[0]
		historical = historical[1:]
		if err := modelcontext.ReplaceMediaOccurrenceWithText(&input.Context, occurrence.Ref); err != nil {
			return model.PreparedRequest{}, route.SetupError{Err: err}
		}
		omittedArtifacts[occurrence.Media.ArtifactID] = true
	}
}

func (p protocol) ProjectMedia(bundle modelcontext.Bundle) ([]modelcontext.RenderedMedia, model.ImageModels) {
	provider := p.client.providerRoute()
	occurrences := mediaOccurrences(bundle, imageBase64Limit(provider))
	if len(occurrences) == 0 {
		return nil, model.ImageModels{}
	}
	models := provider.ImageModels(p.client.APIVariantOptions)
	var rendered []modelcontext.RenderedMedia
	for _, occurrence := range occurrences {
		item := occurrence.Media
		representation := modelcontext.MediaRepresentationInline
		if modelcontext.IsTextDocumentMediaType(item.MediaType) {
			representation = modelcontext.MediaRepresentationInlineText
		}
		rendered = append(rendered, modelcontext.RenderedMedia{
			Occurrence: occurrence.Ref, Opening: occurrence.Opening, Media: item, Representation: representation,
		})
	}
	return rendered, models
}

func mediaOccurrences(bundle modelcontext.Bundle, imageLimit int) []modelcontext.ResolvedMediaOccurrence {
	var rendered []modelcontext.ResolvedMediaOccurrence
	for _, occurrence := range modelcontext.ResolvedMediaOccurrences(bundle) {
		if occurrence.MessageRole != modelprotocol.RoleUser && !occurrence.IsToolResult() {
			continue
		}
		media := occurrence.Media
		if media.Kind == modelcontext.AttachmentKindImage {
			if !occurrence.Opening && media.ExceedsBase64Limit(imageLimit) {
				continue
			}
		} else if media.MediaType != "application/pdf" && !modelcontext.IsTextDocumentMediaType(media.MediaType) {
			continue
		}
		rendered = append(rendered, occurrence)
	}
	return rendered
}

type mediaBlock struct {
	CacheControl *CacheControl `json:"cache_control,omitempty"`
	Type         string        `json:"type"`
	Source       mediaSource   `json:"source"`
}

type mediaSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      any    `json:"data"`
}

func anthropicMediaBlock(media modelcontext.RenderedMedia) (mediaBlock, bool) {
	resolved := media.Media
	switch {
	case resolved.Kind == modelcontext.AttachmentKindImage:
		return mediaBlock{
			Type: "image",
			Source: mediaSource{
				Type:      "base64",
				MediaType: resolved.MediaType,
				Data:      media.InlineData(base64.StdEncoding.EncodeToString(resolved.Data)),
			},
		}, true
	case resolved.MediaType == "application/pdf":
		return mediaBlock{
			Type: "document",
			Source: mediaSource{
				Type:      "base64",
				MediaType: resolved.MediaType,
				Data:      media.InlineData(base64.StdEncoding.EncodeToString(resolved.Data)),
			},
		}, true
	case modelcontext.IsTextDocumentMediaType(resolved.MediaType):
		return mediaBlock{
			Type:   "document",
			Source: mediaSource{Type: "text", MediaType: "text/plain", Data: string(resolved.Data)},
		}, true
	default:
		return mediaBlock{}, false
	}
}
