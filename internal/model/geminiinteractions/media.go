package geminiinteractions

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

const (
	geminiInteractionsRequestBodyLimit = 20_000_000 - 1024
	minAudioTokenEstimate              = 256
)

func (c Client) prepareWithinRequestBodyLimit(
	ctx context.Context,
	input model.PrepareInput,
	limit int,
) (model.PreparedRequest, error) {
	routeClient := c.routeClient()
	contextCloned := false
	omittedArtifacts := map[string]bool{}
	oversizedBodyBytes := 0
	cloneContext := func() {
		if contextCloned {
			return
		}
		input.Context.Messages = append([]modelcontext.Message(nil), input.Context.Messages...)
		input.Context.ToolResults = append([]modelcontext.ToolResultRef(nil), input.Context.ToolResults...)
		contextCloned = true
	}
	for {
		prepared, err := routeClient.Prepare(ctx, input)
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
			return prepared, nil
		}
		if oversizedBodyBytes == 0 {
			oversizedBodyBytes = len(prepared.Body)
		}
		occurrence, found := c.oldestOmittableMediaOccurrence(input.Context)
		if !found {
			return model.PreparedRequest{}, route.SetupError{
				Kind: model.ErrorKindInvalidRequest,
				Err: fmt.Errorf(
					"gemini-interactions request body exceeds the %d byte provider limit",
					limit,
				),
			}
		}
		cloneContext()
		if err := modelcontext.ReplaceMediaOccurrenceWithText(&input.Context, occurrence.Ref); err != nil {
			return model.PreparedRequest{}, route.SetupError{Err: err}
		}
		omittedArtifacts[occurrence.Media.ArtifactID] = true
	}
}

func (c Client) oldestOmittableMediaOccurrence(
	bundle modelcontext.Bundle,
) (modelcontext.ResolvedMediaOccurrence, bool) {
	for _, occurrence := range c.mediaOccurrences(bundle) {
		if !occurrence.Opening {
			return occurrence, true
		}
	}
	return modelcontext.ResolvedMediaOccurrence{}, false
}

func (p protocol) ProjectRenderedMedia(bundle modelcontext.Bundle) []modelcontext.RenderedMedia {
	var rendered []modelcontext.RenderedMedia
	for _, occurrence := range p.client.mediaOccurrences(bundle) {
		item := occurrence.Media
		tokenEstimate := 0
		representation := modelcontext.MediaRepresentationInline
		switch item.Kind {
		case modelcontext.AttachmentKindImage:
			tokenEstimate = model.GeminiImageTokenEstimateForModel(p.client.ProviderModelSlug, item)
		case modelcontext.AttachmentKindAudio:
			tokenEstimate = audioTokenEstimate(item)
		case modelcontext.AttachmentKindDocument:
			if rendersAsText(item) {
				representation = modelcontext.MediaRepresentationInlineText
			}
		}
		rendered = append(rendered, modelcontext.RenderedMedia{
			Occurrence:     occurrence.Ref,
			Media:          item,
			Representation: representation,
			TokenEstimate:  tokenEstimate,
		})
	}
	return rendered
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

func (c Client) renderableMedia(
	media map[string]modelcontext.ResolvedMedia,
) map[string]modelcontext.ResolvedMedia {
	out := make(map[string]modelcontext.ResolvedMedia, len(media))
	for id, resolved := range media {
		if len(resolved.Data) == 0 && !rendersAsText(resolved) {
			continue
		}
		switch resolved.Kind {
		case modelcontext.AttachmentKindImage:
			if !sendsUserImage(resolved) {
				continue
			}
		case modelcontext.AttachmentKindDocument:
			if !rendersAsDocument(resolved) {
				continue
			}
		case modelcontext.AttachmentKindAudio:
			if !c.sendsAudio(resolved) {
				continue
			}
		default:
			continue
		}
		out[id] = resolved
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mediaContent struct {
	Type     string `json:"type"`
	MIMEType string `json:"mime_type"`
	Data     string `json:"data"`
}

func interactionMediaContent(resolved modelcontext.ResolvedMedia, isToolResult bool) (any, bool) {
	if rendersAsText(resolved) {
		text := string(resolved.Data)
		if resolved.Filename != "" {
			text = "File: " + strconv.Quote(resolved.Filename) + "\n\n" + text
		}
		return textContent{Type: "text", Text: text}, true
	}
	switch resolved.Kind {
	case modelcontext.AttachmentKindImage:
		if isToolResult && !sendsToolResultImage(resolved) {
			return nil, false
		}
		if !isToolResult && !sendsUserImage(resolved) {
			return nil, false
		}
		return mediaContent{
			Type:     "image",
			MIMEType: resolved.MediaType,
			Data:     base64.StdEncoding.EncodeToString(resolved.Data),
		}, true
	case modelcontext.AttachmentKindAudio:
		if isToolResult {
			return nil, false
		}
		mimeType := resolved.MediaType
		if mimeType == "audio/mp4" {
			mimeType = "audio/m4a"
		}
		return mediaContent{
			Type:     "audio",
			MIMEType: mimeType,
			Data:     base64.StdEncoding.EncodeToString(resolved.Data),
		}, true
	case modelcontext.AttachmentKindDocument:
		if resolved.MediaType != "application/pdf" {
			return nil, false
		}
		return mediaContent{
			Type:     "document",
			MIMEType: resolved.MediaType,
			Data:     base64.StdEncoding.EncodeToString(resolved.Data),
		}, true
	default:
		return nil, false
	}
}
