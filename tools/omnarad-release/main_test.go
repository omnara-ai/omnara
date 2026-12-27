package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testReleaseDownloads = "https://github.example/test-owner/test-repo/releases/download"

func TestResolveVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		event        string
		refName      string
		ref          string
		inputVersion string
		want         string
		wantErr      string
	}{
		{name: "tag", event: "push", refName: "omnarad-v1.2.3", want: "1.2.3"},
		{
			name:         "manual",
			event:        "workflow_dispatch",
			ref:          "refs/heads/main",
			inputVersion: "1.2.3",
			want:         "1.2.3",
		},
		{name: "wrong tag prefix", event: "push", refName: "v1.2.3", wantErr: "release tag"},
		{name: "noncanonical tag", event: "push", refName: "omnarad-v01.2.3", wantErr: "version"},
		{name: "overflowing tag", event: "push", refName: "omnarad-v18446744073709551616.0.0", wantErr: "version"},
		{
			name:         "manual wrong branch",
			event:        "workflow_dispatch",
			ref:          "refs/heads/feature",
			inputVersion: "1.2.3",
			wantErr:      "must run from main",
		},
		{name: "unsupported event", event: "pull_request", wantErr: "unsupported release event"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveVersion(test.event, test.refName, test.ref, test.inputVersion)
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

func TestReleaseDownloadBaseURL(t *testing.T) {
	for _, test := range []struct {
		name       string
		serverURL  string
		repository string
		want       string
		wantErr    string
	}{
		{
			name:       "github",
			serverURL:  "https://github.com",
			repository: "test-owner/test-repo",
			want:       "https://github.com/test-owner/test-repo/releases/download",
		},
		{
			name:       "trailing slash",
			serverURL:  "https://github.example/",
			repository: "test-owner/test-repo",
			want:       "https://github.example/test-owner/test-repo/releases/download",
		},
		{
			name:       "insecure server",
			serverURL:  "http://github.example",
			repository: "test-owner/test-repo",
			wantErr:    "HTTPS server URL",
		},
		{
			name:       "invalid repository",
			serverURL:  "https://github.example",
			repository: "test-owner",
			wantErr:    "OWNER/REPOSITORY",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GITHUB_SERVER_URL", test.serverURL)
			t.Setenv("GITHUB_REPOSITORY", test.repository)

			got, err := releaseDownloadBaseURL()
			if test.wantErr != "" {
				require.Error(t, err, "release download base URL error")
				require.Contains(t, err.Error(), test.wantErr, "release download base URL error")
				return
			}
			require.NoError(t, err, "release download base URL")
			require.Equal(t, test.want, got, "release download base URL")
		})
	}
}

func TestGenerateDeterministicChecksums(t *testing.T) {
	t.Parallel()

	const version = "1.2.3"
	directory := newArtifactDirectory(t)
	require.NoError(t, generate(directory, version, testReleaseDownloads), "generate checksums")
	first := readFile(t, filepath.Join(directory, checksumsFilename))

	require.NoError(t, generate(directory, version, testReleaseDownloads), "regenerate checksums")
	require.True(t, bytes.Equal(readFile(t, filepath.Join(directory, checksumsFilename)), first),
		"checksum generation is not deterministic")

	published := []string{"omnarad-darwin-amd64", "omnarad-darwin-arm64", "omnarad-linux-amd64", "omnarad-linux-arm64"}
	var expected strings.Builder
	for _, name := range published {
		hash := sha256.Sum256([]byte("artifact " + name))
		expected.WriteString(hex.EncodeToString(hash[:]))
		expected.WriteString("  ")
		expected.WriteString(name)
		expected.WriteByte('\n')
	}
	require.Equal(t, expected.String(), string(first), "SHA256SUMS = %q", first)
	for _, artifact := range published {
		hash := sha256.Sum256([]byte("artifact " + artifact))
		want := "version=1.2.3\n" +
			"url=" + testReleaseDownloads + "/omnarad-v1.2.3/" + artifact + "\n" +
			"sha256=" + hex.EncodeToString(hash[:]) + "\n"
		manifest := strings.TrimPrefix(artifact, "omnarad-") + ".txt"
		require.Equal(t, want, string(readFile(t, filepath.Join(directory, manifest))), "%s", manifest)
	}
}

func TestGenerateRejectsInvalidArtifactSets(t *testing.T) {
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
				require.NoError(t, os.Remove(filepath.Join(directory, artifactFilenames[0])), "remove artifact")
			},
			want: "missing release artifact",
		},
		{
			name: "unexpected",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				writeFile(t, filepath.Join(directory, "omnarad-freebsd-amd64"), []byte("unexpected"))
			},
			want: "unexpected release artifact",
		},
		{
			name: "symlinked",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				path := filepath.Join(directory, artifactFilenames[0])
				require.NoError(t, os.Remove(path), "remove artifact")
				require.NoError(t, os.Symlink(filepath.Join(directory, artifactFilenames[1]), path), "symlink artifact")
			},
			want: "must be a regular file",
		},
		{
			name: "nonregular",
			prepare: func(t *testing.T, directory string) {
				t.Helper()
				path := filepath.Join(directory, artifactFilenames[0])
				require.NoError(t, os.Remove(path), "remove artifact")
				require.NoError(t, os.Mkdir(path, 0o755), "create artifact directory")
			},
			want: "must be a regular file",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory := newArtifactDirectory(t)
			test.prepare(t, directory)
			err := generate(directory, "1.2.3", testReleaseDownloads)
			require.Error(t, err, "generate error")
			require.Contains(t, err.Error(), test.want, "generate error")
		})
	}
}

func TestVerifyRejectsMutatedBundle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*testing.T, string)
		want   string
	}{
		{
			name: "artifact",
			mutate: func(t *testing.T, directory string) {
				t.Helper()
				appendFile(t, filepath.Join(directory, artifactFilenames[0]), []byte("mutated"))
			},
			want: checksumsFilename,
		},
		{
			name: "checksums",
			mutate: func(t *testing.T, directory string) {
				t.Helper()
				appendFile(t, filepath.Join(directory, checksumsFilename), []byte("mutated"))
			},
			want: checksumsFilename,
		},
		{
			name: "manifest",
			mutate: func(t *testing.T, directory string) {
				t.Helper()
				appendFile(t, filepath.Join(directory, manifestFilename(artifactFilenames[0])), []byte("mutated"))
			},
			want: manifestFilename(artifactFilenames[0]),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory := newArtifactDirectory(t)
			require.NoError(t, generate(directory, "1.2.3", testReleaseDownloads), "generate checksums")
			test.mutate(t, directory)
			err := verify(directory, "1.2.3", testReleaseDownloads)
			require.Error(t, err, "verify error")
			require.Contains(t, err.Error(), test.want, "verify error")
		})
	}
}

func TestVerifyRejectsSymlinkedChecksums(t *testing.T) {
	t.Parallel()

	directory := newArtifactDirectory(t)
	target := filepath.Join(directory, artifactFilenames[0])
	link := filepath.Join(directory, checksumsFilename)
	require.NoError(t, os.Symlink(target, link), "symlink checksums")
	err := verify(directory, "1.2.3", testReleaseDownloads)
	require.Error(t, err, "verify error")
	require.Contains(t, err.Error(), "must be a regular file", "verify error")
}

func TestRejectsSymlinkedReleaseDirectory(t *testing.T) {
	t.Parallel()

	directory := newArtifactDirectory(t)
	link := filepath.Join(t.TempDir(), "release")
	require.NoError(t, os.Symlink(directory, link), "symlink release directory")
	err := generate(link, "1.2.3", testReleaseDownloads)
	require.Error(t, err, "generate error")
	require.Contains(t, err.Error(), "must be a real directory", "generate error")
}

func TestCheckPromotion(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		releaseTags string
		version     string
		wantErr     string
	}{
		{
			name:        "newest published release",
			releaseTags: "cluster-v1.0.0\nomnarad-v1.2.3\nomnarad-v1.2.2\n",
			version:     "1.2.3",
		},
		{
			name:        "newer release published",
			releaseTags: "omnarad-v1.2.4\nomnarad-v1.2.3\n",
			version:     "1.2.3",
			wantErr:     "newer release 1.2.4",
		},
		{
			name:        "target release missing",
			releaseTags: "omnarad-v1.2.2\n",
			version:     "1.2.3",
			wantErr:     "was not found",
		},
		{
			name:        "invalid published release",
			releaseTags: "omnarad-vinvalid\nomnarad-v1.2.3\n",
			version:     "1.2.3",
			wantErr:     "is invalid",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := checkPromotion(test.releaseTags, test.version)
			if test.wantErr == "" {
				require.NoError(t, err, "check promotion")
				return
			}
			require.Error(t, err, "check promotion error")
			require.Contains(t, err.Error(), test.wantErr, "check promotion error")
		})
	}
}

func TestPromote(t *testing.T) {
	for _, test := range []struct {
		name           string
		currentVersion string
		wantCommand    string
		unwanted       string
	}{
		{
			name:        "create channel",
			wantCommand: "release create omnarad-stable",
			unwanted:    "release upload omnarad-stable",
		},
		{
			name:           "update channel",
			currentVersion: "1.2.2",
			wantCommand:    "release upload omnarad-stable",
			unwanted:       "release create omnarad-stable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			const version = "1.2.3"
			directory := newArtifactDirectory(t)
			require.NoError(t, generate(directory, version, testReleaseDownloads), "generate release bundle")
			published := t.TempDir()
			if test.currentVersion != "" {
				current := newArtifactDirectory(t)
				require.NoError(t, generate(current, test.currentVersion, testReleaseDownloads), "generate current release bundle")
				for _, artifact := range artifactFilenames {
					name := manifestFilename(artifact)
					writeFile(t, filepath.Join(published, name), readFile(t, filepath.Join(current, name)))
				}
				require.NoError(t, os.Remove(filepath.Join(published, "linux-amd64.txt")), "remove current manifest")
			}
			logPath := installFakeGH(t, published, test.currentVersion != "")

			err := promote(directory, version, "omnarad-v"+version, strings.Repeat("a", 40), testReleaseDownloads)
			require.NoError(t, err, "promote release")
			logBody := string(readFile(t, logPath))
			require.Contains(t, logBody, test.wantCommand, "gh command log = %q, want %q", logBody,
				test.wantCommand)
			require.NotContains(t, logBody, test.unwanted, "gh command log = %q, do not want %q", logBody,
				test.unwanted)
			if test.currentVersion != "" && !strings.Contains(logBody, "--clobber") {
				t.Fatalf("gh command log = %q, want --clobber", logBody)
			}
			tagMove := "api --method PATCH repos/{owner}/{repo}/git/refs/tags/omnarad-stable -f sha=" +
				strings.Repeat("a", 40) + " -F force=true"
			require.Contains(t, logBody, tagMove, "gh command log = %q, want %q", logBody, tagMove)
			if strings.Index(logBody, tagMove) < strings.LastIndex(logBody, "release download omnarad-stable") {
				t.Fatalf("stable tag moved before published manifests were verified: %q", logBody)
			}
		})
	}
}

func installFakeGH(t *testing.T, published string, releaseExists bool) string {
	t.Helper()

	directory := t.TempDir()
	logPath := filepath.Join(directory, "commands")
	writeExecutable(t, filepath.Join(directory, "gh"), `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$OMNARAD_TEST_GH_LOG"
case "$1:$2" in
  api:--paginate)
	printf '%s\n' 'cluster-v1.0.0' 'omnarad-v1.2.3'
	if [ "$OMNARAD_TEST_RELEASE_EXISTS" = 1 ]; then
	  printf '%s\n' 'omnarad-stable'
	fi
	;;
  api:--method)
	;;
  release:create|release:upload)
    shift 3
    for argument do
      if [ -f "$argument" ]; then
        cp "$argument" "$OMNARAD_TEST_PUBLISHED/$(basename "$argument")"
      fi
    done
    ;;
  release:download)
    pattern=
    while [ "$#" -gt 0 ]; do
      if [ "$1" = --pattern ]; then
        pattern=$2
        shift 2
      else
        shift
      fi
    done
    test -n "$pattern"
    cat "$OMNARAD_TEST_PUBLISHED/$pattern"
    ;;
  *)
    exit 2
    ;;
esac
`)
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OMNARAD_TEST_GH_LOG", logPath)
	t.Setenv("OMNARAD_TEST_PUBLISHED", published)
	if releaseExists {
		t.Setenv("OMNARAD_TEST_RELEASE_EXISTS", "1")
	} else {
		t.Setenv("OMNARAD_TEST_RELEASE_EXISTS", "0")
	}
	return logPath
}

func newArtifactDirectory(t *testing.T) string {
	t.Helper()

	directory := t.TempDir()
	for _, name := range artifactFilenames {
		writeFile(t, filepath.Join(directory, name), []byte("artifact "+name))
	}
	return directory
}

func writeFile(t *testing.T, path string, contents []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, contents, 0o644), "write %s", path)
}

func writeExecutable(t *testing.T, path string, contents string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o700), "write executable %s", path)
}

func appendFile(t *testing.T, path string, contents []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err, "open %s", path)
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		t.Fatalf("append %s: %v", path, err)
	}
	require.NoError(t, file.Close(), "close %s", path)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	return contents
}
