//go:build integration

package httpapi

import (
	"context"
	"encoding/base64"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/stretchr/testify/require"
)

// 1x1 transparent PNG.
var testPNGBytes = mustBase64(
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGNgYGBgAAAABQABh6FO1AAAAABJRU5ErkJggg==",
)

func mustBase64(value string) []byte {
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return decoded
}

func newMediaIntegrationHandler(
	t *testing.T,
	ctx context.Context,
) (http.Handler, *pgxpool.Pool) {
	t.Helper()
	pool := openIntegrationDB(t, ctx)
	keyWrapper := integrationKeyWrapper()
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(keyWrapper),
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	handler := mustNewServer(t, store, WithSecretKeyWrapper(keyWrapper)).Handler()
	return newIntegrationHTTPHandler(handler, pool, store), pool
}

func TestSessionInputInlineMediaUploadAndDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler, _ := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "media-upload")
	launch := launchPublicHTTPAgent(t, handler, project, "media-upload", project.AdminToken, http.StatusCreated)
	agentPublicID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	inputsPath := project.ProjectPath + "/agents/" + agentPublicID + "/inputs"

	pngBase64 := base64.StdEncoding.EncodeToString(testPNGBytes)
	filename := strings.Repeat("界", 100) + ".png"
	body := `{"content_blocks":[` +
		`{"type":"text","text":"what is in this image?"},` +
		`{"type":"media","media_type":"image/png","filename":"` + filename + `","data":"` + pngBase64 + `","metadata":{"omnara_hidden":"true"}}` +
		`]}`
	created := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath, body, "idem-media-1", http.StatusCreated,
		authHeaders(project.AdminToken))

	input := testutil.RequireType[map[string]any](t, created["agent_input"])
	blocks := testutil.RequireType[[]any](t, input["content_blocks"])
	require.Len(t, blocks, 2, "expected 2 content blocks")
	mediaBlock := testutil.RequireType[map[string]any](t, blocks[1])
	if mediaBlock["type"] != "media_ref" {
		t.Fatalf("expected media_ref block, got %+v", mediaBlock)
	}
	blockMetadata, ok := mediaBlock["metadata"].(map[string]any)
	if !ok || blockMetadata["omnara_hidden"] != "true" {
		t.Fatalf("media metadata was not preserved: %+v", mediaBlock)
	}
	artifactID, _ := mediaBlock["artifact_id"].(string)
	require.True(t, strings.HasPrefix(artifactID, "art_"), "expected public artifact id, got %q", artifactID)
	artifactPath := project.ProjectPath + "/agents/" + agentPublicID + "/artifacts/" + artifactID
	_, hasData := mediaBlock["data"]
	require.False(t, hasData, "inline data must not survive ingestion: %+v", mediaBlock)

	metadata := requestJSONWithHeaders(t, handler, http.MethodGet, artifactPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	_, hasKind := metadata["kind"]
	require.False(t, hasKind, "artifact metadata must not expose kind: %+v", metadata)
	if metadata["content_type"] != "image/png" ||
		metadata["filename"] != filename {
		t.Fatalf("unexpected artifact metadata: %+v", metadata)
	}
	if testutil.RequireType[float64](t, metadata["size_bytes"]) != float64(len(testPNGBytes)) {
		t.Fatalf("unexpected artifact size: %+v", metadata["size_bytes"])
	}

	req := httptest.NewRequest(http.MethodGet, artifactPath+"/content", nil)
	req.Header.Set("Authorization", "Bearer "+project.AdminToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "download status body=%s", rec.Body.String())
	require.Equal(t, "image/png", rec.Header().Get("Content-Type"), "download content-type")
	disposition, params, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
	if err != nil || disposition != "attachment" || params["filename"] != filename {
		t.Fatalf("download content-disposition = %q", rec.Header().Get("Content-Disposition"))
	}
	require.NotEmpty(t, rec.Header().Get("ETag"), "download must include a digest ETag")
	if rec.Body.String() != string(testPNGBytes) {
		t.Fatalf("downloaded bytes differ: %d vs %d", rec.Body.Len(), len(testPNGBytes))
	}

	// Replaying the same request must reuse the same artifacts and input.
	replayed := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath, body, "idem-media-1", http.StatusOK,
		authHeaders(project.AdminToken))
	replayedInput := testutil.RequireType[map[string]any](t, replayed["agent_input"])
	if replayedInput["id"] != input["id"] {
		t.Fatalf("replay created a new input: %v vs %v", replayedInput["id"], input["id"])
	}
	replayedBlock := testutil.RequireType[map[string]any](t,
		testutil.RequireType[[]any](t, replayedInput["content_blocks"])[1])
	if replayedBlock["artifact_id"] != artifactID {
		t.Fatalf("replay minted a new artifact: %v vs %v", replayedBlock["artifact_id"], artifactID)
	}
}

func TestSessionInputInlineMediaMatchesJSONUTF8Decoding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler, _ := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "media-invalid-utf8")
	launch := launchPublicHTTPAgent(t, handler, project, "media-invalid-utf8", project.AdminToken, http.StatusCreated)
	agentPublicID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	inputsPath := project.ProjectPath + "/agents/" + agentPublicID + "/inputs"
	invalidText := `{"type":"text","text":"before` + string([]byte{0xff}) + `after"}`

	withoutMedia := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[`+invalidText+`]}`, "", http.StatusCreated, authHeaders(project.AdminToken))
	withMedia := requestJSONWithHeaders(
		t,
		handler,
		http.MethodPost,
		inputsPath,
		`{"content_blocks":[`+invalidText+`,`+
			`{"type":"media","media_type":"image/png","data":"`+
			base64.StdEncoding.EncodeToString(testPNGBytes)+`"}]}`,
		"",
		http.StatusCreated,
		authHeaders(project.AdminToken),
	)

	for _, response := range []map[string]any{withoutMedia, withMedia} {
		blocks := testutil.RequireType[[]any](t,
			testutil.RequireType[map[string]any](t, response["agent_input"])["content_blocks"])
		if testutil.RequireType[map[string]any](t, blocks[0])["text"] != "before\uFFFDafter" {
			t.Fatalf("decoded content blocks = %+v, want replacement character", blocks)
		}
	}
}

func TestSessionInputInlineMediaValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler, _ := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "media-invalid")
	launch := launchPublicHTTPAgent(t, handler, project, "media-invalid", project.AdminToken, http.StatusCreated)
	agentPublicID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	inputsPath := project.ProjectPath + "/agents/" + agentPublicID + "/inputs"

	unsupported := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[{"type":"media","media_type":"image/tiff","data":"aGk="}]}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	if unsupported["code"] != "validation_failed" {
		t.Fatalf("unexpected error: %+v", unsupported)
	}

	badBase64 := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[{"type":"media","media_type":"image/png","data":"not-base64!!"}]}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	if badBase64["code"] != "validation_failed" {
		t.Fatalf("unexpected error: %+v", badBase64)
	}

	empty := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[{"type":"media","media_type":"image/png","data":""}]}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	if empty["code"] != "validation_failed" {
		t.Fatalf("unexpected error: %+v", empty)
	}

	invalidText := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[{"type":"media","media_type":"text/plain","data":"/w=="}]}`, "", http.StatusBadRequest,
		authHeaders(project.AdminToken))
	if invalidText["code"] != "invalid_request" {
		t.Fatalf("unexpected error: %+v", invalidText)
	}
}

func TestSessionInputRejectedAttachmentLeavesNoArtifacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler, pool := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "media-orphan")
	launch := launchPublicHTTPAgent(t, handler, project, "media-orphan", project.AdminToken, http.StatusCreated)
	agentPublicID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	inputsPath := project.ProjectPath + "/agents/" + agentPublicID + "/inputs"

	pngBase64 := base64.StdEncoding.EncodeToString(testPNGBytes)
	for _, mediaType := range []string{"image/heic", "image/heif"} {
		rejected := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
			`{"content_blocks":[`+
				`{"type":"media","media_type":"image/png","data":"`+pngBase64+`"},`+
				`{"type":"media","media_type":"`+mediaType+`","data":"`+pngBase64+`"}`+
				`]}`, "", http.StatusBadRequest, authHeaders(project.AdminToken))
		require.Equal(t, "invalid_request", rejected["code"])
		require.Contains(t, rejected["error"], "HEIC/HEIF")
	}
	requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[`+
			`{"type":"media","media_type":"image/png","data":"`+pngBase64+`"},`+
			`{"type":"media","media_type":"image/tiff","data":"`+pngBase64+`"}`+
			`]}`,
		"", http.StatusBadRequest, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[`+
			`{"type":"media","media_type":"image/png","data":"`+pngBase64+`"},`+
			`{"type":"text","text":"before\u0000after"}`+
			`]}`,
		"", http.StatusBadRequest, authHeaders(project.AdminToken))

	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM artifacts`).Scan(&count), "count artifacts")
	require.Equal(t, 0, count, "rejected request left")
}

func TestSessionInputRejectsMediaRefBlocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler, _ := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "media-refs")
	launch := launchPublicHTTPAgent(t, handler, project, "media-refs", project.AdminToken, http.StatusCreated)
	agentPublicID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	inputsPath := project.ProjectPath + "/agents/" + agentPublicID + "/inputs"

	response := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[{"type":"media_ref","artifact_id":"art_00000000000000000000000000"}]}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	if response["code"] != "validation_failed" {
		t.Fatalf("unexpected error: %+v", response)
	}
}

func TestSessionInputAttachmentSizeLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	handler, _ := newMediaIntegrationHandler(t, ctx)
	project := bootstrapPublicHTTPProject(t, handler, "media-size")
	launch := launchPublicHTTPAgent(t, handler, project, "media-size", project.AdminToken, http.StatusCreated)
	agentPublicID := testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, launch["agent"])["id"])
	inputsPath := project.ProjectPath + "/agents/" + agentPublicID + "/inputs"

	oversized := base64.StdEncoding.EncodeToString(make([]byte, maxAttachmentBytes+1))
	response := requestJSONWithHeaders(t, handler, http.MethodPost, inputsPath,
		`{"content_blocks":[{"type":"media","media_type":"image/png","data":"`+oversized+`"}]}`, "",
		http.StatusBadRequest, authHeaders(project.AdminToken))
	require.Contains(t, testutil.RequireType[string](t, response["error"]), "attachment exceeds",
		"unexpected error: %+v", response)
}
