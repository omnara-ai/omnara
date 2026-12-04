package omnarad

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinedaemon/localstore"
	"github.com/stretchr/testify/require"
)

func TestInstallDaemonFreshAndReuse(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	source := filepath.Join(t.TempDir(), "omnarad")
	writeTestExecutable(t, source, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	manifestURL := "https://releases.omnara.test/omnarad/latest/linux-amd64.txt"

	if _, err := installDaemonForTest(context.Background(), home, source, ""); err == nil ||
		err.Error() != "--release-manifest-url is required for a new installation" {
		t.Fatalf("missing manifest URL error = %v", err)
	}

	result, err := installDaemonForTest(context.Background(), home, source, manifestURL)
	require.NoError(t, err, "fresh install")
	require.True(t, result.replaced, "fresh result = %+v", result)
	require.Equal(t, canonicalDaemonPath(home), result.path, "fresh result = %+v", result)
	canonicalBefore, err := os.ReadFile(result.path)
	require.NoError(t, err, "read canonical omnarad")
	receipt, err := loadInstallReceipt(home)
	require.NoError(t, err, "load install receipt")
	require.Equal(t, manifestURL, receipt.ReleaseManifestURL, "release manifest URL")
	assertInstallFileMode(t, result.path, 0o700)
	assertInstallFileMode(t, filepath.Join(home, installReceiptFileName), 0o600)
	assertInstallFileMode(t, filepath.Join(home, installLockFileName), 0o600)

	newSource := filepath.Join(t.TempDir(), "omnarad")
	writeTestExecutable(t, newSource, "#!/bin/sh\nprintf '2.0.0\\n'\n")
	result, err = installDaemonForTest(context.Background(), home, newSource, manifestURL)
	require.NoError(t, err, "reuse install")
	require.False(t, result.replaced, "reuse result = %+v", result)
	canonicalAfter, err := os.ReadFile(result.path)
	require.NoError(t, err, "read reused canonical omnarad")
	require.Equal(t, string(canonicalBefore), string(canonicalAfter), "reuse replaced the canonical omnarad")
}

func TestValidateReleaseManifestURL(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "r2 channel", url: "https://releases.omnara.test/omnarad/latest/linux-amd64.txt"},
		{
			name: "github channel",
			url:  "https://github.com/omnara-ai/omnara/releases/download/omnarad-stable/darwin-arm64.txt",
		},
		{
			name:    "unsupported platform",
			url:     "https://releases.omnara.test/omnarad/latest/freebsd-amd64.txt",
			wantErr: true,
		},
		{
			name:    "query",
			url:     "https://releases.omnara.test/omnarad/latest/linux-amd64.txt?channel=stable",
			wantErr: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := validateReleaseManifestURL(test.url)
			require.Equal(t, test.wantErr, err != nil, "validate release manifest URL error = %v", err)
		})
	}
}

func TestInstallDaemonFreshRetryAfterCopyFailure(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	source := filepath.Join(t.TempDir(), "omnarad")
	writeTestExecutable(t, source, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	require.NoError(t, os.Chmod(source, 0), "make source unreadable")
	manifestURL := "https://releases.omnara.test/omnarad/latest/linux-amd64.txt"

	_, err := installDaemonForTest(context.Background(), home, source, manifestURL)
	require.Error(t, err, "fresh install with unreadable source succeeded")
	for _, path := range []string{filepath.Join(home, installReceiptFileName), filepath.Join(home, "bin")} {
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "partial fresh install left %s: %v", path, err)
	}
	require.NoError(t, os.Chmod(source, 0o700), "restore source permissions")
	_, err = installDaemonForTest(context.Background(), home, source, manifestURL)
	require.NoError(t, err, "retry fresh install")
}

func TestInstallDaemonRejectsUnknownState(t *testing.T) {
	manifestURL := "https://releases.omnara.test/omnarad/latest/linux-amd64.txt"
	source := filepath.Join(t.TempDir(), "omnarad")
	writeTestExecutable(t, source, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	tests := []struct {
		name  string
		setup func(string)
		want  string
	}{
		{
			name: "canonical without receipt",
			setup: func(home string) {
				path := canonicalDaemonPath(home)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				writeTestExecutable(t, path, "#!/bin/sh\nprintf '9.9.9\\n'\n")
			},
			want: "unrecognized installation state",
		},
		{
			name: "daemon state without receipt",
			setup: func(home string) {
				require.NoError(t, os.MkdirAll(filepath.Join(home, localstore.InstallationsDirName, "existing"), 0o700))
			},
			want: "unrecognized installation state",
		},
		{
			name: "damaged receipt",
			setup: func(home string) {
				require.NoError(t, os.MkdirAll(home, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(home, installReceiptFileName), []byte("{\n"), 0o600))
			},
			want: "inspect install receipt",
		},
		{
			name: "future receipt",
			setup: func(home string) {
				require.NoError(t, localstore.WriteJSONAtomic(filepath.Join(home, installReceiptFileName), installReceipt{
					SchemaVersion:      2,
					InstallMethod:      installReceiptMethod,
					ReleaseManifestURL: manifestURL,
				}, 0o600))
			},
			want: "not an Omnara-managed install receipt",
		},
		{
			name: "foreign install method",
			setup: func(home string) {
				require.NoError(t, localstore.WriteJSONAtomic(filepath.Join(home, installReceiptFileName), installReceipt{
					SchemaVersion:      installReceiptVersion,
					InstallMethod:      "package-manager",
					ReleaseManifestURL: manifestURL,
				}, 0o600))
			},
			want: "not an Omnara-managed install receipt",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			testCase.setup(home)
			_, err := installDaemonForTest(context.Background(), home, source, manifestURL)
			require.Error(t, err, "install error")
			require.Contains(t, err.Error(), testCase.want, "install error")
		})
	}
}

func TestInstallDaemonRepairUsesReceipt(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	source := filepath.Join(t.TempDir(), "omnarad")
	writeTestExecutable(t, source, "#!/bin/sh\nprintf '1.2.3\\n'\n")
	repairArtifact := []byte("#!/bin/sh\nprintf '2.0.0\\n'\n")
	digest := sha256.Sum256(repairArtifact)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/linux-amd64.txt":
			_, _ = fmt.Fprintf(w, "version=2.0.0\nurl=%s/omnarad\nsha256=%x\n", server.URL, digest)
		case "/omnarad":
			_, _ = w.Write(repairArtifact)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	manifestURL := server.URL + "/latest/linux-amd64.txt"
	_, err := installDaemonForTest(context.Background(), home, source, manifestURL)
	require.NoError(t, err, "fresh install")
	receiptBefore, err := os.ReadFile(filepath.Join(home, installReceiptFileName))
	require.NoError(t, err, "read install receipt")

	otherURL := "https://other.example.test/omnarad/latest/linux-amd64.txt"
	result, err := installDaemonForTest(context.Background(), home, source, otherURL)
	require.NoError(t, err, "healthy managed reuse = result %+v", result)
	require.False(t, result.replaced, "healthy managed reuse = result %+v", result)
	canonical := canonicalDaemonPath(home)
	require.NoError(t, os.Remove(canonical), "remove canonical omnarad")
	result, err = installDaemonForTest(context.Background(), home, source, otherURL)
	require.NoError(t, err, "repair install = result %+v", result)
	require.True(t, result.replaced, "repair install = result %+v", result)
	repaired, err := os.ReadFile(canonical)
	require.NoError(t, err, "read repaired canonical omnarad")
	require.Equal(t, string(repairArtifact), string(repaired), "repaired canonical omnarad = %q", repaired)
	receiptAfter, err := os.ReadFile(filepath.Join(home, installReceiptFileName))
	require.NoError(t, err, "read repaired receipt")
	require.Equal(t, string(receiptBefore), string(receiptAfter), "repair changed install receipt")
	_, err = os.Stat(filepath.Join(home, "bin", installRepairStagingDirName))
	require.True(t, os.IsNotExist(err), "repair staging directory remains: %v", err)

	require.NoError(t, os.Remove(canonical), "remove repaired canonical omnarad")
	require.NoError(t, os.Mkdir(canonical, 0o700), "create unsafe canonical path")
	_, err = installDaemonForTest(context.Background(), home, source, manifestURL)
	require.Error(t, err, "unsafe canonical error")
	require.Contains(t, err.Error(), "must be a regular file", "unsafe canonical error")
}

func TestRunInstallNoStartFreshAndReuseReceipt(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token-a")
	manifestURL := "https://releases.omnara.test/omnarad/latest/linux-amd64.txt"
	var stdout strings.Builder
	var stderr strings.Builder
	code := Run(context.Background(), []string{"install", "--release-manifest-url", manifestURL, "--no-start"}, nil,
		&stdout, &stderr, discardLogger())
	require.Equal(t, 0, code, "install exit code stderr = %q", stderr.String())
	want := "omnarad installed at " + canonicalDaemonPath(home) + "\n"
	require.Equal(t, want, stdout.String(), "install stdout stderr=%q", stderr.String())
	require.Equal(t, 0, stderr.Len(), "install stdout stderr=%q", stderr.String())
	_, err := loadInstallReceipt(home)
	require.NoError(t, err, "load command install receipt")
	_, err = loadDaemonConfig(home)
	require.NoError(t, err, "load command daemon config")
	writeTestExecutable(t, canonicalDaemonPath(home), "#!/bin/sh\nprintf '1.2.3\\n'\n")

	stdout.Reset()
	stderr.Reset()
	code = Run(context.Background(), []string{"install", "--no-start"}, nil, &stdout, &stderr, discardLogger())
	if code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("repeat install exit code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRunInstallHoldsInstallLockThroughConfiguration(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	observed := make(chan error, 1)
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a", func() {
		lock, acquired, err := tryAcquireInstallLock(home)
		if lock != nil {
			_ = lock.Release()
		}
		if err != nil {
			observed <- err
			return
		}
		if acquired {
			observed <- errors.New("install lock was released before configuration completed")
			return
		}
		observed <- nil
	})
	defer server.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token-a")
	var stderr strings.Builder
	require.Equal(t, 0, Run(
		context.Background(),
		[]string{
			"install",
			"--release-manifest-url",
			"https://releases.omnara.test/omnarad/latest/linux-amd64.txt",
			"--no-start",
		},
		nil,
		&strings.Builder{},
		&stderr,
		discardLogger(),
	), "install exit code stderr = %q", stderr.String())
	require.NoError(t, <-observed)
}

func TestRunInstallRestartsCanonicalDaemon(t *testing.T) {
	if os.Getenv("OMNARA_INSTALL_RESTART_TEST") == "1" {
		os.Exit(Run(context.Background(), []string{"install"}, os.Stdin, os.Stdout, os.Stderr, discardLogger()))
	}

	home := t.TempDir()
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setDaemonEnvironment(t, home, testAPIBaseURL(server.URL), "token-a")
	require.NoError(t, localstore.WriteJSONAtomic(filepath.Join(home, installReceiptFileName), installReceipt{
		SchemaVersion:      installReceiptVersion,
		InstallMethod:      installReceiptMethod,
		ReleaseManifestURL: "https://releases.omnara.test/omnarad/latest/linux-amd64.txt",
	}, 0o600), "write install receipt")
	canonical := canonicalDaemonPath(home)
	require.NoError(t, os.MkdirAll(filepath.Dir(canonical), 0o700), "create daemon bin directory")
	outputPath := filepath.Join(t.TempDir(), "restart-args")
	writeTestExecutable(t, canonical, `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '1.2.3\n'
  exit 0
fi
printf '%s\n' "$@" > "$OMNARA_INSTALL_RESTART_OUTPUT"
`)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunInstallRestartsCanonicalDaemon$")
	cmd.Env = append(os.Environ(), "OMNARA_INSTALL_RESTART_TEST=1", "OMNARA_INSTALL_RESTART_OUTPUT="+outputPath)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "run install helper %s", output)
	if got := readTestFile(t, outputPath); got != restartSubcommand+"\n" {
		t.Fatalf("install reexec args = %q", got)
	}
}

func assertInstallFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err, "stat %s", path)
	require.Equal(t, want, info.Mode().Perm(), "%s", path)
}

func installDaemonForTest(
	ctx context.Context,
	home string,
	executable string,
	releaseManifestURL string,
) (result daemonInstallResult, resultErr error) {
	if err := validateInstallInputs(executable, releaseManifestURL); err != nil {
		return daemonInstallResult{}, err
	}
	if err := localstore.EnsurePrivateDir(home); err != nil {
		return daemonInstallResult{}, err
	}
	lock, err := acquireInstallLock(ctx, home)
	if err != nil {
		return daemonInstallResult{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, lock.Release())
	}()
	return installDaemonLocked(ctx, home, executable, releaseManifestURL)
}
