package httpapi

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
)

func TestSkillAPIErrorOnlyExposesFieldSpecificNameValidation(t *testing.T) {
	nameErr := storeerr.Tag(storeerr.ErrInvalidSkillName,
		storeerr.InvalidRequest(errors.New("skill name must use lowercase segments")))
	require.Contains(t, skillAPIError(context.Background(), nameErr).Message, "skill name", "skill name API error")
	generalErr := storeerr.InvalidRequest(errors.New("org and actor are required"))
	require.NotContains(t, skillAPIError(context.Background(), generalErr).Message, "org and actor",
		"general skill API error exposed internal detail")
}

func TestParseSkillOwner(t *testing.T) {
	principal := identitystore.PrincipalRecord{ID: uuid.New(), Type: identitystore.PrincipalTypeUser}
	projectUUID := uuid.New()
	projectID, err := publicid.Encode(publicid.KindProject, projectUUID)
	require.NoError(t, err, "encode project id")
	tests := []struct {
		name string
		raw  string
		want skillstore.SkillOwner
	}{
		{name: "org", raw: `{"kind":"org"}`, want: skillstore.SkillOwner{Kind: skillstore.SkillOwnerOrg}},
		{
			name: "project",
			raw:  `{"kind":"project","project_id":"` + projectID + `"}`,
			want: skillstore.SkillOwner{Kind: skillstore.SkillOwnerProject, ProjectID: projectUUID},
		},
		{
			name: "user resolves to caller",
			raw:  `{"kind":"user"}`,
			want: skillstore.SkillOwner{Kind: skillstore.SkillOwnerUser, UserID: principal.ID},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSkillOwner([]byte(tc.raw), principal)
			require.NoError(t, err, "parse owner")
			if got != tc.want {
				t.Fatalf("owner = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestReadSkillUploadIncludesExplicitOwner(t *testing.T) {
	principal := identitystore.PrincipalRecord{ID: uuid.New(), Type: identitystore.PrincipalTypeUser}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	owner, err := writer.CreateFormField("owner")
	require.NoError(t, err, "create owner field")
	_, err = owner.Write([]byte(`{"kind":"user"}`))
	require.NoError(t, err, "write owner")
	archive, err := writer.CreateFormFile("archive", "skill.tar.gz")
	require.NoError(t, err, "create archive field")
	_, err = archive.Write([]byte("archive bytes"))
	require.NoError(t, err, "write archive")
	require.NoError(t, writer.Close(), "close multipart writer")

	reader := multipart.NewReader(bytes.NewReader(body.Bytes()), writer.Boundary())
	upload, err := readSkillUpload(reader, principal)
	require.NoError(t, err, "read skill upload")
	require.Equal(t, skillstore.SkillOwnerUser, upload.owner.Kind, "owner = %+v", upload.owner)
	require.Equal(t, principal.ID, upload.owner.UserID, "owner = %+v", upload.owner)
	require.Equal(t, "skill.tar.gz", upload.filename, "upload = %+v", upload)
	require.Equal(t, "archive bytes", string(upload.archive), "upload = %+v", upload)
}

func TestSkillDownloadCapabilityIsBoundToAuthenticatedMachine(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	machineA := uuid.New()
	machineB := uuid.New()
	machineAPublicID, err := publicid.Encode(publicid.KindMachine, machineA)
	require.NoError(t, err, "encode machine id")
	token, expiresAt, err := skills.MintDownloadToken(key, "skl_test", "skr_test", machineAPublicID, now)
	require.NoError(t, err, "mint token")
	principal := identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeMachineDaemon, ID: machineA}
	require.NoError(t, verifySkillDownloadCapability(key, principal, "skl_test", "skr_test", token, expiresAt,
		now), "verify matching machine")
	principal.ID = machineB
	require.Error(t, verifySkillDownloadCapability(key, principal, "skl_test", "skr_test", token, expiresAt,
		now), "capability minted for another machine was accepted")
}
