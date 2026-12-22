package openairesponses

import (
	"encoding/base64"
	"strconv"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

type responsesContentType string

const (
	responsesContentTypeInputText  responsesContentType = "input_text"
	responsesContentTypeOutputText responsesContentType = "output_text"
	responsesContentTypeInputImage responsesContentType = "input_image"
	responsesContentTypeInputFile  responsesContentType = "input_file"
)

func (p protocol) ProjectRenderedMedia(bundle modelcontext.Bundle) []modelcontext.RenderedMedia {
	occurrences := modelcontext.ResolvedMediaOccurrences(bundle)
	if len(occurrences) == 0 {
		return nil
	}
	route := model.ProviderRouteForClient(p.client, p.client.endpoint().ResolvedBaseURL())
	models := route.ImageModels(p.client.APIVariantOptions)
	var rendered []modelcontext.RenderedMedia
	for _, occurrence := range occurrences {
		item := occurrence.Media
		kind, ok := modelcontext.AttachmentKindForMediaType(item.MediaType)
		if !ok || kind == modelcontext.AttachmentKindAudio {
			continue
		}
		if occurrence.MessageRole != modelprotocol.RoleUser && !occurrence.IsToolResult() {
			continue
		}
		if item.Kind == modelcontext.AttachmentKindImage {
			rendered = append(rendered, models.RenderImage(occurrence))
			continue
		}
		representation := modelcontext.MediaRepresentationInline
		if rendersAsInputText(item) {
			representation = modelcontext.MediaRepresentationInlineText
		}
		rendered = append(rendered, modelcontext.RenderedMedia{
			Occurrence: occurrence.Ref, Media: item, Representation: representation,
		})
	}
	return rendered
}

func openaiMediaPart(media modelcontext.RenderedMedia) (map[string]any, bool) {
	resolved := media.Media
	if rendersAsInputText(resolved) {
		text := string(resolved.Data)
		if resolved.Filename != "" {
			text = "File: " + strconv.Quote(resolved.Filename) + "\n\n" + text
		}
		return map[string]any{"type": responsesContentTypeInputText, "text": text}, true
	}
	dataMediaType := resolved.MediaType
	if dataMediaType == "text/tab-separated-values" {
		dataMediaType = "text/tsv"
	}
	dataURL := media.InlineData("data:" + dataMediaType + ";base64," + base64.StdEncoding.EncodeToString(resolved.Data))
	switch resolved.Kind {
	case modelcontext.AttachmentKindImage:
		return map[string]any{"type": responsesContentTypeInputImage, "image_url": dataURL}, true
	case modelcontext.AttachmentKindDocument:
		return map[string]any{
			"type":      responsesContentTypeInputFile,
			"filename":  modelcontext.MediaFilename(resolved.Filename, resolved.MediaType),
			"file_data": dataURL,
		}, true
	default:
		return nil, false
	}
}

func rendersAsInputText(resolved modelcontext.ResolvedMedia) bool {
	return modelcontext.IsTextDocumentMediaType(resolved.MediaType) &&
		(len(resolved.Data) == 0 || utf8.Valid(resolved.Data))
}

func renderOpenAIContent(
	parts []modelcontext.ContentBlock,
	textType responsesContentType,
) []any {
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		if part.Media != nil {
			if block, ok := openaiMediaPart(*part.Media); ok {
				if ref := modelcontext.ArtifactPublicID(part.ArtifactID); ref != "" {
					out = append(out, map[string]any{"type": textType, "text": "artifact_id: " + ref})
				}
				out = append(out, block)
				continue
			}
		}
		if text := part.VisibleText(); text != "" {
			out = append(out, map[string]any{"type": textType, "text": text})
		}
	}
	return out
}
