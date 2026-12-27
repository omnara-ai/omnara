package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		event   string
		refName string
		want    string
		wantErr string
	}{
		{name: "cluster tag", event: "push", refName: "cluster-v1.2.3", want: "v1.2.3"},
		{
			name:    "wrong event",
			event:   "workflow_dispatch",
			refName: "cluster-v1.2.3",
			wantErr: "unsupported release event",
		},
		{name: "wrong prefix", event: "push", refName: "v1.2.3", wantErr: "release tag"},
		{name: "noncanonical", event: "push", refName: "cluster-v01.2.3", wantErr: "release tag"},
		{name: "overflowing", event: "push", refName: "cluster-v18446744073709551616.0.0", wantErr: "release tag"},
		{name: "suffix", event: "push", refName: "cluster-v1.2.3-rc.1", wantErr: "release tag"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveVersion(test.event, test.refName)
			if test.wantErr != "" {
				require.Error(t, err, "resolveVersion error")
				require.Contains(t, err.Error(), test.wantErr, "resolveVersion error")
				return
			}
			require.NoError(t, err, "resolveVersion")
			require.Equal(t, test.want, got, "resolveVersion")
		})
	}
}

func TestCheckTag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		imageName  string
		image      string
		version    string
		output     string
		inspectErr error
		wantErr    string
	}{
		{
			name:       "missing",
			imageName:  "api",
			image:      "ghcr.io/omnara-ai/omnara-api",
			version:    "v1.2.3",
			output:     "manifest unknown",
			inspectErr: errors.New("exit status 1"),
		},
		{
			name:      "existing",
			imageName: "api",
			image:     "ghcr.io/omnara-ai/omnara-api",
			version:   "v1.2.3",
			wantErr:   "delete only that package version",
		},
		{
			name:       "unexpected inspect failure",
			imageName:  "api",
			image:      "ghcr.io/omnara-ai/omnara-api",
			version:    "v1.2.3",
			output:     "connection refused",
			inspectErr: errors.New("exit status 1"),
			wantErr:    "connection refused",
		},
		{
			name:       "wrong repository",
			imageName:  "api",
			image:      "ghcr.io/omnara-ai/omnara-worker",
			version:    "v1.2.3",
			output:     "manifest unknown",
			inspectErr: errors.New("exit status 1"),
			wantErr:    "image for api",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			called := false
			inspect := func(_ context.Context, reference string) (string, error) {
				called = true
				wantReference := test.image + ":" + test.version
				require.Equal(t, wantReference, reference, "reference")
				return test.output, test.inspectErr
			}
			err := checkTag(context.Background(), test.imageName, test.image, test.version, inspect)
			if test.wantErr != "" {
				require.Error(t, err, "checkTag error")
				require.Contains(t, err.Error(), test.wantErr, "checkTag error")
				if test.name == "wrong repository" && called {
					t.Fatal("inspector called for invalid image")
				}
				return
			}
			require.NoError(t, err, "checkTag")
			require.True(t, called, "inspector was not called")
		})
	}
}

func TestGenerateClusterRelease(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	version := "v1.2.3"
	commit := strings.Repeat("a", 40)
	records := writeValidRecords(t, directory, version, commit)
	output := t.TempDir()
	manifestPath := filepath.Join(output, manifestFilename)
	notesPath := filepath.Join(output, notesFilename)

	manifest, err := generate(directory, version, manifestPath, notesPath)
	require.NoError(t, err, "generate")
	require.Equal(t, version, manifest.Version, "manifest metadata = %+v", manifest)
	require.Equal(t, commit, manifest.SourceCommit, "manifest metadata = %+v", manifest)
	for _, definition := range images {
		require.Equal(t, records[definition.Name].Reference, manifestReference(manifest, definition.Name), "%s",
			definition.Name)
	}

	decoded, err := readManifest(manifestPath)
	require.NoError(t, err, "read manifest")
	if decoded != manifest {
		t.Fatalf("read manifest = %+v, want %+v", decoded, manifest)
	}
	notes, err := os.ReadFile(notesPath)
	require.NoError(t, err, "read notes")
	require.Contains(t, string(notes), version, "release notes")
	require.Contains(t, string(notes), commit, "release notes")
	for _, record := range records {
		require.Contains(t, string(notes), "- `"+record.Reference+"`\n", "release notes")
	}

	var raw map[string]any
	manifestData, err := os.ReadFile(manifestPath)
	require.NoError(t, err, "read manifest data")
	require.NoError(t, json.Unmarshal(manifestData, &raw), "decode manifest JSON")
	require.Equal(t, 3, len(raw), "manifest has")
}

func TestGenerateRejectsInvalidDigestRecords(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		prepare func(*testing.T, string)
		want    string
	}{
		{
			name: "missing",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(directory, "web.json")), "remove record")
			},
			want: "exactly 5 records",
		},
		{
			name: "unexpected",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(directory, "other.json"), []byte("{}\n"), 0o600), "write record")
			},
			want: "exactly 5 records",
		},
		{
			name: "symlinked",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				path := filepath.Join(directory, "web.json")
				require.NoError(t, os.Remove(path), "remove record")
				require.NoError(t, os.Symlink(filepath.Join(directory, "api.json"), path), "symlink record")
			},
			want: "must be a regular file",
		},
		{
			name: "different commit",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				record := readRecord(t, filepath.Join(directory, "web.json"))
				record.SourceCommit = strings.Repeat("b", 40)
				replaceRecord(t, filepath.Join(directory, "web.json"), record)
			},
			want: "disagree on source commit",
		},
		{
			name: "wrong reference",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				record := readRecord(t, filepath.Join(directory, "web.json"))
				record.Reference = "ghcr.io/omnara-ai/omnara-api@" + digestFor(1)
				replaceRecord(t, filepath.Join(directory, "web.json"), record)
			},
			want: "reference must start",
		},
		{
			name: "unknown field",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				path := filepath.Join(directory, "web.json")
				data, err := os.ReadFile(path)
				require.NoError(t, err, "read record")
				data = []byte(strings.Replace(string(data), "{", "{\"extra\":true,", 1))
				require.NoError(t, os.WriteFile(path, data, 0o600), "write record")
			},
			want: "unknown field",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()
			writeValidRecords(t, directory, "v1.2.3", strings.Repeat("a", 40))
			test.prepare(t, directory)
			output := t.TempDir()
			_, err := generate(directory, "v1.2.3", filepath.Join(output, manifestFilename),
				filepath.Join(output, notesFilename))
			require.Error(t, err, "generate error")
			require.Contains(t, err.Error(), test.want, "generate error")
		})
	}
}

func TestNewDigestRecordRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	valid := []string{"web", "ghcr.io/omnara-ai/omnara-web", digestFor(0), "v1.2.3", strings.Repeat("a", 40)}
	tests := []struct {
		name  string
		index int
		value string
	}{
		{name: "unknown name", index: 0, value: "other"},
		{name: "wrong repository", index: 1, value: "ghcr.io/omnara-ai/omnara-api"},
		{name: "invalid digest", index: 2, value: "sha256:abc"},
		{name: "invalid version", index: 3, value: "v01.2.3"},
		{name: "invalid commit", index: 4, value: "abc"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			values := append([]string(nil), valid...)
			values[test.index] = test.value
			_, err := newDigestRecord(values[0], values[1], values[2], values[3], values[4])
			require.Error(t, err, "newDigestRecord succeeded")
		})
	}
}

func TestVerifyPublic(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	version := "v1.2.3"
	commit := strings.Repeat("a", 40)
	records := writeValidRecords(t, directory, version, commit)
	output := t.TempDir()
	manifestPath := filepath.Join(output, manifestFilename)
	if _, err := generate(directory, version, manifestPath, filepath.Join(output, notesFilename)); err != nil {
		t.Fatalf("generate: %v", err)
	}

	var inspected []string
	inspect := func(_ context.Context, reference string) (string, error) {
		inspected = append(inspected, reference)
		return "", nil
	}
	require.NoError(t, verifyPublic(context.Background(), manifestPath, inspect), "verify public")
	for index, definition := range images {
		require.Equal(t, records[definition.Name].Reference, inspected[index], "inspected[%d]", index)
	}

	failedReference := records["worker"].Reference
	err := verifyPublic(context.Background(), manifestPath, func(_ context.Context, reference string) (string, error) {
		if reference == failedReference {
			return "unauthorized", errors.New("exit status 1")
		}
		return "", nil
	})
	require.Error(t, err, "verify public error")
	require.Contains(t, err.Error(), failedReference, "verify public error")
	require.Contains(t, err.Error(), "unauthorized", "verify public error")
}

func writeValidRecords(
	t *testing.T,
	directory string,
	version string,
	commit string,
) map[string]digestRecord {
	t.Helper()

	records := make(map[string]digestRecord, len(images))
	for index, definition := range images {
		record, err := newDigestRecord(definition.Name, definition.Repository, digestFor(index), version, commit)
		require.NoError(t, err, "create %s record", definition.Name)
		require.NoError(t, writeDigestRecord(directory, record), "write %s record", definition.Name)
		records[definition.Name] = record
	}
	return records
}

func digestFor(index int) string {
	return "sha256:" + strings.Repeat(string(rune('a'+index)), 64)
}

func readRecord(t *testing.T, path string) digestRecord {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err, "read record")
	var record digestRecord
	require.NoError(t, json.Unmarshal(data, &record), "decode record")
	return record
}

func replaceRecord(t *testing.T, path string, record digestRecord) {
	t.Helper()

	data, err := encodeJSON(record)
	require.NoError(t, err, "encode record")
	require.NoError(t, os.WriteFile(path, data, 0o600), "write record")
}
