package modelcontext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
)

// MaxResolvedMediaBytes is Omnara's per-model-request cap for decoded media.
const MaxResolvedMediaBytes int64 = 24 * 1024 * 1024

var ErrOpeningMediaBudgetExceeded = errors.New("opening media exceeds the model request limits")

type ResolvedMedia struct {
	ArtifactID      string `json:"artifact_id"`
	Kind            string `json:"kind"`
	MediaType       string `json:"media_type"`
	Filename        string `json:"filename,omitempty"`
	SizeBytes       int64  `json:"size_bytes"`
	ExpandedPreview bool   `json:"-"`
	Data            []byte `json:"-"`
}

const mediaBudgetReason = "it exceeds the remaining media budget"

type mediaCandidate struct {
	file  artifactstore.ModelArtifact
	media ResolvedMedia
	uses  int
}

func (b Builder) resolveMedia(
	ctx context.Context, bundle *Bundle, projector MediaProjector, textBudgetTokens int,
) error {
	occurrences := collectMediaOccurrences(bundle)
	if len(occurrences) == 0 {
		return nil
	}
	records, err := b.Store.ListModelArtifacts(ctx, bundle.ProjectID, bundle.AgentID, uniqueMediaArtifactIDs(occurrences))
	if err != nil {
		return err
	}
	candidates := make(map[uuid.UUID]*mediaCandidate, len(records))
	bundle.ResolvedMedia = make(map[string]ResolvedMedia, len(records))
	for _, file := range records {
		kind, ok := AttachmentKindForMediaType(file.ContentType)
		if !ok {
			continue
		}
		m := ResolvedMedia{
			ArtifactID: file.ID.String(), Kind: kind, MediaType: file.ContentType,
			Filename: file.Filename, SizeBytes: file.SizeBytes,
		}
		if file.Image == artifactstore.ImageJPEG {
			m.MediaType, m.SizeBytes = mediaTypeImageJPEG, file.PreviewBytes
		}
		candidates[file.ID] = &mediaCandidate{file: file, media: m}
		bundle.ResolvedMedia[m.ArtifactID] = m
	}
	if err := referenceLargeTextAttachments(bundle, textBudgetTokens); err != nil {
		return err
	}
	occurrences = collectMediaOccurrences(bundle)
	ordered, err := prioritizeMedia(*bundle, projector, occurrences, candidates)
	if err != nil {
		return err
	}
	if err := b.selectMedia(ctx, ordered, candidates); err != nil {
		return err
	}

	resolved := make(map[string]ResolvedMedia)
	for _, o := range occurrences {
		c := candidates[o.artifactID]
		if c == nil {
			continue
		}
		m := c.media
		if !o.selected {
			text := mediaRefText(m.ArtifactID, m.Filename, o.reason)
			if err := replaceMediaOccurrenceWithText(bundle, o.ref(), text); err != nil {
				return fmt.Errorf("replace omitted media occurrence: %w", err)
			}
			continue
		}
		if _, ok := resolved[m.ArtifactID]; ok {
			continue
		}
		if m.Kind != AttachmentKindImage {
			m.Data, err = b.Store.ReadModelArtifact(ctx, c.file)
			if err != nil {
				return fmt.Errorf("load media artifact %s: %w", m.ArtifactID, err)
			}
		}
		resolved[m.ArtifactID] = m
	}
	bundle.ResolvedMedia = resolved
	return nil
}

func prioritizeMedia(
	bundle Bundle, projector MediaProjector, occurrences []mediaOccurrence, candidates map[uuid.UUID]*mediaCandidate,
) ([]*mediaOccurrence, error) {
	projected := make(map[MediaOccurrenceRef]RenderedMedia, len(occurrences))
	if projector != nil {
		for _, item := range projector.ProjectRenderedMedia(bundle) {
			projected[item.Occurrence] = item
		}
	}

	var opening, history []*mediaOccurrence
	var openingImages int
	for i := range occurrences {
		o := &occurrences[i]
		c := candidates[o.artifactID]
		if c == nil {
			continue
		}
		if projector != nil {
			item, ok := projected[o.ref()]
			if !ok || item.Media.ArtifactID != c.media.ArtifactID {
				continue
			}
			switch item.Representation {
			case MediaRepresentationUnsupported:
				o.selected = true
				continue
			case MediaRepresentationInline, MediaRepresentationInlineText:
			default:
				continue
			}
		}
		c.uses++
		if o.opening {
			if c.media.Kind == AttachmentKindImage {
				openingImages++
				if openingImages > maxModelImages {
					return nil, fmt.Errorf("%w: more than %d images", ErrOpeningMediaBudgetExceeded, maxModelImages)
				}
			}
			opening = append(opening, o)
		} else {
			history = append(history, o)
		}
	}
	slices.Reverse(history)
	return append(opening, history...), nil
}

func (b Builder) selectMedia(
	ctx context.Context, ordered []*mediaOccurrence, candidates map[uuid.UUID]*mediaCandidate,
) error {
	remaining := MaxResolvedMediaBytes
	var expanded []*mediaOccurrence
	var images, unavailable, overBudget int
	for _, o := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := candidates[o.artifactID]
		m := &c.media
		if m.Kind == AttachmentKindImage {
			images++
			if images > maxModelImages || (!o.opening && remaining == 0) {
				o.reason = mediaBudgetReason
				overBudget++
				continue
			}
			if m.Data == nil && c.file.Image != artifactstore.ImageUnavailable &&
				(o.opening || c.file.Image == "" || m.SizeBytes <= remaining) {
				if err := b.loadImage(ctx, c); err != nil {
					return fmt.Errorf("load image %s: %w", m.ArtifactID, err)
				}
				if !o.opening && m.SizeBytes > remaining {
					m.Data = nil
				}
			}
			if c.file.Image == artifactstore.ImageUnavailable {
				o.reason = "a safe image preview could not be generated within the model's limits"
				unavailable++
				continue
			}
			if o.opening && m.ExpandedPreview {
				expanded = append(expanded, o)
			}
		}
		if !o.opening && m.SizeBytes > remaining {
			o.reason = mediaBudgetReason
			overBudget++
			continue
		}
		o.selected = true
		remaining -= m.SizeBytes
		for remaining < 0 && len(expanded) > 0 {
			drop := expanded[0]
			expanded = expanded[1:]
			drop.selected = false
			drop.reason = "the preview would displace another current attachment"
			dropped := candidates[drop.artifactID]
			remaining += dropped.media.SizeBytes
			dropped.uses--
			if dropped.uses == 0 {
				dropped.media.Data = nil
			}
			overBudget++
		}
		if remaining < 0 {
			return fmt.Errorf("%w: more than %d bytes", ErrOpeningMediaBudgetExceeded, MaxResolvedMediaBytes)
		}
	}

	logent.ModelPreviewOmissions(ctx, unavailable, overBudget)
	return nil
}

func referenceLargeTextAttachments(bundle *Bundle, budgetTokens int) error {
	if budgetTokens <= 0 || !callableFileTool(bundle.ToolSpecs, toolcatalog.ToolNameStorageRead) {
		return nil
	}
	usedTokens := make(map[int]int64)
	for _, occurrence := range ResolvedMediaOccurrences(*bundle) {
		if occurrence.IsToolResult() || occurrence.MessageRole != modelprotocol.RoleUser {
			continue
		}
		media := occurrence.Media
		if !IsTextDocumentMediaType(media.MediaType) || media.SizeBytes <= 0 ||
			media.SizeBytes > toolcatalog.MaxReadableArtifactBytes {
			continue
		}
		tokens := (media.SizeBytes-1)/4 + 1
		if tokens <= int64(budgetTokens)-usedTokens[occurrence.Ref.ownerIndex] {
			usedTokens[occurrence.Ref.ownerIndex] += tokens
			continue
		}
		path := toolcatalog.ArtifactVFSRoot + "/" + ArtifactPublicID(media.ArtifactID)
		text := fmt.Sprintf(
			"Attached file %q (%s, %d bytes) is available at %s. "+
				"The full file is stored, but its contents are not included in this request. "+
				"Use storage_read to read it in sections.",
			media.Filename, media.MediaType, media.SizeBytes, path,
		)
		if callableFileTool(bundle.ToolSpecs, toolcatalog.ToolNameStorageSearch) {
			text += " Use storage_search to find relevant sections."
		}
		if err := replaceMediaOccurrenceWithText(bundle, occurrence.Ref, text); err != nil {
			return fmt.Errorf("reference text attachment: %w", err)
		}
	}
	return nil
}

func callableFileTool(specs []ToolSpec, name string) bool {
	spec, ok := ToolSpecByName(specs, name)
	return ok && spec.Type == toolcatalog.ToolTypeBuiltIn && !spec.Deferred &&
		spec.Permission.Mode != toolpermission.ModeAlwaysDeny
}

type mediaContentOwner struct {
	kind     mediaOccurrenceOwner
	index    int
	sequence int64
	opening  bool
}

type mediaOccurrence struct {
	owner      mediaContentOwner
	partIndex  int
	artifactID uuid.UUID
	opening    bool
	selected   bool
	reason     string
}

func (o mediaOccurrence) ref() MediaOccurrenceRef {
	return MediaOccurrenceRef{
		ownerKind:  o.owner.kind,
		ownerIndex: o.owner.index,
		partIndex:  o.partIndex,
	}
}

func collectMediaOccurrences(bundle *Bundle) []mediaOccurrence {
	owners := orderedMediaContentOwners(bundle)
	var occurrences []mediaOccurrence
	for _, owner := range owners {
		content, err := owner.content(bundle)
		if err != nil {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(content, &parts); err != nil {
			continue
		}
		for partIndex, part := range parts {
			var partType, artifactID string
			if err := json.Unmarshal(part["type"], &partType); err != nil || partType != "media_ref" {
				continue
			}
			if err := json.Unmarshal(part["artifact_id"], &artifactID); err != nil {
				continue
			}
			id, err := uuid.Parse(artifactID)
			if err != nil || id == uuid.Nil {
				continue
			}
			occurrences = append(occurrences, mediaOccurrence{
				owner:      owner,
				partIndex:  partIndex,
				artifactID: id,
				opening:    owner.opening,
			})
		}
	}
	return occurrences
}

func orderedMediaContentOwners(bundle *Bundle) []mediaContentOwner {
	openingInputs := make(map[string]bool, len(bundle.OpeningInputIDs))
	for _, id := range bundle.OpeningInputIDs {
		openingInputs[id.String()] = true
	}
	messages := make([]mediaContentOwner, 0, len(bundle.Messages))
	for index, message := range bundle.Messages {
		messages = append(messages, mediaContentOwner{
			kind:     mediaOccurrenceOwnerMessage,
			index:    index,
			sequence: message.Sequence,
			opening:  openingInputs[message.AgentInputID],
		})
	}
	toolResults := make([]mediaContentOwner, 0, len(bundle.ToolResults))
	for index, result := range bundle.ToolResults {
		toolResults = append(toolResults, mediaContentOwner{
			kind:     mediaOccurrenceOwnerToolResult,
			index:    index,
			sequence: result.SourceEventSequence,
		})
	}
	owners := append(messages, toolResults...)
	sort.SliceStable(owners, func(i, j int) bool {
		return owners[i].sequence < owners[j].sequence
	})
	return owners
}

func (o mediaContentOwner) content(bundle *Bundle) (json.RawMessage, error) {
	switch o.kind {
	case mediaOccurrenceOwnerMessage:
		return bundle.Messages[o.index].Content, nil
	case mediaOccurrenceOwnerToolResult:
		return bundle.ToolResults[o.index].ContentParts, nil
	default:
		return nil, fmt.Errorf("invalid media content owner %d", o.kind)
	}
}

func (o mediaContentOwner) setContent(bundle *Bundle, content json.RawMessage) error {
	switch o.kind {
	case mediaOccurrenceOwnerMessage:
		bundle.Messages[o.index].Content = content
	case mediaOccurrenceOwnerToolResult:
		bundle.ToolResults[o.index].ContentParts = content
	default:
		return fmt.Errorf("invalid media content owner %d", o.kind)
	}
	return nil
}

func (r MediaOccurrenceRef) valid(bundle Bundle) bool {
	if r.partIndex < 0 || r.ownerIndex < 0 {
		return false
	}
	switch r.ownerKind {
	case mediaOccurrenceOwnerMessage:
		return r.ownerIndex < len(bundle.Messages)
	case mediaOccurrenceOwnerToolResult:
		return r.ownerIndex < len(bundle.ToolResults)
	default:
		return false
	}
}

func (r MediaOccurrenceRef) owner(bundle Bundle) (mediaContentOwner, bool) {
	if !r.valid(bundle) {
		return mediaContentOwner{}, false
	}
	if r.ownerKind == mediaOccurrenceOwnerMessage {
		return mediaContentOwner{
			kind:     r.ownerKind,
			index:    r.ownerIndex,
			sequence: bundle.Messages[r.ownerIndex].Sequence,
		}, true
	}
	return mediaContentOwner{
		kind:     r.ownerKind,
		index:    r.ownerIndex,
		sequence: bundle.ToolResults[r.ownerIndex].SourceEventSequence,
	}, true
}

func uniqueMediaArtifactIDs(occurrences []mediaOccurrence) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(occurrences))
	ids := make([]uuid.UUID, 0, len(occurrences))
	for _, occurrence := range occurrences {
		if seen[occurrence.artifactID] {
			continue
		}
		seen[occurrence.artifactID] = true
		ids = append(ids, occurrence.artifactID)
	}
	return ids
}

func MediaRefText(part map[string]json.RawMessage) string {
	var artifactID string
	if json.Unmarshal(part["artifact_id"], &artifactID) != nil || artifactID == "" {
		return ""
	}
	return mediaRefText(artifactID, "", "")
}

func mediaRefText(artifactID, filename, reason string) string {
	attachment := "Attachment"
	if filename != "" {
		attachment = fmt.Sprintf("Attachment %q", filename)
	} else if reason == "" {
		attachment = "A prior attachment"
	}
	text := attachment + " with artifact ID " + ArtifactPublicID(artifactID) +
		" is not included in the current model context"
	if reason != "" {
		text += " because " + reason
	}
	return text + "."
}

func ArtifactPublicID(artifactID string) string {
	id, err := uuid.Parse(artifactID)
	if err != nil || id == uuid.Nil {
		return artifactID
	}
	publicArtifactID, err := publicid.Encode(publicid.KindArtifact, id)
	if err != nil {
		return artifactID
	}
	return publicArtifactID
}

func ResolvedMediaOccurrences(bundle Bundle) []ResolvedMediaOccurrence {
	if len(bundle.ResolvedMedia) == 0 {
		return nil
	}
	var out []ResolvedMediaOccurrence
	for _, owner := range orderedMediaContentOwners(&bundle) {
		content, err := owner.content(&bundle)
		if err != nil {
			continue
		}
		for _, part := range mediaRefParts(content) {
			media, ok := bundle.ResolvedMedia[part.ArtifactID]
			if !ok {
				continue
			}
			var role modelprotocol.MessageRole
			if owner.kind == mediaOccurrenceOwnerMessage {
				role = bundle.Messages[owner.index].Role
			}
			out = append(out, ResolvedMediaOccurrence{
				Ref: MediaOccurrenceRef{
					ownerKind:  owner.kind,
					ownerIndex: owner.index,
					partIndex:  part.PartIndex,
				},
				Media:       media,
				MessageRole: role,
				Opening:     owner.opening,
			})
		}
	}
	return out
}

func (b *Bundle) OmitForBodyLimit(part RenderedMedia) error {
	text := mediaRefText(part.Media.ArtifactID, part.Media.Filename, "it exceeds the provider request size limit")
	return replaceMediaOccurrenceWithText(b, part.Occurrence, text)
}

func replaceMediaOccurrenceWithText(bundle *Bundle, ref MediaOccurrenceRef, text string) error {
	if bundle == nil {
		return errors.New("media occurrence bundle is required")
	}
	owner, ok := ref.owner(*bundle)
	if !ok {
		return errors.New("media occurrence owner is invalid")
	}
	content, err := owner.content(bundle)
	if err != nil {
		return err
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(content, &parts); err != nil {
		return fmt.Errorf("decode media occurrence content: %w", err)
	}
	if ref.partIndex >= len(parts) {
		return fmt.Errorf("media occurrence part %d is out of range", ref.partIndex)
	}
	var partType string
	if err := json.Unmarshal(parts[ref.partIndex]["type"], &partType); err != nil || partType != "media_ref" {
		return fmt.Errorf("content part %d is not a media_ref", ref.partIndex)
	}
	textJSON, err := json.Marshal(text)
	if err != nil {
		return fmt.Errorf("encode textual media reference: %w", err)
	}
	parts[ref.partIndex] = map[string]json.RawMessage{
		"type": json.RawMessage(`"text"`),
		"text": textJSON,
	}
	content, err = json.Marshal(parts)
	if err != nil {
		return fmt.Errorf("encode media occurrence content: %w", err)
	}
	return owner.setContent(bundle, content)
}

type mediaRefPart struct {
	Type       string `json:"type"`
	ArtifactID string `json:"artifact_id"`
	PartIndex  int    `json:"-"`
}

func mediaRefParts(raw json.RawMessage) []mediaRefPart {
	var parts []mediaRefPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	var out []mediaRefPart
	for index, part := range parts {
		if part.Type == "media_ref" {
			part.PartIndex = index
			out = append(out, part)
		}
	}
	return out
}
