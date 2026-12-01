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
)

func TestResolveStorageUploadRequest(t *testing.T) {
	resolved, err := resolveStorageUploadRequest(json.RawMessage(
		`{"path":"/artifacts","source":"reports/final.pdf","machine_id":"mch_aaaaaaaaaaaaaaaaaaaaaaaaae"}`,
	))
	if err != nil {
		t.Fatalf("resolve upload: %v", err)
	}
	if resolved.Source != "reports/final.pdf" ||
		resolved.MachineID != uuid.MustParse("00000000-0000-0000-0000-000000000001") {
		t.Fatalf("resolved upload = %+v", resolved)
	}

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
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestResolveStorageDownloadRequest(t *testing.T) {
	artifactID, err := publicid.Encode(publicid.KindArtifact, uuid.New())
	if err != nil {
		t.Fatalf("encode artifact id: %v", err)
	}
	artifact, err := resolveStorageDownloadRequest(json.RawMessage(
		`{"path":"/artifacts/` + artifactID + `","destination":"downloads/final.pdf"}`,
	))
	if err != nil {
		t.Fatalf("resolve artifact download: %v", err)
	}
	if artifact.Path != "/artifacts/"+artifactID ||
		artifact.Destination != "downloads/final.pdf" {
		t.Fatalf("resolved artifact download = %+v", artifact)
	}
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
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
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
			if err != nil {
				t.Fatal(err)
			}
			authorization, err := toolpermission.NewAuthorization(call.Name, approvedInput)
			if err != nil {
				t.Fatal(err)
			}
			selection := toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)
			mode, ok := toolpermission.FindMode(toolpermission.CommonModeDescriptors(), selection.Mode)
			if !ok {
				t.Fatal("always_ask descriptor missing")
			}
			value, err := toolpermission.NewAllowDenyForm("Permission requested for "+call.Name, nil)
			if err != nil {
				t.Fatal(err)
			}
			request, err := toolpermission.NewRequest(mode, selection, authorization, value)
			if err != nil {
				t.Fatal(err)
			}
			requestJSON, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			action := executionstore.AgentInteractionRecord{
				ProviderCallID: call.ID, InteractionKind: executionstore.AgentInteractionKindPermission,
				Request: requestJSON,
			}
			if !toolCallAuthorizationMatches(action, call, uuid.Nil, selection, approvedInput) {
				t.Fatal("approved authorization did not match")
			}
			otherBinding, err := fileTransferAuthorizationInput(uuid.New(), call.Input)
			if err != nil {
				t.Fatal(err)
			}
			if toolCallAuthorizationMatches(action, call, uuid.Nil, selection, otherBinding) {
				t.Fatal("different binding matched approved authorization")
			}
			var fields map[string]string
			if err := json.Unmarshal(call.Input, &fields); err != nil {
				t.Fatal(err)
			}
			for field, original := range fields {
				fields[field] = original + "-changed"
				changedInput, err := json.Marshal(fields)
				fields[field] = original
				if err != nil {
					t.Fatal(err)
				}
				changedAuthorization, err := fileTransferAuthorizationInput(bindingID, changedInput)
				if err != nil {
					t.Fatal(err)
				}
				if toolCallAuthorizationMatches(action, call, uuid.Nil, selection, changedAuthorization) {
					t.Fatalf("changed %s matched approved authorization", field)
				}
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
			if err != nil {
				t.Fatal(err)
			}
			remotePath += "/" + id
		}
		input, err := fileTransferProcessInput(context.Background(), nil, tc.direction, localPath, remotePath, false, tc.view)
		if err != nil {
			t.Fatal(err)
		}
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
	if err != nil || !ok {
		t.Fatalf("storage_upload registration: %v", err)
	}
	digest := "sha256:" + strings.Repeat("0", 64)
	if err := tool.validateInput(
		json.RawMessage(`{"path":"/memory/team/file","source":"file","expected_digest":"` + digest + `"}`),
	); err == nil {
		t.Fatal("accepted expected_digest")
	}
	if err := tool.validateInput(json.RawMessage(`{"path":"/memory/team/file","source":"file","force":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := tool.validateInput(json.RawMessage(`{"path":"/artifacts","source":"file","force":true}`)); err == nil {
		t.Fatal("artifact accepted force")
	}
	if err := tool.validateInput(json.RawMessage(`{"path":"/artifacts","source":"shot.png","view":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := tool.validateInput(
		json.RawMessage(`{"path":"/memory/team/file","source":"file","view":true}`),
	); err == nil {
		t.Fatal("memory upload accepted view")
	}
	if err := tool.validateInput(
		json.RawMessage(`{"path":"/artifacts/shot.png","source":"shot.png"}`),
	); err == nil || !strings.Contains(err.Error(), "with no file name after it") {
		t.Fatalf("artifact upload to a file name error = %v", err)
	}
	if err := validateStorageList(json.RawMessage(`{"pattern":"/memory/*","cursor":"old"}`)); err == nil {
		t.Fatal("storage_list accepted removed cursor field")
	}
}

func TestFileToolPaths(t *testing.T) {
	for _, toolName := range []string{
		toolcatalog.ToolNameStorageUpload, toolcatalog.ToolNameStorageDownload, toolcatalog.ToolNameStorageWrite,
	} {
		t.Run(toolName, func(t *testing.T) {
			tool, ok, err := toolImplementationFor(toolcatalog.ToolTypeBuiltIn, toolName)
			if err != nil || !ok {
				t.Fatal("tool missing from catalog")
			}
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
				if err != nil {
					t.Fatal(err)
				}
				if err := tool.validateInput(raw); (err == nil) != wantValid {
					t.Errorf("path %q: error = %v, want valid = %t", path, err, wantValid)
				}
			}
		})
	}
}
