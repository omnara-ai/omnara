package modelcontext

import (
	"bytes"
	"context"
	"encoding/json"
	"image/jpeg"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func TestTextAttachmentBudgetPreservesInputsAndReferencesWholeFiles(t *testing.T) {
	first, second, large, imageID, pdfID := testIDN(201), testIDN(202), testIDN(203), testIDN(204), testIDN(205)
	store := &fakeContextStore{artifacts: []artifactstore.ArtifactRecord{
		mediaTestArtifact(first, "text/plain", 300),
		mediaTestArtifact(second, "text/plain", 300),
		mediaTestArtifact(large, "text/plain", 4_000_000),
		mediaTestArtifact(imageID, "image/png", 500),
		mediaTestArtifact(pdfID, "application/pdf", 500),
	}}
	store.artifacts[2].Filename = "archive.json"
	input := contextFixtureJSON(t, []map[string]string{
		{"type": "text", "text": "Read both files completely before answering."},
		{"type": "media_ref", "artifact_id": first.String()},
		{"type": "media_ref", "artifact_id": second.String()},
		{"type": "media_ref", "artifact_id": large.String()},
		{"type": "media_ref", "artifact_id": imageID.String()},
		{"type": "media_ref", "artifact_id": pdfID.String()},
	})
	original := bytes.Clone(input)
	bundle := Bundle{
		ProjectID: testProjectID, AgentID: testAgentID,
		OpeningInputIDs: []uuid.UUID{testInputID},
		Messages:        []Message{{AgentInputID: testInputID.String(), Role: modelprotocol.RoleUser, Content: input}},
		ToolSpecs: []ToolSpec{
			{Name: toolcatalog.ToolNameStorageRead, Type: toolcatalog.ToolTypeBuiltIn},
			{Name: toolcatalog.ToolNameStorageSearch, Type: toolcatalog.ToolTypeBuiltIn},
		},
	}
	require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 100))
	require.ElementsMatch(t, []uuid.UUID{first, imageID, pdfID}, store.artifactBlobReads)
	require.Equal(t, original, []byte(input))
	var parts []map[string]string
	require.NoError(t, json.Unmarshal(bundle.Messages[0].Content, &parts))
	require.Equal(t, "Read both files completely before answering.", parts[0]["text"])
	require.Equal(t, first.String(), parts[1]["artifact_id"])
	require.Contains(t, parts[2]["text"], "/artifacts/"+ArtifactPublicID(second.String()))
	require.Contains(t, parts[3]["text"], "archive.json")
	require.Contains(t, parts[3]["text"], "4000000 bytes")
	require.Contains(t, parts[3]["text"], "storage_read")
	require.Contains(t, parts[3]["text"], "storage_search")
	require.Equal(t, imageID.String(), parts[4]["artifact_id"])
	require.Equal(t, pdfID.String(), parts[5]["artifact_id"])

	projected := bytes.Clone(bundle.Messages[0].Content)
	bundle.Messages[0].Content = original
	bundle.OpeningInputIDs = nil
	bundle.Messages = append(bundle.Messages, Message{
		AgentInputID: testIDN(206).String(), Role: modelprotocol.RoleUser, Content: mediaRefContent(t, second),
	})
	bundle.ToolResults = []ToolResultRef{{ContentParts: mediaRefContent(t, large)}}
	require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 100))
	require.Equal(t, projected, []byte(bundle.Messages[0].Content))
	require.JSONEq(t, string(mediaRefContent(t, second)), string(bundle.Messages[1].Content))
	require.JSONEq(t, string(mediaRefContent(t, large)), string(bundle.ToolResults[0].ContentParts))
	require.Contains(t, bundle.ResolvedMedia, large.String())
}

func TestTextAttachmentReferencesRequireCallableBuiltInStorageRead(t *testing.T) {
	id := testIDN(210)
	for _, test := range []struct {
		name          string
		spec          ToolSpec
		wantReference bool
	}{
		{name: "missing"},
		{name: "custom", spec: ToolSpec{Name: "storage_read", Type: toolcatalog.ToolTypeCustom}},
		{name: "deferred", spec: ToolSpec{Name: "storage_read", Type: toolcatalog.ToolTypeBuiltIn, Deferred: true}},
		{name: "denied", spec: ToolSpec{Name: "storage_read", Type: toolcatalog.ToolTypeBuiltIn,
			Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysDeny)}},
		{name: "approval_required", spec: ToolSpec{Name: "storage_read", Type: toolcatalog.ToolTypeBuiltIn,
			Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)}, wantReference: true},
		{name: "callable", spec: ToolSpec{Name: "storage_read", Type: toolcatalog.ToolTypeBuiltIn}, wantReference: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeContextStore{artifacts: []artifactstore.ArtifactRecord{mediaTestArtifact(id, "text/plain", 1000)}}
			input := mediaRefContent(t, id)
			bundle := Bundle{
				ProjectID: testProjectID, AgentID: testAgentID,
				Messages:  []Message{{AgentInputID: testInputID.String(), Role: modelprotocol.RoleUser, Content: input}},
				ToolSpecs: []ToolSpec{test.spec},
			}
			require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 100))
			if test.wantReference {
				require.Empty(t, store.artifactBlobReads)
				require.Contains(t, string(bundle.Messages[0].Content), "/artifacts/")
				require.NotContains(t, string(bundle.Messages[0].Content), "storage_search")
			} else {
				require.Equal(t, input, bundle.Messages[0].Content)
				require.Equal(t, []uuid.UUID{id}, store.artifactBlobReads)
			}
		})
	}
}

func mediaTestArtifact(id uuid.UUID, contentType string, size int64) artifactstore.ArtifactRecord {
	return artifactstore.ArtifactRecord{
		ID:          id,
		ProjectID:   testProjectID,
		AgentID:     testAgentID,
		ContentType: contentType,
		SizeBytes:   &size,
	}
}

func mediaRefContent(t *testing.T, ids ...uuid.UUID) json.RawMessage {
	t.Helper()
	parts := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, map[string]any{"type": "media_ref", "artifact_id": id.String()})
	}
	body, err := json.Marshal(parts)
	require.NoError(t, err, "marshal media parts")
	return body
}

func TestResolveHEIFAsJPEG(t *testing.T) {
	// A 2304x144 tiled swatch from macOS sips with a quarter-turn irot property.
	photo, err := os.ReadFile("../../testdata/red.heic")
	require.NoError(t, err)
	id := testIDN(211)
	for _, mediaType := range []string{"image/heic", "image/heif"} {
		t.Run(mediaType, func(t *testing.T) {
			require.True(t, IsViewableImage(mediaType, photo))
			require.False(t, IsViewableImage(mediaType, photo[:len(photo)-8]))
			store := &fakeContextStore{
				artifacts:       []artifactstore.ArtifactRecord{mediaTestArtifact(id, mediaType, int64(len(photo)))},
				artifactContent: map[string][]byte{id.String(): photo},
			}
			bundle := Bundle{
				ProjectID: testProjectID, AgentID: testAgentID,
				OpeningInputIDs: []uuid.UUID{testInputID},
				Messages:        []Message{{AgentInputID: testInputID.String(), Content: mediaRefContent(t, id)}},
				ToolResults:     []ToolResultRef{{ContentParts: mediaRefContent(t, id)}},
			}
			require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, imageOnlyMediaProjector{}, 0))
			require.Equal(t, []uuid.UUID{id}, store.artifactBlobReads)
			require.Len(t, ResolvedMediaOccurrences(bundle), 2)
			media := bundle.ResolvedMedia[id.String()]
			require.Equal(t, AttachmentKindImage, media.Kind)
			require.Equal(t, "image/jpeg", media.MediaType)
			require.Equal(t, int64(len(media.Data)), media.SizeBytes)
			img, err := jpeg.Decode(bytes.NewReader(media.Data))
			require.NoError(t, err)
			require.Equal(t, 128, img.Bounds().Dx())
			require.Equal(t, 2048, img.Bounds().Dy())
			r, g, b, _ := img.At(64, 1024).RGBA()
			require.Greater(t, r, uint32(60000))
			require.Less(t, g+b, uint32(5000))
		})
	}
}

func TestResolveHEIFAccountsForJPEGExpansion(t *testing.T) {
	photo, err := os.ReadFile("../../testdata/red.heic")
	require.NoError(t, err)
	first, second := testIDN(212), testIDN(213)
	store := &fakeContextStore{
		artifacts: []artifactstore.ArtifactRecord{
			mediaTestArtifact(first, "image/png", MaxResolvedMediaBytes-int64(len(photo))),
			mediaTestArtifact(second, "image/heic", int64(len(photo))),
		},
		artifactContent: map[string][]byte{second.String(): photo},
	}
	bundle := Bundle{
		ProjectID: testProjectID, AgentID: testAgentID,
		OpeningInputIDs: []uuid.UUID{testInputID},
		Messages:        []Message{{AgentInputID: testInputID.String(), Content: mediaRefContent(t, first, second)}},
	}
	err = (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 0)
	require.ErrorIs(t, err, ErrOpeningMediaBudgetExceeded)
}

func TestResolveInvalidHEIFKeepsArtifactReference(t *testing.T) {
	id := testIDN(214)
	store := &fakeContextStore{artifacts: []artifactstore.ArtifactRecord{mediaTestArtifact(id, "image/heif", 20)}}
	bundle := Bundle{
		ProjectID: testProjectID, AgentID: testAgentID,
		Messages: []Message{{Content: mediaRefContent(t, id)}},
	}
	require.NoError(t, (Builder{Store: store}).resolveMedia(t.Context(), &bundle, nil, 0))
	require.Empty(t, bundle.ResolvedMedia)
	require.Contains(t, string(bundle.Messages[0].Content), ArtifactPublicID(id.String()))
}

func TestBuildResolvesMediaMetadata(t *testing.T) {
	imageID := testIDN(101)
	documentID := testIDN(102)
	toolOutputID := testIDN(103)
	missingID := testIDN(104)
	svgID := testIDN(107)
	store := &fakeContextStore{
		messages: []executionstore.ContextEventRecord{
			{
				ID:           testIDN(111),
				Role:         modelprotocol.RoleUser,
				Sequence:     1,
				ContentParts: mediaRefContent(t, imageID, toolOutputID, missingID, svgID),
			},
		},
		toolCalls: []executionstore.ToolCallRecord{
			{
				ID:                      testIDN(121),
				TurnID:                  testTurnID,
				Name:                    "custom_tool",
				ProviderCallID:          "call_121",
				Input:                   json.RawMessage(`{}`),
				ModelCallContextID:      testIDN(120),
				ToolCallResultID:        testIDN(122),
				ToolResultEventID:       testIDN(123),
				SourceEventSequence:     2,
				ToolResultEventSequence: 3,
				State:                   executionstore.ToolCallStateCompleted,
				Outcome:                 executionstore.ToolResultOutcomeSucceeded,
				ResultContentParts:      mediaRefContent(t, documentID),
			},
		},
		watermark: 3,
		artifacts: []artifactstore.ArtifactRecord{
			mediaTestArtifact(imageID, "image/png", 2048),
			mediaTestArtifact(documentID, "application/pdf", 4096),
			mediaTestArtifact(toolOutputID, "application/json", 64),
			mediaTestArtifact(svgID, "image/svg+xml", 128),
		},
	}
	bundle, err := Builder{Store: store}.Build(context.Background(), BuildInput{
		ProjectID:       testProjectID,
		AgentID:         testAgentID,
		TurnID:          testTurnID,
		OpeningInputIDs: []uuid.UUID{testInputID},
		Now:             time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err, "build")
	require.Len(t, bundle.ResolvedMedia, 2, "resolved media")
	image := bundle.ResolvedMedia[imageID.String()]
	if image.Kind != "image" || image.MediaType != "image/png" || image.SizeBytes != 2048 {
		t.Fatalf("unexpected image resolution: %+v", image)
	}
	document := bundle.ResolvedMedia[documentID.String()]
	require.Equal(t, "document", document.Kind, "unexpected document resolution: %+v", document)
	require.Equal(t, "application/pdf", document.MediaType, "unexpected document resolution: %+v", document)
	_, ok := bundle.ResolvedMedia[toolOutputID.String()]
	require.False(t, ok, "tool_output artifacts must not resolve as media")
	_, ok = bundle.ResolvedMedia[missingID.String()]
	require.False(t, ok, "missing artifacts must not resolve")
	_, ok = bundle.ResolvedMedia[svgID.String()]
	require.False(t, ok, "non-allowlisted media types must not resolve")
}

func TestMediaRefTextContainsOnlyCanonicalReference(t *testing.T) {
	artifactID := testIDN(150)
	publicArtifactID, err := publicid.Encode(publicid.KindArtifact, artifactID)
	require.NoError(t, err, "encode artifact id")
	text := MediaRefText(map[string]json.RawMessage{
		"type":            json.RawMessage(`"media_ref"`),
		"artifact_id":     json.RawMessage(`"` + artifactID.String() + `"`),
		"provider_replay": json.RawMessage(`{"item":{"opaque":true}}`),
	})
	require.Equal(t,
		"A prior attachment with artifact ID "+publicArtifactID+" is not included in the current model context.", text,
		"media ref text")
}

func TestResolvedMediaOccurrencesUseExactOpeningInputIdentity(t *testing.T) {
	openingInputID := testIDN(130)
	openingArtifactID := testIDN(131)
	historicalArtifactID := testIDN(132)
	bundle := Bundle{
		OpeningInputIDs: []uuid.UUID{openingInputID},
		Messages: []Message{
			{AgentInputID: testIDN(129).String(), Content: mediaRefContent(t, historicalArtifactID)},
			{AgentInputID: openingInputID.String(), Content: mediaRefContent(t, openingArtifactID)},
		},
		ResolvedMedia: map[string]ResolvedMedia{
			openingArtifactID.String(): {
				ArtifactID: openingArtifactID.String(),
				Kind:       AttachmentKindImage,
				MediaType:  "image/png",
			},
			historicalArtifactID.String(): {
				ArtifactID: historicalArtifactID.String(),
				Kind:       AttachmentKindImage,
				MediaType:  "image/png",
			},
		},
	}

	got := ResolvedMediaOccurrences(bundle)
	if len(got) != 2 || got[0].Opening || !got[1].Opening ||
		got[1].Media.ArtifactID != openingArtifactID.String() {
		t.Fatalf("resolved occurrences = %+v, want only the second occurrence opening", got)
	}
}

type imageOnlyMediaProjector struct{}

func (imageOnlyMediaProjector) ProjectRenderedMedia(bundle Bundle) []RenderedMedia {
	var rendered []RenderedMedia
	for _, occurrence := range ResolvedMediaOccurrences(bundle) {
		if occurrence.Media.Kind != AttachmentKindImage {
			continue
		}
		rendered = append(rendered, RenderedMedia{
			Occurrence:     occurrence.Ref,
			Media:          occurrence.Media,
			Representation: MediaRepresentationInline,
		})
	}
	return rendered
}

func TestBuildBudgetsOnlyAdapterRenderedMediaOccurrences(t *testing.T) {
	const officeMediaType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

	t.Run("non-rendered opening documents do not fail the byte budget", func(t *testing.T) {
		firstInputID := testIDN(133)
		secondInputID := testIDN(134)
		firstDocumentID := testIDN(135)
		secondDocumentID := testIDN(136)
		documentSize := MaxResolvedMediaBytes/2 + 1
		firstDocument := mediaTestArtifact(firstDocumentID, officeMediaType, documentSize)
		firstDocument.Filename = "first.docx"
		store := &fakeContextStore{
			messages: []executionstore.ContextEventRecord{
				{
					ID:           testIDN(137),
					AgentInputID: firstInputID,
					Role:         modelprotocol.RoleUser,
					Sequence:     1,
					ContentParts: mediaRefContent(t, firstDocumentID),
				},
				{
					ID:           testIDN(138),
					AgentInputID: secondInputID,
					Role:         modelprotocol.RoleUser,
					Sequence:     2,
					ContentParts: mediaRefContent(t, secondDocumentID),
				},
			},
			watermark: 2,
			artifacts: []artifactstore.ArtifactRecord{
				firstDocument,
				mediaTestArtifact(secondDocumentID, officeMediaType, documentSize),
			},
		}
		bundle, err := (Builder{Store: store}).Build(context.Background(), BuildInput{
			ProjectID:       testProjectID,
			AgentID:         testAgentID,
			TurnID:          testTurnID,
			OpeningInputIDs: []uuid.UUID{firstInputID, secondInputID},
			MediaProjector:  imageOnlyMediaProjector{},
			Now:             time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err, "build non-rendered opening documents")
		require.Len(t, bundle.ResolvedMedia, 0, "resolved media")
		require.Len(t, store.artifactBlobReads, 0, "resolved media")
		if !bytes.Contains(bundle.Messages[0].Content, []byte("first.docx")) {
			t.Fatalf("textual projection does not include filename: %s", bundle.Messages[0].Content)
		}
	})

	t.Run("non-rendered history does not evict rendered media", func(t *testing.T) {
		imageID := testIDN(139)
		documentID := testIDN(146)
		store := &fakeContextStore{
			messages: []executionstore.ContextEventRecord{
				{ID: testIDN(147), Role: modelprotocol.RoleUser, Sequence: 1, ContentParts: mediaRefContent(t, imageID)},
				{ID: testIDN(148), Role: modelprotocol.RoleUser, Sequence: 2, ContentParts: mediaRefContent(t, documentID)},
			},
			watermark: 2,
			artifacts: []artifactstore.ArtifactRecord{
				mediaTestArtifact(imageID, "image/png", MaxResolvedMediaBytes),
				mediaTestArtifact(documentID, officeMediaType, MaxResolvedMediaBytes),
			},
		}
		bundle, err := (Builder{Store: store}).Build(context.Background(), BuildInput{
			ProjectID:       testProjectID,
			AgentID:         testAgentID,
			TurnID:          testTurnID,
			OpeningInputIDs: []uuid.UUID{testInputID},
			MediaProjector:  imageOnlyMediaProjector{},
			Now:             time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err, "build mixed rendered media")
		_, ok := bundle.ResolvedMedia[imageID.String()]
		require.True(t, ok, "rendered image was evicted: %+v", bundle.ResolvedMedia)
		require.Len(t, store.artifactBlobReads, 1, "blob reads")
		require.Equal(t, imageID, store.artifactBlobReads[0], "blob reads")
	})
}

func TestBuildRejectsOpeningMediaBatchPastByteBudget(t *testing.T) {
	firstInputID := testIDN(140)
	secondInputID := testIDN(141)
	firstImageID := testIDN(142)
	secondImageID := testIDN(143)
	imageSize := MaxResolvedMediaBytes/2 + 1
	store := &fakeContextStore{
		messages: []executionstore.ContextEventRecord{
			{
				ID:           testIDN(144),
				AgentInputID: firstInputID,
				Role:         modelprotocol.RoleUser,
				Sequence:     1,
				ContentParts: mediaRefContent(t, firstImageID),
			},
			{
				ID:           testIDN(145),
				AgentInputID: secondInputID,
				Role:         modelprotocol.RoleUser,
				Sequence:     2,
				ContentParts: mediaRefContent(t, secondImageID),
			},
		},
		watermark: 2,
		artifacts: []artifactstore.ArtifactRecord{
			mediaTestArtifact(firstImageID, "image/png", imageSize),
			mediaTestArtifact(secondImageID, "image/png", imageSize),
		},
	}
	_, err := (Builder{Store: store}).Build(context.Background(), BuildInput{
		ProjectID:       testProjectID,
		AgentID:         testAgentID,
		TurnID:          testTurnID,
		OpeningInputIDs: []uuid.UUID{firstInputID, secondInputID},
		Now:             time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC),
	})
	require.ErrorIs(t, err, ErrOpeningMediaBudgetExceeded, "build error = %v, want opening-media budget error", err)
}

func TestBuildCountsEveryReferenceToResolvedMediaAgainstByteBudget(t *testing.T) {
	imageID := testIDN(109)
	imageSize := int64(10 * 1024 * 1024)
	store := &fakeContextStore{
		messages: []executionstore.ContextEventRecord{{
			ID:           testIDN(113),
			Role:         modelprotocol.RoleUser,
			Sequence:     1,
			ContentParts: mediaRefContent(t, imageID, imageID, imageID),
		}},
		watermark: 1,
		artifacts: []artifactstore.ArtifactRecord{mediaTestArtifact(imageID, "image/png", imageSize)},
	}
	bundle, err := Builder{Store: store}.Build(context.Background(), BuildInput{
		ProjectID:       testProjectID,
		AgentID:         testAgentID,
		TurnID:          testTurnID,
		OpeningInputIDs: []uuid.UUID{testInputID},
		Now:             time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err, "build")
	_, ok := bundle.ResolvedMedia[imageID.String()]
	require.True(t, ok, "two of three 10 MiB references should fit the 24 MiB rendered-media budget")
	var projected []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(bundle.Messages[0].Content, &projected), "decode projected media occurrences")
	if len(projected) != 3 || projected[0].Type != "text" || projected[0].Text == "" ||
		projected[1].Type != "media_ref" || projected[2].Type != "media_ref" {
		t.Fatalf("projected media occurrences = %+v, want one textual and two rendered refs", projected)
	}
}

func TestBuildProtectsOpeningOccurrenceWhenHistoryReferencesSameArtifact(t *testing.T) {
	historicalInputID := testIDN(150)
	openingInputID := testIDN(151)
	imageID := testIDN(152)
	imageSize := int64(13 * 1024 * 1024)
	store := &fakeContextStore{
		messages: []executionstore.ContextEventRecord{
			{
				ID:           testIDN(153),
				AgentInputID: historicalInputID,
				Role:         modelprotocol.RoleUser,
				Sequence:     1,
				ContentParts: mediaRefContent(t, imageID),
			},
			{
				ID:           testIDN(154),
				AgentInputID: openingInputID,
				Role:         modelprotocol.RoleUser,
				Sequence:     2,
				ContentParts: mediaRefContent(t, imageID),
			},
		},
		watermark: 2,
		artifacts: []artifactstore.ArtifactRecord{mediaTestArtifact(imageID, "image/png", imageSize)},
	}
	canonicalHistoricalContent := string(store.messages[0].ContentParts)
	bundle, err := (Builder{Store: store}).Build(context.Background(), BuildInput{
		ProjectID:       testProjectID,
		AgentID:         testAgentID,
		TurnID:          testTurnID,
		OpeningInputIDs: []uuid.UUID{openingInputID},
		Now:             time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err, "build with repeated opening artifact")
	resolved := bundle.ResolvedMedia[imageID.String()]
	require.Equal(t, imageID.String(), resolved.ArtifactID, "resolved opening media = %+v", resolved)
	resolvedOccurrences := ResolvedMediaOccurrences(bundle)
	require.Len(t, resolvedOccurrences, 1, "resolved occurrences")
	require.Equal(t, imageID.String(), resolvedOccurrences[0].Media.ArtifactID, "resolved occurrences")
	require.Equal(t, canonicalHistoricalContent, string(store.messages[0].ContentParts),
		"media projection mutated canonical stored event content")
}

func TestBuildDropsOldToolResultMediaBeforeNewerMessageMedia(t *testing.T) {
	oldMessageID := testIDN(110)
	oldToolResultID := testIDN(111)
	newMessageID := testIDN(112)
	mediaSize := MaxResolvedMediaBytes/2 + 1
	store := &fakeContextStore{
		messages: []executionstore.ContextEventRecord{
			{
				ID:           testIDN(114),
				Role:         modelprotocol.RoleUser,
				Sequence:     1,
				ContentParts: mediaRefContent(t, oldMessageID),
			},
			{
				ID:           testIDN(115),
				Role:         modelprotocol.RoleUser,
				Sequence:     4,
				ContentParts: mediaRefContent(t, newMessageID),
			},
		},
		toolCalls: []executionstore.ToolCallRecord{{
			ID:                      testIDN(116),
			TurnID:                  testTurnID,
			ModelCallContextID:      testIDN(119),
			ProviderCallID:          "call_116",
			Name:                    "custom_tool",
			Input:                   json.RawMessage(`{}`),
			ToolCallResultID:        testIDN(117),
			ToolResultEventID:       testIDN(118),
			SourceEventSequence:     2,
			ToolResultEventSequence: 3,
			State:                   executionstore.ToolCallStateCompleted,
			Outcome:                 executionstore.ToolResultOutcomeSucceeded,
			ResultContentParts:      mediaRefContent(t, oldToolResultID),
		}},
		watermark: 4,
		artifacts: []artifactstore.ArtifactRecord{
			mediaTestArtifact(oldMessageID, "image/png", mediaSize),
			mediaTestArtifact(oldToolResultID, "image/png", mediaSize),
			mediaTestArtifact(newMessageID, "image/png", mediaSize),
		},
	}
	bundle, err := Builder{Store: store}.Build(context.Background(), BuildInput{
		ProjectID:       testProjectID,
		AgentID:         testAgentID,
		TurnID:          testTurnID,
		OpeningInputIDs: []uuid.UUID{testInputID},
		Now:             time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err, "build")
	_, ok := bundle.ResolvedMedia[newMessageID.String()]
	require.True(t, ok, "newer message media must survive: %+v", bundle.ResolvedMedia)
	_, ok = bundle.ResolvedMedia[oldToolResultID.String()]
	require.False(t, ok, "older tool-result media must be evicted before newer message media")
	_, ok = bundle.ResolvedMedia[oldMessageID.String()]
	require.False(t, ok, "oldest message media must be evicted")
}
