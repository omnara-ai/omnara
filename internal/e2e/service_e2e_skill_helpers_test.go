//go:build integration && servicee2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

func buildSkillTarGz(t *testing.T, skillName, canaryToken string) []byte {
	t.Helper()
	files := map[string]string{
		skillName +
			"/SKILL.md": "---\nname: " + skillName + "\ndescription: Service E2E canary skill that drops a CANARY.txt file.\n---\n\n# " + skillName + "\n\nThis skill exists only to be installed; tests verify CANARY.txt is present.\n",
		skillName + "/CANARY.txt": canaryToken + "\n",
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
		require.NoError(t, tw.WriteHeader(hdr), "skill tar header %q", name)
		_, err := tw.Write([]byte(body))
		require.NoError(t, err, "skill tar write %q", name)
	}
	require.NoError(t, tw.Close(), "skill tar close")
	require.NoError(t, gz.Close(), "skill gzip close")
	return buf.Bytes()
}

func (p *deterministicProject) uploadProjectSkill(
	t *testing.T,
	ctx context.Context,
	idemSeed, skillName string,
	archive []byte,
) uploadedProjectSkill {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	ownerHeader := make(textproto.MIMEHeader)
	ownerHeader.Set("Content-Disposition", `form-data; name="owner"`)
	ownerHeader.Set("Content-Type", "application/json")
	owner, err := writer.CreatePart(ownerHeader)
	require.NoError(t, err, "create multipart owner")
	ownerJSON := `{"kind":"project","project_id":"` + p.projectID + `"}`
	_, err = owner.Write([]byte(ownerJSON))
	require.NoError(t, err, "write multipart owner")
	part, err := writer.CreateFormFile("archive", skillName+".tar.gz")
	require.NoError(t, err, "create multipart archive part")
	_, err = part.Write(archive)
	require.NoError(t, err, "write multipart archive")
	require.NoError(t, writer.Close(), "close multipart writer")
	orgPath := strings.Split(p.projectPath, "/projects/")[0]
	req, err := p.env.newAPIRequest(ctx, http.MethodPost, orgPath+"/skills", &body)
	require.NoError(t, err, "new upload request")
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+p.adminToken)
	req.Header.Set("Idempotency-Key", "idem-"+idemSeed+"-skill")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "upload skill")
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "read upload response")
	require.Equal(t, http.StatusCreated, resp.StatusCode, "upload skill status body=%s", string(data))
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out), "decode upload response body=%s", string(data))
	id, ok := out["id"].(string)
	require.True(t, ok, "upload response missing id: %s", string(data))
	require.NotEmpty(t, id, "upload response missing id: %s", string(data))
	revisionID, ok := out["revision_id"].(string)
	require.True(t, ok, "upload response missing revision_id: %s", string(data))
	require.NotEmpty(t, revisionID, "upload response missing revision_id: %s", string(data))
	revision, ok := out["revision"].(float64)
	require.True(t, ok, "upload response missing revision: %s", string(data))
	require.GreaterOrEqual(t, revision, float64(1), "upload response missing revision: %s", string(data))
	return uploadedProjectSkill{ID: id, RevisionID: revisionID, Revision: int(revision)}
}

type uploadedProjectSkill struct {
	ID         string
	RevisionID string
	Revision   int
}

func (p *deterministicProject) updateAgentProfileConfigWithMachineAndSkill(
	t *testing.T,
	ctx context.Context,
	seed string,
	providerConfig string,
	configuredModelName string,
	machineName string,
	cwd string,
	skillID string,
	tools ...string,
) {
	t.Helper()
	lines := []string{
		"instruction: Help the user make progress.",
		"model:",
		"  provider_config: " + providerConfig,
		"  name: " + configuredModelName,
		"machine_sources:",
		"  - machine_name: " + machineName,
		"    cwd: " + cwd,
		"skills:",
		"  - " + skillID,
	}
	if len(tools) > 0 {
		lines = append(lines, "tools:")
		for _, name := range tools {
			lines = append(lines, "  "+name+": {}")
		}
	}
	sourceYAML := strings.Join(lines, "\n") + "\n"
	sum := sha256.Sum256([]byte(sourceYAML))
	config := p.env.requestJSON(t, ctx, http.MethodPost, p.projectPath+"/agent-configs",
		map[string]any{"source_format": "yaml", "source": sourceYAML}, "", p.adminToken, http.StatusCreated)
	updated := p.env.requestJSON(
		t,
		ctx,
		http.MethodPost,
		p.projectPath+"/agent-profiles/"+p.agentID+"/config",
		map[string]any{
			"config":                     testutil.RequireType[string](t, config["id"]),
			"expected_current_config_id": p.configID,
		},
		"idem-"+seed+"-config-"+hex.EncodeToString(sum[:8]),
		p.adminToken,
		http.StatusOK,
	)
	p.configID = testutil.RequireType[string](t, testutil.RequireType[map[string]any](t, updated["current_config"])["id"])
}
