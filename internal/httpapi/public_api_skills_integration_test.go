//go:build integration

package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/stretchr/testify/require"
)

func TestPublicSkillsUseFlatOwnerAwareRoutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServerWithStoreOptions(pool,
		[]storage.Option{storage.WithBlobStore(integrationblob.MustOpen(t, ctx))})
	project := bootstrapPublicHTTPProject(t, handler, "flat-skills")
	basePath := "/api/v1/orgs/" + project.OrgID + "/skills"

	created := requestSkillUpload(t, handler, basePath, `{"kind":"project","project_id":"`+project.ProjectID+`"}`,
		"project-skill", project.AdminToken, http.StatusCreated)
	skillID, ok := created["id"].(string)
	require.True(t, ok, "created skill missing id: %+v", created)
	require.NotEmpty(t, skillID, "created skill missing id: %+v", created)
	if revisionID, ok := created["revision_id"].(string); !ok || revisionID == "" {
		t.Fatalf("created skill missing revision_id: %+v", created)
	}
	assertPublicSkillOwner(t, created, "project", project.ProjectID)

	got := requestJSONWithHeaders(t, handler, http.MethodGet, basePath+"/"+skillID,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	assertPublicSkillOwner(t, got, "project", project.ProjectID)
	if got["skill_md"] == "" {
		t.Fatalf("get skill omitted skill_md: %+v", got)
	}
	files, ok := got["files"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("get skill files = %+v", got["files"])
	}
	paths := map[string]bool{}
	for _, item := range files {
		file, fileOK := item.(map[string]any)
		require.True(t, fileOK, "skill file entry = %+v", item)
		size, sizeOK := file["size"].(float64)
		require.True(t, sizeOK, "skill file entry = %+v", file)
		require.Greater(t, size, float64(0), "skill file entry = %+v", file)
		path, _ := file["path"].(string)
		paths[path] = true
	}
	if !paths["SKILL.md"] || !paths["references/guide.md"] {
		t.Fatalf("skill file paths = %+v", paths)
	}
	listed := requestJSONWithHeaders(t, handler, http.MethodGet, basePath,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	listedData, ok := listed["data"].([]any)
	require.True(t, ok, "list skills = %+v", listed)
	require.NotEqual(t, 0, len(listedData), "list skills = %+v", listed)
	_, hasFiles := testutil.RequireType[map[string]any](t, listedData[0])["files"]
	require.False(t, hasFiles, "list skills unexpectedly included files")

	updated := requestSkillReupload(t, handler, basePath+"/"+skillID,
		"project-skill", project.AdminToken, http.StatusOK)
	if updated["id"] != skillID {
		t.Fatalf("updated skill id = %v, want %s", updated["id"], skillID)
	}
	if revision, revisionOK := updated["revision"].(float64); !revisionOK || revision != 2 {
		t.Fatalf("updated skill revision = %v", updated["revision"])
	}
	if updatedFiles, filesOK := updated["files"].([]any); !filesOK || len(updatedFiles) != 2 {
		t.Fatalf("updated skill files = %+v", updated["files"])
	}
	requestSkillReupload(t, handler, basePath+"/"+skillID, "renamed-skill", project.AdminToken, http.StatusBadRequest)

	editedMd := "---\nname: project-skill\ndescription: edited via skill_md\n---\n\n# Edited\n"
	edited := requestSkillMdEdit(t, handler, basePath+"/"+skillID, editedMd, project.AdminToken, http.StatusOK)
	if revision, revisionOK := edited["revision"].(float64); !revisionOK || revision != 3 {
		t.Fatalf("edited skill revision = %v", edited["revision"])
	}
	if edited["skill_md"] != editedMd || edited["description"] != "edited via skill_md" {
		t.Fatalf("edited skill = %+v", edited)
	}
	editedPaths := map[string]bool{}
	editedFiles, ok := edited["files"].([]any)
	if !ok {
		t.Fatalf("edited skill files = %+v", edited["files"])
	}
	for _, item := range editedFiles {
		file, fileOK := item.(map[string]any)
		require.True(t, fileOK, "edited skill file entry = %+v", item)
		path, _ := file["path"].(string)
		editedPaths[path] = true
	}
	if len(editedPaths) != 2 || !editedPaths["SKILL.md"] || !editedPaths["references/guide.md"] {
		t.Fatalf("edited skill file paths = %+v", editedPaths)
	}
	requestSkillMdEdit(t, handler, basePath+"/"+skillID,
		"---\nname: renamed-skill\ndescription: bad rename\n---\n\n# Renamed\n",
		project.AdminToken, http.StatusBadRequest)
	secondProjectSkill := requestSkillUpload(t, handler, basePath,
		`{"kind":"project","project_id":"`+project.ProjectID+`"}`,
		"project-skill-two", project.AdminToken, http.StatusCreated)
	secondProjectSkillID, ok := secondProjectSkill["id"].(string)
	require.True(t, ok, "second project skill missing id: %+v", secondProjectSkill)
	require.NotEmpty(t, secondProjectSkillID, "second project skill missing id: %+v", secondProjectSkill)

	page := requestJSONWithHeaders(t, handler, http.MethodGet,
		basePath+"?owner_kind=project&owner_project_id="+project.ProjectID+"&limit=1",
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	data, ok := page["data"].([]any)
	require.True(t, ok, "first skill page = %+v", page)
	require.Len(t, data, 1, "first skill page = %+v", page)
	firstPageID, _ := testutil.RequireType[map[string]any](t, data[0])["id"].(string)
	nextCursor, ok := page["next_cursor"].(string)
	require.True(t, ok, "first skill page missing next_cursor: %+v", page)
	require.NotEmpty(t, nextCursor, "first skill page missing next_cursor: %+v", page)
	secondPage := requestJSONWithHeaders(t, handler, http.MethodGet,
		basePath+"?owner_kind=project&owner_project_id="+project.ProjectID+"&limit=1&cursor="+
			url.QueryEscape(nextCursor),
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	secondData, ok := secondPage["data"].([]any)
	require.True(t, ok, "second skill page = %+v", secondPage)
	require.Len(t, secondData, 1, "second skill page = %+v", secondPage)
	secondPageID, _ := testutil.RequireType[map[string]any](t, secondData[0])["id"].(string)
	if firstPageID == "" || secondPageID == "" || firstPageID == secondPageID {
		t.Fatalf("skill pages overlap: first=%q second=%q", firstPageID, secondPageID)
	}
	wantIDs := map[string]bool{skillID: true, secondProjectSkillID: true}
	if !wantIDs[firstPageID] || !wantIDs[secondPageID] || secondPage["next_cursor"] != nil {
		t.Fatalf("paginated skill ids first=%q second=%q response=%+v", firstPageID, secondPageID, secondPage)
	}

	userSkill := requestSkillUpload(t, handler, basePath, `{"kind":"user"}`,
		"user-skill", project.AdminToken, http.StatusCreated)
	userSkillID, ok := userSkill["id"].(string)
	require.True(t, ok, "created user skill missing id: %+v", userSkill)
	require.NotEmpty(t, userSkillID, "created user skill missing id: %+v", userSkill)
	grantPath := basePath + "/" + userSkillID + "/grants"
	grant := requestJSONWithHeaders(t, handler, http.MethodPost, grantPath,
		`{"target_project_id":"`+project.ProjectID+`"}`, "application/json", http.StatusCreated,
		authHeaders(project.AdminToken))
	grantID, ok := grant["id"].(string)
	if !ok || grantID == "" || grant["skill_id"] != userSkillID || grant["target_project_id"] != project.ProjectID {
		t.Fatalf("created skill grant = %+v", grant)
	}
	grants := requestJSONWithHeaders(t, handler, http.MethodGet, grantPath,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	grantData, ok := grants["data"].([]any)
	if !ok || len(grantData) != 1 ||
		testutil.RequireType[map[string]any](t,
			testutil.RequireType[map[string]any](t, grantData[0])["grant"])["id"] != grantID {
		t.Fatalf("skill grants = %+v", grants)
	}
	fetchedGrant := requestJSONWithHeaders(t, handler, http.MethodGet, grantPath+"/"+grantID,
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	if fetchedGrant["id"] != grantID || fetchedGrant["target_project_id"] != project.ProjectID {
		t.Fatalf("get skill grant = %+v", fetchedGrant)
	}
	_, memberToken := createHTTPOrgMemberToken(t, ctx, pool, integrationStoreForHandler(t, handler), project.OrgUUID,
		"skill-grant-member")
	requestJSONWithHeaders(t, handler, http.MethodGet, grantPath+"/"+grantID,
		"", "", http.StatusNotFound, authHeaders(memberToken))
	available := requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/skills",
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	availableData, ok := available["data"].([]any)
	require.True(t, ok, "project available skills = %+v", available)
	var grantedAccess map[string]any
	for _, item := range availableData {
		access, itemOK := item.(map[string]any)
		if !itemOK {
			continue
		}
		skill, skillOK := access["skill"].(map[string]any)
		if skillOK && skill["id"] == userSkillID {
			grantedAccess = access
			break
		}
	}
	availability, ok := grantedAccess["availability"].(map[string]any)
	if grantedAccess == nil || !ok || availability["source"] != "grant" || availability["grant_id"] != grantID {
		t.Fatalf("granted project skill access = %+v, project skills = %+v", grantedAccess, available)
	}
	requestJSONWithHeaders(t, handler, http.MethodDelete, grantPath+"/"+grantID,
		"", "", http.StatusNoContent, authHeaders(project.AdminToken))
	requestJSONWithHeaders(t, handler, http.MethodGet, grantPath+"/"+grantID,
		"", "", http.StatusNotFound, authHeaders(project.AdminToken))

	requestJSONWithHeaders(t, handler, http.MethodDelete, basePath+"/"+skillID,
		"", "", http.StatusNoContent, authHeaders(project.AdminToken))
}

func requestSkillUpload(
	t *testing.T,
	handler http.Handler,
	path, owner, name, token string,
	wantStatus int,
) map[string]any {
	t.Helper()
	return requestSkillArchive(t, handler, path, owner, token, buildPublicSkillZip(t, name), wantStatus)
}

func requestSkillReupload(
	t *testing.T,
	handler http.Handler,
	path, name, token string,
	wantStatus int,
) map[string]any {
	t.Helper()
	return requestSkillArchive(t, handler, path, "", token, buildPublicSkillZip(t, name), wantStatus)
}

func requestSkillArchive(
	t *testing.T,
	handler http.Handler,
	path, owner, token string,
	archive []byte,
	wantStatus int,
) map[string]any {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if owner != "" {
		ownerHeader := make(textproto.MIMEHeader)
		ownerHeader.Set("Content-Disposition", `form-data; name="owner"`)
		ownerHeader.Set("Content-Type", "application/json")
		ownerPart, err := writer.CreatePart(ownerHeader)
		require.NoError(t, err, "create owner part")
		_, err = ownerPart.Write([]byte(owner))
		require.NoError(t, err, "write owner part")
	}
	archivePart, err := writer.CreateFormFile("archive", "skill.zip")
	require.NoError(t, err, "create archive part")
	_, err = archivePart.Write(archive)
	require.NoError(t, err, "write archive part")
	require.NoError(t, writer.Close(), "close multipart body")
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, wantStatus, rec.Code, "POST %s body=%s", path, rec.Body.String())
	if rec.Body.Len() == 0 {
		return nil
	}
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode skill response: %v body=%s", err, rec.Body.String())
	}
	return response
}

func requestSkillMdEdit(
	t *testing.T,
	handler http.Handler,
	path, skillMd, token string,
	wantStatus int,
) map[string]any {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("skill_md", skillMd), "write skill_md field")
	require.NoError(t, writer.Close(), "close multipart body")
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, wantStatus, rec.Code, "POST %s body=%s", path, rec.Body.String())
	var response map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode skill response: %v body=%s", err, rec.Body.String())
	}
	return response
}

func buildPublicSkillZip(t *testing.T, name string) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create(name + "/SKILL.md")
	require.NoError(t, err, "create SKILL.md")
	body := "---\nname: " + name + "\ndescription: integration skill\n---\n\n# Integration skill\n"
	_, err = file.Write([]byte(body))
	require.NoError(t, err, "write SKILL.md")
	reference, err := writer.Create(name + "/references/guide.md")
	require.NoError(t, err, "create reference file")
	_, err = reference.Write([]byte("# Guide\n"))
	require.NoError(t, err, "write reference file")
	require.NoError(t, writer.Close(), "close skill zip")
	return archive.Bytes()
}

func assertPublicSkillOwner(t *testing.T, skill map[string]any, kind, ownerID string) {
	t.Helper()
	owner, ok := skill["owner"].(map[string]any)
	if !ok || owner["kind"] != kind {
		t.Fatalf("skill owner = %+v, want kind %s", skill["owner"], kind)
	}
	if kind == "project" && owner["project_id"] != ownerID {
		t.Fatalf("skill project owner = %+v, want %s", owner, ownerID)
	}
}

func TestPublicSkillInvalidArchiveCanBeReplaced(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServerWithStoreOptions(pool,
		[]storage.Option{storage.WithBlobStore(integrationblob.MustOpen(t, ctx))})
	project := bootstrapPublicHTTPProject(t, handler, "skill-repair")

	// Seed a revision whose path an earlier uploader would have cleaned.
	const md = "---\nname: guide\ndescription: original\n---\n\n# Instructions\n"
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("guide/sub/../SKILL.md")
	require.NoError(t, err)
	_, err = file.Write([]byte(md))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	record, err := project.Store.Skills().CreateSkillRevision(ctx, skillstore.CreateSkillInput{
		OrgID: project.OrgUUID, OwnerKind: skillstore.SkillOwnerOrg, Actor: httpUserPrincipal(project.AdminUserUUID),
		Name: "guide", Description: "original", SkillMd: md, ArchiveBytes: archive.Bytes(),
	})
	require.NoError(t, err)
	id, err := publicID(publicid.KindSkill, record.ID)
	require.NoError(t, err)
	path := "/api/v1/orgs/" + project.OrgID + "/skills/" + id
	get := func() map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, http.MethodGet, path,
			"", "", http.StatusOK, authHeaders(project.AdminToken))
	}
	got := get()
	require.Equal(t, md, got["skill_md"])
	require.Equal(t, "original", got["description"])
	require.Contains(t, got["archive_error"], "upload a new archive")
	require.NotContains(t, got, "files")
	requestSkillMdEdit(t, handler, path, md, project.AdminToken, http.StatusConflict)

	key := []byte("test-skill-signing-key")
	server := strictOpenAPIServer{server: &Server{skills: project.Store.Skills(), skillDownloadSigningKey: key}}
	machine := identitystore.PrincipalRecord{
		Type: identitystore.PrincipalTypeMachineDaemon, ID: uuid.New(), OrgID: project.OrgUUID,
	}
	machineID, err := publicID(publicid.KindMachine, machine.ID)
	require.NoError(t, err)
	download := func(skill map[string]any) error {
		t.Helper()
		revision := testutil.RequireType[string](t, skill["revision_id"])
		token, expires, err := skills.MintDownloadToken(key, id, revision, machineID, time.Now())
		require.NoError(t, err)
		_, err = server.GetDaemonSkillArchive(context.WithValue(ctx, principalContextKey{}, machine),
			openapi.GetDaemonSkillArchiveRequestObject{SkillID: id, Params: openapi.GetDaemonSkillArchiveParams{
				RevisionId: revision, DownloadToken: token, ExpiresAt: expires,
			}})
		return err
	}
	var conflict apierror.ResponseError
	require.ErrorAs(t, download(got), &conflict)
	require.Equal(t, http.StatusConflict, conflict.Status)
	requestSkillReupload(t, handler, path, "guide", project.AdminToken, http.StatusOK)
	repaired := get()
	require.Equal(t, float64(2), repaired["revision"])
	require.NotContains(t, repaired, "archive_error")
	require.Len(t, repaired["files"], 2)
	require.NoError(t, download(repaired))
	require.ErrorAs(t, download(got), &conflict)
}

func TestPublicSkillRejectsPrefixedZipOnCreateAndReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	handler := newIntegrationServerWithStoreOptions(openIntegrationDB(t, ctx),
		[]storage.Option{storage.WithBlobStore(integrationblob.MustOpen(t, ctx))})
	project := bootstrapPublicHTTPProject(t, handler, "skill-signature")
	path := "/api/v1/orgs/" + project.OrgID + "/skills"
	const owner = `{"kind":"org"}`
	prefixed := append([]byte("prefix"), buildPublicSkillZip(t, "guide")...)
	_, err := zip.NewReader(bytes.NewReader(prefixed), int64(len(prefixed)))
	require.NoError(t, err, "ZIP reader accepts a prefix but a daemon cannot identify this format")
	requestSkillArchive(t, handler, path, owner, project.AdminToken, prefixed, http.StatusBadRequest)
	created := requestSkillUpload(t, handler, path, owner, "guide", project.AdminToken, http.StatusCreated)
	require.Equal(t, float64(1), created["revision"])
	detail := path + "/" + testutil.RequireType[string](t, created["id"])
	requestSkillArchive(t, handler, detail, "", project.AdminToken, prefixed, http.StatusBadRequest)
	current := requestJSONWithHeaders(t, handler, http.MethodGet, detail, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Equal(t, created["revision_id"], current["revision_id"])
	require.NotContains(t, current, "archive_error")
}
