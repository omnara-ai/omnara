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
			prepared.MediaPrunedForBudget = prepared.MediaPrunedForBudget || len(omittedArtifacts) > 0
			return prepared, nil
		}
		oldest := slices.IndexFunc(prepared.RenderedMedia, func(part modelcontext.RenderedMedia) bool {
			return !part.Opening
		})
		if oldest < 0 {
			oldest = slices.IndexFunc(prepared.RenderedMedia, input.Context.IsExpandedPreview)
		}
		if oldest < 0 {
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
		part := prepared.RenderedMedia[oldest]
		if err := input.Context.OmitForBodyLimit(part); err != nil {
			return model.PreparedRequest{}, route.SetupError{Err: err}
		}
		omittedArtifacts[part.Media.ArtifactID] = true
	}
}

func (p protocol) ProjectMedia(bundle modelcontext.Bundle) ([]modelcontext.RenderedMedia, model.ImageModels) {
	occurrences := modelcontext.ResolvedMediaOccurrences(bundle)
	if len(occurrences) == 0 {
		return nil, model.ImageModels{}
	}
	models := p.client.providerRoute().ImageModels(p.client.APIVariantOptions)
	var rendered []modelcontext.RenderedMedia
	for _, occurrence := range occurrences {
		if occurrence.MessageRole != modelprotocol.RoleUser && !occurrence.IsToolResult() {
			continue
		}
		item := occurrence.Media
		if item.Kind != modelcontext.AttachmentKindImage && item.MediaType != "application/pdf" &&
			!modelcontext.IsTextDocumentMediaType(item.MediaType) {
			continue
		}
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
