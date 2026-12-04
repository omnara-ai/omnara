package tools

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestStorageReadPagingPreservesContent(t *testing.T) {
	for _, test := range []struct {
		name    string
		content string
	}{
		{name: "unicode lines", content: strings.Repeat("é😀\n", 2000)},
		{name: "giant line", content: "é😀first\n" + strings.Repeat("é😀", 5000) + "\nlast"},
		{name: "escaped text", content: strings.Repeat("\t", 9000)},
		{name: "empty file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := []byte(test.content)
			page := readFileLines(content, "/artifacts/example", 1, toolcatalog.StorageReadDefaultLines)
			var got string
			for {
				chunk, ok := page["content"].(string)
				if !ok || !utf8.ValidString(chunk) || (chunk == "" && page["has_more"] == true) {
					t.Fatal("invalid or stalled page")
				}
				if len(chunk) > toolcatalog.FilePageBytes || page["bytes_read"] != len(chunk) {
					t.Fatalf("invalid byte count: %v", page)
				}
				got += chunk
				require.LessOrEqual(t, len(got), len(content), "paging duplicated content")
				assertRetrievalBudget(t, page)
				if page["has_more"] == false {
					if page["next_offset_char"] != nil || page["next_offset_line"] != nil {
						t.Fatal("final page has continuation")
					}
					break
				}
				if offset, ok := page["next_offset_line"].(int); ok {
					page = readFileLines(content, "/artifacts/example", offset, toolcatalog.StorageReadDefaultLines)
				} else if offset, ok := page["next_offset_char"].(int); ok {
					require.Equal(t, utf8.RuneCountInString(got), offset, "character continuation")
					page = readFileChars(content, "/artifacts/example", offset, toolcatalog.StorageReadDefaultChars)
				} else {
					t.Fatal("missing continuation")
				}
			}
			require.Equal(t, test.content, got, "paging lost content")
		})
	}
	page := readFileLines([]byte("a\nb\nc"), "path", 2, 1)
	if page["content"] != "b\n" || page["next_offset_line"] != 3 {
		t.Fatalf("line page = %v", page)
	}
}

func TestStorageReadChars(t *testing.T) {
	for _, test := range []struct {
		name          string
		content       string
		offset, limit int
		want          string
		wantOffset    int
		nextOffset    any
	}{
		{name: "four-byte character", content: "abc😀z", offset: 3, limit: 1, want: "😀", wantOffset: 3, nextOffset: 4},
		{name: "after multibyte characters", content: "é😀z", offset: 2, limit: 1, want: "z", wantOffset: 2},
		{name: "code point", content: "e\u0301x", offset: 1, limit: 1, want: "\u0301", wantOffset: 1, nextOffset: 2},
		{name: "at EOF", content: "é😀", offset: 2, limit: 1, wantOffset: 2},
		{name: "past EOF", content: "é😀", offset: 100, limit: 1, wantOffset: 2},
		{name: "empty file", offset: 100, limit: 1},
		{
			name: "byte cap", content: strings.Repeat("a", 4095) + "😀z",
			limit: toolcatalog.StorageReadMaxChars, want: strings.Repeat("a", 4095), nextOffset: 4095,
		},
		{
			name: "unicode byte cap", content: strings.Repeat("😀", 2000),
			limit: toolcatalog.StorageReadMaxChars, want: strings.Repeat("😀", 1024), nextOffset: 1024,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := readFileChars([]byte(test.content), "path", test.offset, test.limit)
			if page["content"] != test.want || page["offset_char"] != test.wantOffset ||
				page["bytes_read"] != len(test.want) || page["next_offset_char"] != test.nextOffset ||
				page["has_more"] != (test.nextOffset != nil) {
				t.Fatalf("page = %v", page)
			}
			assertRetrievalBudget(t, page)
		})
	}
}

func TestStorageReadDefaults(t *testing.T) {
	for _, input := range []string{
		`{"path":"/memory/team/notes.md"}`,
		`{"path":"/memory/team/notes.md","offset_char":0}`,
		`{"path":"/memory/team/notes.md","limit_chars":512}`,
	} {
		request, err := resolveStorageReadRequest(json.RawMessage(input))
		require.NoError(t, err)
		if request.OffsetChar != nil {
			require.Equal(t, 0, *request.OffsetChar, "incorrect character defaults: %+v", request)
			require.Equal(t, 512, *request.LimitChars, "incorrect character defaults: %+v", request)
		} else if *request.OffsetLine != 1 || *request.LimitLines != 100 {
			t.Fatalf("incorrect line defaults: %+v", request)
		}
	}
}

func TestFileRetrievalRejectsInvalidInputs(t *testing.T) {
	id, err := publicid.Encode(publicid.KindArtifact, uuid.New())
	require.NoError(t, err)
	path := "/artifacts/" + id
	for _, input := range []map[string]any{
		{"path": "/artifacts"}, {"path": path + "/"}, {"path": "/skills/test"},
		{"path": path, "offset_line": 1, "offset_char": 0}, {"path": path, "limit_chars": 0},
		{"path": path, "offset_char": -1}, {"path": path, "limit_chars": 4097},
		{"path": "/memory/team"}, {"path": "/memory/team/../other/file"},
		{"path": "/memory/team/file", "limit_lines": 1, "limit_chars": 4},
		{"path": path, "limit_lines": 201}, {"path": path, "unexpected": true},
	} {
		raw, err := json.Marshal(input)
		require.NoError(t, err)
		require.Error(t, validateStorageReadInput(raw), "accepted %s", raw)
	}

}

func TestStorageReadRejectsExpectedDigest(t *testing.T) {
	tool, ok, err := toolImplementationFor(toolcatalog.ToolTypeBuiltIn, toolcatalog.ToolNameStorageRead)
	require.NoError(t, err, "storage_read registration")
	require.True(t, ok, "storage_read registration")
	input := `{"path":"/memory/team/file","expected_digest":"sha256:` + strings.Repeat("a", 64) + `"}`
	require.Error(t, tool.validateInput(json.RawMessage(input)), "expected_digest accepted")
}

func TestArtifactFilenameGuidance(t *testing.T) {
	for _, name := range []string{"storage_read", "storage_search", "storage_download"} {
		t.Run(name, func(t *testing.T) {
			tool, ok, err := toolImplementationFor(toolcatalog.ToolTypeBuiltIn, name)
			require.NoError(t, err, "tool registration")
			require.True(t, ok, "tool registration")
			input := map[string]any{"path": "/artifacts/report.pdf"}
			switch name {
			case "storage_search":
				input["args"] = []string{"-e", "hello"}
			case "storage_download":
				input["destination"] = "report.pdf"
			}
			raw, err := json.Marshal(input)
			require.NoError(t, err)
			if err := tool.validateInput(raw); err == nil || !strings.Contains(err.Error(), "artifacts are read by ID") ||
				!strings.Contains(err.Error(), "use storage_list") {
				t.Fatalf("filename error = %v", err)
			}
		})
	}
	t.Run("integration attachment", func(t *testing.T) {
		_, _, err := (Executor{}).loadMessageAttachment(t.Context(), Turn{}, "/artifacts/report.pdf")
		require.Error(t, err, "filename error")
		require.Contains(t, err.Error(), "artifacts are read by ID", "filename error")
		require.Contains(t, err.Error(), "use storage_list", "filename error")
	})
}

func TestIsViewableImageRequiresDecodableMatchingImage(t *testing.T) {
	images := testImages(t)
	for contentType, content := range images {
		require.True(t, modelcontext.IsViewableImage(contentType, content), "IsViewableImage(%q) = false for a valid image",
			contentType)
	}
	// Intact JPEGs can carry data after their end marker, such as an embedded video.
	withTrailer := append(bytes.Clone(images["image/jpeg"]), []byte("embedded video")...)
	require.True(t, modelcontext.IsViewableImage("image/jpeg", withTrailer),
		"IsViewableImage rejected a JPEG with trailing data")
	pngContent := images["image/png"]
	for _, test := range []struct {
		contentType string
		content     []byte
	}{
		{contentType: "image/png", content: pngContent[:16]},
		{contentType: "image/png", content: []byte("plain text named .png")},
		{contentType: "image/jpeg", content: pngContent},
		{contentType: "application/octet-stream", content: pngContent},
	} {
		require.False(t, modelcontext.IsViewableImage(test.contentType, test.content),
			"IsViewableImage(%q, %q) = true, want false", test.contentType, test.content)
	}
	// Truncated mid-write: the header still decodes, but the pixel data is cut off.
	for contentType, content := range noisyTestImages(t) {
		require.True(t, modelcontext.IsViewableImage(contentType, content), "IsViewableImage(%q) = false for a valid image",
			contentType)
		require.False(t, modelcontext.IsViewableImage(contentType, content[:len(content)/2]),
			"IsViewableImage(%q) = true for a truncated image", contentType)
	}
}

// noisyTestImages encodes images large enough that truncating them cuts into the pixel data.
func noisyTestImages(t *testing.T) map[string][]byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 64, 64))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7919)
	}
	var pngContent, jpegContent, gifContent bytes.Buffer
	require.NoError(t, png.Encode(&pngContent, img))
	require.NoError(t, jpeg.Encode(&jpegContent, img, nil))
	require.NoError(t, gif.Encode(&gifContent, img, nil))
	return map[string][]byte{
		"image/png": pngContent.Bytes(), "image/jpeg": jpegContent.Bytes(), "image/gif": gifContent.Bytes(),
	}
}

func testImages(t *testing.T) map[string][]byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 1, 1))
	var pngContent, jpegContent, gifContent bytes.Buffer
	require.NoError(t, png.Encode(&pngContent, img))
	require.NoError(t, jpeg.Encode(&jpegContent, img, nil))
	require.NoError(t, gif.Encode(&gifContent, img, nil))
	webpContent, err := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	require.NoError(t, err)
	return map[string][]byte{
		"image/png":  pngContent.Bytes(),
		"image/jpeg": jpegContent.Bytes(),
		"image/gif":  gifContent.Bytes(),
		"image/webp": webpContent,
	}
}

func TestCompleteImageReadReturnsMetadataAndMediaRef(t *testing.T) {
	artifactID := uuid.New()
	digest := "sha256:" + strings.Repeat("a", 64)
	result, err := completeImageRead("/artifacts/example", "image/png", digest, 12, artifactID, "")
	require.NoError(t, err)
	var parts []map[string]any
	require.NoError(t, json.Unmarshal(asyncCompletionContent(t, result), &parts))
	if len(parts) != 3 || parts[0]["type"] != "structured_data" || parts[1]["type"] != "media_ref" ||
		parts[1]["artifact_id"] != artifactID.String() || parts[1]["exclude_from_model_context"] != nil ||
		parts[2]["type"] != "structured_data" || parts[2]["exclude_from_model_context"] != true {
		t.Fatalf("image read parts = %v", parts)
	}
	metadata, _ := parts[0]["value"].(map[string]any)
	if metadata["path"] != "/artifacts/example" || metadata["content_type"] != "image/png" ||
		metadata["size_bytes"] != float64(12) || metadata["digest"] != nil {
		t.Fatalf("image read metadata = %v", metadata)
	}
	if hidden, _ := parts[2]["value"].(map[string]any); hidden["digest"] != digest {
		t.Fatalf("image read digest = %v", parts[2])
	}
}

func assertRetrievalBudget(t *testing.T, result map[string]any) {
	t.Helper()
	content, err := structuredToolResultContent(result)
	require.NoError(t, err)
	parts, err := content.contentParts()
	require.NoError(t, err)
	require.LessOrEqual(t, len(parts), 32768, "retrieval response exceeds compaction budget")
}
