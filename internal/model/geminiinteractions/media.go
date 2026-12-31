package geminiinteractions

import (
	"encoding/base64"
	"strconv"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

const minAudioTokenEstimate = 256

func (p protocol) ProjectMedia(bundle modelcontext.Bundle) ([]modelcontext.RenderedMedia, model.ImageModels) {
	occurrences := p.client.mediaOccurrences(bundle)
	if len(occurrences) == 0 {
		return nil, model.ImageModels{}
	}
	route := model.ProviderRouteForClient(p.client, p.client.endpoint().ResolvedBaseURL())
	rendered := make([]modelcontext.RenderedMedia, 0, len(occurrences))
	for _, occurrence := range occurrences {
		item := occurrence.Media
		tokenEstimate := 0
		representation := modelcontext.MediaRepresentationInline
		switch item.Kind {
		case modelcontext.AttachmentKindAudio:
			tokenEstimate = audioTokenEstimate(item)
		case modelcontext.AttachmentKindDocument:
			if rendersAsText(item) {
				representation = modelcontext.MediaRepresentationInlineText
			}
		}
		rendered = append(rendered, modelcontext.RenderedMedia{
			Occurrence:     occurrence.Ref,
			Opening:        occurrence.Opening,
			Media:          item,
			Representation: representation,
			TokenEstimate:  tokenEstimate,
		})
	}
	return rendered, route.ImageModels(p.client.APIVariantOptions)
}

func (c Client) mediaOccurrences(bundle modelcontext.Bundle) []modelcontext.ResolvedMediaOccurrence {
	var rendered []modelcontext.ResolvedMediaOccurrence
	for _, occurrence := range modelcontext.ResolvedMediaOccurrences(bundle) {
		if occurrence.MessageRole != modelprotocol.RoleUser && !occurrence.IsToolResult() {
			continue
		}
		item := occurrence.Media
		switch item.Kind {
		case modelcontext.AttachmentKindImage:
			if occurrence.IsToolResult() {
				if !sendsToolResultImage(item) {
					continue
				}
			} else if !sendsUserImage(item) {
				continue
			}
		case modelcontext.AttachmentKindDocument:
			if !rendersAsDocument(item) {
				continue
			}
		case modelcontext.AttachmentKindAudio:
			if occurrence.IsToolResult() || !c.sendsAudio(item) {
				continue
			}
		default:
			continue
		}
		rendered = append(rendered, occurrence)
	}
	return rendered
}

func sendsUserImage(media modelcontext.ResolvedMedia) bool {
	switch media.MediaType {
	case "image/png", "image/jpeg", "image/webp", "image/heic", "image/heif",
		"image/gif", "image/bmp", "image/tiff":
		return true
	}
	return false
}

func sendsToolResultImage(media modelcontext.ResolvedMedia) bool {
	switch media.MediaType {
	case "image/png", "image/jpeg", "image/webp":
		return true
	}
	return false
}

func (c Client) sendsAudio(media modelcontext.ResolvedMedia) bool {
	if !c.ModelCapabilities.DeclaresInputModality(modelcontext.InputModalityAudio) {
		return false
	}
	switch media.MediaType {
	case "audio/wav", "audio/mpeg", "audio/mp3", "audio/mp4", "audio/aiff", "audio/aac", "audio/ogg", "audio/flac":
		return true
	}
	return false
}

func audioTokenEstimate(item modelcontext.ResolvedMedia) int {
	return max(minAudioTokenEstimate, int(item.SizeBytes/512))
}

func rendersAsText(resolved modelcontext.ResolvedMedia) bool {
	return modelcontext.IsTextDocumentMediaType(resolved.MediaType) &&
		(len(resolved.Data) == 0 || utf8.Valid(resolved.Data))
}

func rendersAsDocument(resolved modelcontext.ResolvedMedia) bool {
	return rendersAsText(resolved) || resolved.MediaType == "application/pdf"
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mediaContent struct {
	Type     string                      `json:"type"`
	MIMEType string                      `json:"mime_type"`
	Data     modelcontext.AccountedValue `json:"data"`
}

func interactionMediaContent(media modelcontext.RenderedMedia) (any, bool) {
	resolved := media.Media
	if rendersAsText(resolved) {
		text := string(resolved.Data)
		if resolved.Filename != "" {
			text = "File: " + strconv.Quote(resolved.Filename) + "\n\n" + text
		}
		return textContent{Type: "text", Text: text}, true
	}
	content := mediaContent{MIMEType: resolved.MediaType}
	switch resolved.Kind {
	case modelcontext.AttachmentKindImage:
		content.Type = "image"
	case modelcontext.AttachmentKindAudio:
		content.Type = "audio"
		if content.MIMEType == "audio/mp4" {
			content.MIMEType = "audio/m4a"
		}
	case modelcontext.AttachmentKindDocument:
		content.Type = "document"
	default:
		return nil, false
	}
	content.Data = media.InlineData(base64.StdEncoding.EncodeToString(resolved.Data))
	return content, true
}
