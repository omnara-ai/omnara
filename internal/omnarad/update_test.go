package omnarad

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/omnara-ai/omnara/internal/daemonversion"
	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/stretchr/testify/require"
)

func TestParseReleaseManifest(t *testing.T) {
	t.Parallel()
	validChecksum := strings.Repeat("a", 64)
	manifest, err := parseReleaseManifest([]byte("version=1.2.3\nurl=https://releases.omnara.test/omnarad\nsha256=" +
		strings.ToUpper(validChecksum) + "\nunknown=ignored\n"))
	require.NoError(t, err, "parse release manifest")
	require.Equal(t, "1.2.3", manifest.Version, "release manifest = %+v", manifest)
	require.Equal(t, "https://releases.omnara.test/omnarad", manifest.URL, "release manifest = %+v", manifest)
	require.Equal(t, validChecksum, manifest.SHA256, "release manifest = %+v", manifest)
	for _, body := range []string{
		"url=https://releases.omnara.test/omnarad\nsha256=" + validChecksum,
		"version=1.2.3\nversion=1.2.4\nurl=https://releases.omnara.test/omnarad\nsha256=" + validChecksum,
		"version=01.2.3\nurl=https://releases.omnara.test/omnarad\nsha256=" + validChecksum,
		"version=1.2.3\nurl=http://releases.omnara.test/omnarad\nsha256=" + validChecksum,
		"version=1.2.3\nurl=https://:443/omnarad\nsha256=" + validChecksum,
		"version=1.2.3\nurl=https://releases.omnara.test/omnarad\nsha256=invalid",
	} {
		_, err := parseReleaseManifest([]byte(body))
		require.Error(t, err, "invalid release manifest accepted: %q", body)
	}
}

func TestDaemonUpdateDiscoveryRequiresManagedInstall(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, "bin"), 0o700), "create bin dir")
	canonical := canonicalDaemonPath(home)
	writeTestExecutable(t, canonical, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	assertDiscovery := func(name, executable, currentVersion string, wantError bool) {
		t.Helper()
		before := requests.Load()
		status, _, err := discoverDaemonUpdate(context.Background(), home, executable, currentVersion)
		require.Equal(t, wantError, err != nil, "%s error %v", name, err)
		require.Equal(t, updateSkipped, status, "%s error %v", name, err)
		require.Equal(t, before, requests.Load(), "%s: update discovery requested the release manifest", name)
	}

	assertDiscovery("missing receipt", canonical, "1.2.3", false)
	assertDiscovery("missing receipt with custom version", canonical, "custom-build", false)
	receiptPath := filepath.Join(home, installReceiptFileName)
	require.NoError(t, os.WriteFile(receiptPath, []byte("{}\n"), 0o600), "write invalid receipt")
	assertDiscovery("invalid receipt", canonical, "1.2.3", true)
	require.NoError(t, localstore.WriteJSONAtomic(receiptPath, installReceipt{
		SchemaVersion:      installReceiptVersion,
		InstallMethod:      installReceiptMethod,
		ReleaseManifestURL: server.URL,
	}, 0o600), "write install receipt")
	assertDiscovery("non-concrete receipt", canonical, "1.2.3", true)
	require.NoError(t, localstore.WriteJSONAtomic(receiptPath, installReceipt{
		SchemaVersion:      installReceiptVersion,
		InstallMethod:      installReceiptMethod,
		ReleaseManifestURL: server.URL + "/latest/linux-amd64.txt?channel=stable",
	}, 0o600), "write install receipt")
	assertDiscovery("receipt with query", canonical, "1.2.3", true)
	require.NoError(t, localstore.WriteJSONAtomic(receiptPath, installReceipt{
		SchemaVersion:      installReceiptVersion,
		InstallMethod:      installReceiptMethod,
		ReleaseManifestURL: server.URL + "/latest/linux-amd64.txt",
	}, 0o600), "write install receipt")
	otherExecutable := filepath.Join(home, "other-omnarad")
	writeTestExecutable(t, otherExecutable, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	assertDiscovery("noncanonical executable", otherExecutable, "1.2.3", false)
	require.NoError(t, os.Remove(canonical), "remove canonical executable")
	assertDiscovery("missing canonical executable", canonical, "1.2.3", true)
	writeTestExecutable(t, canonical, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	assertDiscovery("development build", canonical, daemonversion.Development, false)
}

func TestDaemonUpdateDiscoveryAndStaging(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	require.NoError(t, os.Mkdir(binDir, 0o700), "create bin dir")
	canonical := canonicalDaemonPath(home)
	writeTestExecutable(t, canonical, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	t.Setenv("OMNARA_MACHINE_TOKEN", "environment-secret")
	t.Setenv("OMNARA_DAEMON_SEED_PATH", "/untrusted/seed")

	versionEnvPath := filepath.Join(t.TempDir(), "version-env")
	artifact := fmt.Sprintf("#!/bin/sh\nenv > %q\nprintf '1.2.4\\n'\n", versionEnvPath)
	artifactChecksum := fmt.Sprintf("%x", sha256.Sum256([]byte(artifact)))
	manifestVersion := "1.2.3"
	var manifestRequests atomic.Int32
	var artifactRequests atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("release request included authorization header")
		}
		switch r.URL.Path {
		case "/omnarad/latest/linux-amd64.txt":
			manifestRequests.Add(1)
			_, _ = fmt.Fprintf(w, "version=%s\nurl=%s/artifact\nsha256=%s\n", manifestVersion, server.URL,
				artifactChecksum)
		case "/artifact":
			artifactRequests.Add(1)
			_, _ = w.Write([]byte(artifact))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	require.NoError(t, localstore.WriteJSONAtomic(filepath.Join(home, installReceiptFileName), installReceipt{
		SchemaVersion:      installReceiptVersion,
		InstallMethod:      installReceiptMethod,
		ReleaseManifestURL: server.URL + "/omnarad/latest/linux-amd64.txt",
	}, 0o600), "write install receipt")

	status, _, err := discoverDaemonUpdate(context.Background(), home, canonical, "1.2.3")
	require.NoError(t, err, "unchanged discovery = status")
	require.Equal(t, updateUnchanged, status, "unchanged discovery = status")
	require.Equal(t, int32(0), artifactRequests.Load(), "unchanged discovery downloaded artifact")

	manifestVersion = "1.2.4"
	status, update, err := discoverDaemonUpdate(context.Background(), home, canonical, "1.2.3")
	require.NoError(t, err, "available discovery = status")
	require.Equal(t, updateAvailable, status, "available discovery = status")
	require.Equal(t, int32(2), manifestRequests.Load(), "release requests = manifest")
	require.Equal(t, int32(0), artifactRequests.Load(), "release requests = manifest")
	stalePath := filepath.Join(binDir, updateStagingDirName, "stale")
	require.NoError(t, os.MkdirAll(filepath.Dir(stalePath), 0o700), "create stale update stage")
	require.NoError(t, os.WriteFile(stalePath, []byte("stale"), 0o600), "write stale update stage")
	staged, err := stageDaemonRelease(context.Background(), home, update, updateStagingDirName)
	require.NoError(t, err, "stage daemon update")
	t.Cleanup(func() { _ = os.RemoveAll(staged.dir) })
	_, err = os.Stat(stalePath)
	require.True(t, os.IsNotExist(err), "stale update stage still exists: %v", err)
	require.Equal(t, int32(1), artifactRequests.Load(), "artifact requests")
	versionEnv, err := os.ReadFile(versionEnvPath)
	require.NoError(t, err, "read staged version environment")
	for _, key := range []string{
		"OMNARA_MACHINE_TOKEN=",
		"OMNARA_DAEMON_SEED_PATH=",
		"OMNARA_INSTALLATION_ID=",
		"OMNARA_MACHINE_ID=",
	} {
		require.NotContains(t, string(versionEnv), key, "staged version environment contains %q: %s", key,
			versionEnv)
	}
	valid, err := revalidateDaemonUpdate(context.Background(), home, canonical, "1.2.3", staged)
	require.NoError(t, err, "revalidate staged update = valid")
	require.True(t, valid, "revalidate staged update = valid")
	writeTestExecutable(t, canonical, "#!/bin/sh\nprintf '1.2.5\\n'\n")
	valid, err = revalidateDaemonUpdate(context.Background(), home, canonical, "1.2.3", staged)
	require.NoError(t, err, "revalidate after canonical replacement = valid")
	require.False(t, valid, "revalidate after canonical replacement = valid")
}

func TestDownloadPublicReleaseRejectsInsecureRedirect(t *testing.T) {
	var redirectedRequests atomic.Int32
	redirected := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	t.Cleanup(redirected.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirected.URL, http.StatusFound)
	}))
	t.Cleanup(server.Close)
	require.Error(t, downloadPublicRelease(context.Background(), server.URL, 1024, io.Discard),
		"insecure release redirect succeeded")
	require.Equal(t, int32(0), redirectedRequests.Load(), "redirect target requests")
}

func TestDownloadPublicReleaseClosesConnection(t *testing.T) {
	var keptAlive atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keptAlive.Store(!r.Close)
		_, _ = w.Write([]byte("manifest"))
	}))
	t.Cleanup(server.Close)
	require.NoError(t, downloadPublicRelease(context.Background(), server.URL, 1024, io.Discard), "download release")
	require.False(t, keptAlive.Load(), "release download kept its connection open")
}

func TestStageDaemonUpdateVerifiesChecksumBeforeExecution(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, "bin"), 0o700), "create bin dir")
	marker := filepath.Join(home, "executed")
	artifact := "#!/bin/sh\ntouch \"" + marker + "\"\nprintf '1.2.4\\n'\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(artifact))
	}))
	t.Cleanup(server.Close)
	_, err := stageDaemonRelease(context.Background(), home, daemonUpdate{manifest: releaseManifest{
		Version: "1.2.4",
		URL:     server.URL,
		SHA256:  strings.Repeat("0", 64),
	}}, updateStagingDirName)
	require.Error(t, err, "stage daemon update error")
	require.Contains(t, err.Error(), "checksum mismatch", "stage daemon update error")
	_, err = os.Stat(marker)
	require.True(t, os.IsNotExist(err), "unverified artifact executed: %v", err)
}
