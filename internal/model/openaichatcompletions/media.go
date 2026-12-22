package openaichatcompletions

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
)

const (
	claudeImageBase64Limit = 5_000_000
	minAudioTokenEstimate  = 256
)

func (p protocol) ProjectRenderedMedia(bundle modelcontext.Bundle) []modelcontext.RenderedMedia {
	var rendered []modelcontext.RenderedMedia
	compat := p.client.compat()
	modelCandidates := []string{p.client.ProviderModelSlug}
	if compat.routesFallbackModels {
		modelCandidates = append(
			modelCandidates,
			openRouterFallbackModelSlugs(p.client.APIVariantOptions, p.client.ProviderModelSlug)...,
		)
	}
	servesClaude := slices.ContainsFunc(modelCandidates, isClaudeModelSlug)
	for _, occurrence := range modelcontext.ResolvedMediaOccurrences(bundle) {
		if occurrence.MessageRole != modelprotocol.RoleUser && !occurrence.IsToolResult() {
			continue
		}
		item := occurrence.Media
		if occurrence.IsToolResult() && item.Kind != modelcontext.AttachmentKindImage {
			continue
		}
		representation := modelcontext.MediaRepresentationInline
		tokenEstimate := 0
		routeParsed := compat.parsesPDFDocuments && item.MediaType == "application/pdf"
		switch item.Kind {
		case modelcontext.AttachmentKindImage:
			if servesClaude && !occurrence.Opening && item.ExceedsBase64Limit(claudeImageBase64Limit) {
				continue
			}
			tokenEstimate = model.OpenAIImageTokenEstimateForModels(modelCandidates, item)
		case modelcontext.AttachmentKindDocument:
			if !occurrence.Opening && item.MediaType == "application/pdf" && !routeParsed &&
				!p.client.ModelCapabilities.AllowsInputModality(modelcontext.InputModalityFile) {
				continue
			}
			if !rendersAsChatDocument(item) {
				continue
			}
			if rendersAsChatText(item) {
				representation = modelcontext.MediaRepresentationInlineText
			}
		case modelcontext.AttachmentKindAudio:
			if occurrence.IsToolResult() || !p.client.sendsAudio(compat, item) {
				continue
			}
			tokenEstimate = audioTokenEstimate(item)
		default:
			continue
		}
		rendered = append(rendered, modelcontext.RenderedMedia{
			Occurrence:         occurrence.Ref,
			Media:              item,
			Representation:     representation,
			RouteParsed:        routeParsed,
			TokenEstimate:      tokenEstimate,
			MultiModelEstimate: item.Kind == modelcontext.AttachmentKindImage && len(modelCandidates) > 1,
		})
	}
	return rendered
}

// Audio is sent as input_audio only when the model declares audio input and
// the API variant accepts the format; otherwise the model sees the artifact
// reference. Unlike other modalities, unspecified modalities do not allow
// audio: most models reject it, and a rejected clip stays in history.
func (c Client) sendsAudio(compat compat, media modelcontext.ResolvedMedia) bool {
	if !c.ModelCapabilities.DeclaresInputModality(modelcontext.InputModalityAudio) {
		return false
	}
	switch media.MediaType {
	case "audio/wav", "audio/mpeg":
		return true
	case "audio/mp4", "audio/flac":
		return compat.acceptsM4AAndFLACAudio
	}
	return false
}

func audioTokenEstimate(item modelcontext.ResolvedMedia) int {
	return max(minAudioTokenEstimate, int(item.SizeBytes/512))
}

func isClaudeModelSlug(slug string) bool {
	return strings.Contains(strings.ToLower(slug), "claude")
}

func openRouterFallbackModelSlugs(options json.RawMessage, primary string) []string {
	var decoded struct {
		Models []string `json:"models"`
	}
	if json.Unmarshal(options, &decoded) != nil {
		return nil
	}
	out := make([]string, 0, len(decoded.Models))
	for _, modelSlug := range decoded.Models {
		if modelSlug = strings.TrimSpace(modelSlug); modelSlug != "" && modelSlug != primary {
			out = append(out, modelSlug)
		}
	}
	return out
}

func userChatContentFromParts(parts []modelcontext.ContentBlock) any {
	blocks := make([]any, 0, len(parts))
	texts := make([]string, 0, len(parts))
	hasMedia := false
	for _, part := range parts {
		if part.Media != nil {
			if block, ok := chatMediaPart(*part.Media); ok {
				hasMedia = true
				if ref := modelcontext.ArtifactPublicID(part.ArtifactID); ref != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": "artifact_id: " + ref})
				}
				blocks = append(blocks, block)
				continue
			}
		}
		if text := part.VisibleText(); text != "" {
			texts = append(texts, text)
			blocks = append(blocks, map[string]any{"type": "text", "text": text})
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	if !hasMedia {
		return strings.Join(texts, "\n")
	}
	return blocks
}

func chatMediaPart(media modelcontext.RenderedMedia) (map[string]any, bool) {
	resolved := media.Media
	if rendersAsChatText(resolved) {
		text := string(resolved.Data)
		if resolved.Filename != "" {
			text = "File: " + strconv.Quote(resolved.Filename) + "\n\n" + text
		}
		return map[string]any{"type": "text", "text": text}, true
	}
	if resolved.Kind == modelcontext.AttachmentKindAudio {
		format, ok := modelcontext.AudioInputFormat(resolved.MediaType)
		if !ok {
			return nil, false
		}
		return map[string]any{
			"type": "input_audio",
			"input_audio": map[string]any{
				"data":   media.InlineData(base64.StdEncoding.EncodeToString(resolved.Data)),
				"format": format,
			},
		}, true
	}
	dataMediaType := resolved.MediaType
	if dataMediaType == "text/tab-separated-values" {
		dataMediaType = "text/tsv"
	}
	dataURL := media.InlineData("data:" + dataMediaType + ";base64," + base64.StdEncoding.EncodeToString(resolved.Data))
	switch resolved.Kind {
	case modelcontext.AttachmentKindImage:
		return map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}}, true
	case modelcontext.AttachmentKindDocument:
		return map[string]any{
			"type": "file",
			"file": map[string]any{
				"filename":  modelcontext.MediaFilename(resolved.Filename, resolved.MediaType),
				"file_data": dataURL,
			},
		}, true
	default:
		return nil, false
	}
}

func rendersAsChatText(resolved modelcontext.ResolvedMedia) bool {
	return modelcontext.IsTextDocumentMediaType(resolved.MediaType) &&
		(len(resolved.Data) == 0 || utf8.Valid(resolved.Data))
}

func rendersAsChatDocument(resolved modelcontext.ResolvedMedia) bool {
	return rendersAsChatText(resolved) || resolved.MediaType == "application/pdf"
}

func toolResultOutput(parts []modelcontext.ContentBlock) string {
	var texts []string
	for _, part := range parts {
		if part.Media != nil {
			continue
		}
		if text := part.VisibleText(); text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

func toolResultMediaContent(result modelcontext.HistoryToolResult) []any {
	var blocks []any
	for _, part := range result.Blocks {
		if part.Media == nil || part.Media.Media.Kind != modelcontext.AttachmentKindImage {
			continue
		}
		block, ok := chatMediaPart(*part.Media)
		if !ok {
			continue
		}
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": "Attachment returned by tool " + result.Name + ". tool_call_id: " +
				result.ProviderCallID + ". artifact_id: " + modelcontext.ArtifactPublicID(part.ArtifactID),
		})
		blocks = append(blocks, block)
	}
	return blocks
}
