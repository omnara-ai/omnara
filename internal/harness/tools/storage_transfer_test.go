package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveStorageUploadRequest(t *testing.T) {
	resolved, err := resolveStorageUploadRequest(json.RawMessage(
		`{"path":"/artifacts","source":"reports/final.pdf","machine_id":"mch_aaaaaaaaaaaaaaaaaaaaaaaaae"}`,
	))
	require.NoError(t, err, "resolve upload")
	require.Equal(t, "reports/final.pdf", resolved.Source, "resolved upload = %+v", resolved)
	require.Equal(t, uuid.MustParse("00000000-0000-0000-0000-000000000001"), resolved.MachineID, "resolved upload = %+v",
		resolved)

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "trailing slash", raw: `{"path":"/artifacts/","source":"a"}`, want: "upload path must be /artifacts"},
		{name: "missing source", raw: `{"path":"/artifacts"}`, want: "source is required"},
		{
			name: "artifact identity", raw: `{"path":"/artifacts/art_invalid","source":"a"}`,
			want: "upload path must be /artifacts",
		},
		{name: "unsupported root", raw: `{"path":"/skills/deploy","source":"a"}`, want: "upload path must be /artifacts"},
		{
			name: "nul source",
			raw:  "{\"path\":\"/artifacts\",\"source\":\"bad\\u0000path\"}",
			want: "source cannot contain NUL",
		},
		{name: "null machine", raw: `{"path":"/artifacts","source":"a","machine_id":null}`, want: "cannot be null"},
		{name: "extra field", raw: `{"path":"/artifacts","source":"a","extra":true}`, want: "unknown field"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := resolveStorageUploadRequest(json.RawMessage(test.raw))
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
		})
	}
}

func TestResolveStorageDownloadRequest(t *testing.T) {
	artifactID, err := publicid.Encode(publicid.KindArtifact, uuid.New())
	require.NoError(t, err, "encode artifact id")
	artifact, err := resolveStorageDownloadRequest(json.RawMessage(
		`{"path":"/artifacts/` + artifactID + `","destination":"downloads/final.pdf"}`,
	))
	require.NoError(t, err, "resolve artifact download")
	require.Equal(t, "/artifacts/"+artifactID, artifact.Path, "resolved artifact download = %+v", artifact)
	require.Equal(t, "downloads/final.pdf", artifact.Destination, "resolved artifact download = %+v", artifact)
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "trailing slash",
			raw:  `{"path":"/artifacts/","destination":"a"}`,
			want: "artifacts are read by ID"},
		{name: "artifact root", raw: `{"path":"/artifacts"}`,
			want: "path must be /artifacts/<artifact_id> or /memory/<store>/<file>"},
		{name: "artifact destination", raw: `{"path":"/artifacts/` + artifactID + `"}`, want: "destination is required"},
		{
			name: "unsupported root", raw: `{"path":"/skills/deploy","destination":"deploy"}`,
			want: "path must be /artifacts/<artifact_id> or /memory/<store>/<file>",
		},
		{name: "invalid artifact",
			raw:  `{"path":"/artifacts/not-an-id","destination":"a"}`,
			want: "artifacts are read by ID"},
		{
			name: "nested artifact",
			raw:  `{"path":"/artifacts/` + artifactID + `/file","destination":"a"}`,
			want: "artifacts are read by ID",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := resolveStorageDownloadRequest(json.RawMessage(test.raw))
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
		})
	}
}

func TestFileTransferApprovalPinsBindingAndInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tool  string
		input string
	}{
		{name: "artifact upload", tool: "storage_upload", input: `{"path":"/artifacts","source":"shot.png"}`},
		{name: "artifact download", tool: "storage_download",
			input: `{"path":"/artifacts/art_aaaaaaaaaaaaaaaaaaaaaaaaae","destination":"shot.png"}`},
		{name: "memory upload", tool: "storage_upload",
			input: `{"path":"/memory/team/shot.png","source":"shot.png"}`},
		{name: "memory download", tool: "storage_download",
			input: `{"path":"/memory/team/shot.png","destination":"shot.png"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bindingID := uuid.New()
			call := model.ToolCall{ID: "call_transfer", Name: tc.tool, Input: json.RawMessage(tc.input)}
			approvedInput, err := fileTransferAuthorizationInput(bindingID, call.Input)
			require.NoError(t, err)
			authorization, err := toolpermission.NewAuthorization(call.Name, approvedInput)
			require.NoError(t, err)
			selection := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
			mode, ok := toolpermission.FindMode(toolpermission.CommonModeDescriptors(), selection.Mode)
			require.True(t, ok, "always_ask descriptor missing")
			value, err := toolpermission.NewAllowDenyForm("Permission requested for "+call.Name, nil)
			require.NoError(t, err)
			request, err := toolpermission.NewRequest(mode, selection, authorization, value)
			require.NoError(t, err)
			requestJSON, err := json.Marshal(request)
			require.NoError(t, err)
			action := executionstore.AgentInteractionRecord{
				ProviderCallID: call.ID, InteractionKind: executionstore.AgentInteractionKindPermission,
				Request: requestJSON,
			}
			require.True(t, toolCallAuthorizationMatches(action, call, uuid.Nil, selection, approvedInput),
				"approved authorization did not match")
			otherBinding, err := fileTransferAuthorizationInput(uuid.New(), call.Input)
			require.NoError(t, err)
			require.False(t, toolCallAuthorizationMatches(action, call, uuid.Nil, selection, otherBinding),
				"different binding matched approved authorization")
			var fields map[string]string
			require.NoError(t, json.Unmarshal(call.Input, &fields))
			for field, original := range fields {
				fields[field] = original + "-changed"
				changedInput, err := json.Marshal(fields)
				fields[field] = original
				require.NoError(t, err)
				changedAuthorization, err := fileTransferAuthorizationInput(bindingID, changedInput)
				require.NoError(t, err)
				require.False(t, toolCallAuthorizationMatches(action, call, uuid.Nil, selection, changedAuthorization),
					"changed %s matched approved authorization", field)
			}
		})
	}
}

func TestFileTransferProcessInput(t *testing.T) {
	localPath := "notes/a file;$(false).md"
	for _, tc := range []struct {
		direction processcmd.FileTransferDirection
		timeout   int
		view      bool
	}{
		{processcmd.FileTransferUpload, 30, false},
		{processcmd.FileTransferUpload, 30, true},
		{processcmd.FileTransferDownload, 120, false},
	} {
		remotePath := "/artifacts"
		target := processcmd.ArtifactTarget{View: tc.view}
		if tc.direction == processcmd.FileTransferDownload {
			target.ID = uuid.New()
			id, err := publicid.Encode(publicid.KindArtifact, target.ID)
			require.NoError(t, err)
			remotePath += "/" + id
		}
		input, err := fileTransferProcessInput(context.Background(), nil, tc.direction, localPath, remotePath, false, tc.view)
		require.NoError(t, err)
		want := processcmd.FileTransfer{
			Direction: tc.direction, LocalPath: localPath, Target: processcmd.FileTarget{Artifact: &target},
		}
		if !reflect.DeepEqual(input.ExecutionSpec, processcmd.ForFileTransfer(want)) || input.Cwd != "" ||
			input.InitialWaitMS != fileTransferInitialWaitMS || input.TimeoutSeconds != tc.timeout {
			t.Fatalf("%s process input = %+v", tc.direction, input)
		}
	}
}

func TestUploadInputValidation(t *testing.T) {
	tool, ok, err := toolImplementationFor(toolcatalog.ToolTypeBuiltIn, toolcatalog.ToolNameStorageUpload)
	require.NoError(t, err, "storage_upload registration")
	require.True(t, ok, "storage_upload registration")
	digest := "sha256:" + strings.Repeat("0", 64)
	require.Error(t, tool.validateInput(
		json.RawMessage(`{"path":"/memory/team/file","source":"file","expected_digest":"`+digest+`"}`),
	), "accepted expected_digest")
	require.NoError(t, tool.validateInput(json.RawMessage(`{"path":"/memory/team/file","source":"file","force":true}`)))
	require.Error(t, tool.validateInput(json.RawMessage(`{"path":"/artifacts","source":"file","force":true}`)),
		"artifact accepted force")
	require.NoError(t, tool.validateInput(json.RawMessage(`{"path":"/artifacts","source":"shot.png","view":true}`)))
	require.Error(t, tool.validateInput(
		json.RawMessage(`{"path":"/memory/team/file","source":"file","view":true}`),
	), "memory upload accepted view")
	if err := tool.validateInput(
		json.RawMessage(`{"path":"/artifacts/shot.png","source":"shot.png"}`),
	); err == nil || !strings.Contains(err.Error(), "with no file name after it") {
		t.Fatalf("artifact upload to a file name error = %v", err)
	}
	require.Error(t, validateStorageList(json.RawMessage(`{"pattern":"/memory/*","cursor":"old"}`)),
		"storage_list accepted removed cursor field")
}

func TestFileToolPaths(t *testing.T) {
	for _, toolName := range []string{
		toolcatalog.ToolNameStorageUpload, toolcatalog.ToolNameStorageDownload, toolcatalog.ToolNameStorageWrite,
	} {
		t.Run(toolName, func(t *testing.T) {
			tool, ok, err := toolImplementationFor(toolcatalog.ToolTypeBuiltIn, toolName)
			require.NoError(t, err, "tool missing from catalog")
			require.True(t, ok, "tool missing from catalog")
			artifactPath := "/artifacts/art_aaaaaaaaaaaaaaaaaaaaaaaaae"
			for _, path := range []string{
				"/artifacts", artifactPath, "/artifacts/art_Z3JEHCYD5N6A2BFGIK7MV4QTRW",
				"", "/artifacts/", "/skills/example", artifactPath + "/", artifactPath + "/nested",
				"/artifacts/art_short", "prefix" + artifactPath,
				"/memory/team/nested/note.md", "/memory/team", "/memory/team/",
			} {
				input := map[string]string{"path": path}
				wantValid := false
				switch toolName {
				case toolcatalog.ToolNameStorageUpload:
					input["source"] = "file.txt"
					wantValid = path == toolcatalog.ArtifactVFSRoot
				case toolcatalog.ToolNameStorageDownload:
					input["destination"] = "file.txt"
					wantValid = path == artifactPath
				case toolcatalog.ToolNameStorageWrite:
					input["content"] = ""
				}
				wantValid = wantValid || path == "/memory/team/nested/note.md"
				raw, err := json.Marshal(input)
				require.NoError(t, err)
				err = tool.validateInput(raw)
				assert.Equal(t, wantValid, err == nil, "path %q: error = %v", path, err)
			}
		})
	}
}
