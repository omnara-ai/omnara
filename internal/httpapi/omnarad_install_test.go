//go:build !integration

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOmnaradInstallRoute(t *testing.T) {
	releaseURL := "https://releases.omnara.test/omnarad/latest"
	apiURL := "https://api.omnara.test/v1"
	server := mustNewUnitServer(t, WithDaemonReleaseURL(releaseURL), WithPublicAPIURL(apiURL))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder,
		httptest.NewRequest(http.MethodGet, "https://app.omnara.test"+omnaradInstallPath, nil))
	require.Equal(t, http.StatusOK, recorder.Code, "installer status")
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"), "installer Cache-Control")
	require.Equal(t, "text/x-shellscript; charset=utf-8", recorder.Header().Get("Content-Type"), "installer Content-Type")
	require.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"), "installer X-Content-Type-Options")
	body := recorder.Body.String()
	require.Contains(t, body, "default_release_url='"+releaseURL+"'",
		"installer does not contain the configured release URL")
	require.Contains(t, body, "default_api_url='"+apiURL+"'",
		"installer does not contain the configured API URL")
	assertShellSyntax(t, recorder.Body.Bytes())
}

func TestOmnaradInstallRouteRequiresReleaseURL(t *testing.T) {
	server := mustNewUnitServer(t)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, omnaradInstallPath, nil))
	require.Equal(t, http.StatusInternalServerError, recorder.Code, "installer status")
}

func TestOmnaradInstallRouteUsesRequestOrigin(t *testing.T) {
	server := mustNewUnitServer(t, WithDaemonReleaseURL("https://releases.omnara.test/omnarad/latest"))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder,
		httptest.NewRequest(http.MethodGet, "http://localhost:5173"+omnaradInstallPath, nil))
	require.Equal(t, http.StatusOK, recorder.Code, "installer status")
	require.Contains(t, recorder.Body.String(), "default_api_url='http://localhost:5173/api/v1'",
		"installer does not contain the request origin")
}

func TestOmnaradInstallerDelegatesWithoutTouchingHome(t *testing.T) {
	requireInstallerShell(t)
	script, err := renderOmnaradInstallScript("https://releases.omnara.test/omnarad/", "https://app.omnara.test")
	require.NoError(t, err, "render installer")
	assertShellSyntax(t, script)
	home := filepath.Join(t.TempDir(), "home")
	marker := filepath.Join(t.TempDir(), "install-args")
	seed := filepath.Join(t.TempDir(), "seed-omnarad")
	writeDelegatingSeed(t, seed, marker)
	shell, err := exec.LookPath("sh")
	require.NoError(t, err, "find sh")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-s", "--", "--install-only")
	cmd.Stdin = strings.NewReader("umask 027\n" + string(script))
	cmd.Env = []string{
		"HOME=" + filepath.Dir(home),
		"SHELL=/bin/zsh",
		"OMNARA_HOME=" + home,
		"OMNARA_DAEMON_SEED_PATH=" + seed,
		"OMNARA_MACHINE_TOKEN=secret-token",
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + t.TempDir(),
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		require.NoError(t, ctx.Err(), "streamed installer timed out")
		t.Fatalf("run streamed installer: %v\n%s", err, output)
	}
	require.NotContains(t, string(output), "malloc:", "streamed installer reported allocator failure:\n%s",
		output)
	assertInstallInvocation(t, marker, true)
	require.Equal(t, "0027", strings.TrimSpace(readTestFile(t, marker+".umask")), "installer delegated with umask")
	_, err = os.Stat(home)
	require.True(t, os.IsNotExist(err), "shell modified OMNARA_HOME before Go install: %v", err)
	_, err = os.Stat(filepath.Join(filepath.Dir(home), ".zshrc"))
	require.True(t, os.IsNotExist(err), "install-only modified shell config: %v", err)

	marker = filepath.Join(t.TempDir(), "normal-install-args")
	writeDelegatingSeed(t, seed, marker)
	_, stderr, err := runInstaller(t, writeInstaller(t, "https://releases.omnara.test/omnarad"), home, nil,
		"OMNARA_DAEMON_SEED_PATH="+seed, "OMNARA_MACHINE_TOKEN=secret-token", "OMNARA_TEST_CREATE_CANONICAL=1")
	require.NoError(t, err, "run normal installer stderr: %s", stderr)
	assertInstallInvocation(t, marker, true)
	require.Equal(t, "restart", strings.TrimSpace(readTestFile(t, marker+".restart")), "restart invocation")
}

func TestOmnaradInstallerConfiguresPath(t *testing.T) {
	releaseURL := "https://releases.omnara.test/omnarad"
	bashPathLine := func(daemonHome string) string {
		return `export PATH="` + filepath.Join(daemonHome, "bin") + `:$PATH"`
	}
	tests := []struct {
		name       string
		shell      string
		platformOS string
		configPath func(string) string
		prepare    func(*testing.T, string)
		wantLine   func(string) string
	}{
		{
			name:  "zsh",
			shell: "/bin/zsh",
			configPath: func(home string) string {
				return filepath.Join(home, ".zshrc")
			},
			wantLine: func(daemonHome string) string {
				return `path=("` + filepath.Join(daemonHome, "bin") + `" $path)`
			},
		},
		{
			name:       "bash_linux",
			shell:      "/bin/bash",
			platformOS: "Linux",
			configPath: func(home string) string {
				return filepath.Join(home, ".bashrc")
			},
			wantLine: bashPathLine,
		},
		{
			name:       "bash_darwin",
			shell:      "/bin/bash",
			platformOS: "Darwin",
			configPath: func(home string) string {
				return filepath.Join(home, ".bash_profile")
			},
			wantLine: bashPathLine,
		},
		{
			name:       "bash_darwin_existing_profile",
			shell:      "/bin/bash",
			platformOS: "Darwin",
			configPath: func(home string) string {
				return filepath.Join(home, ".profile")
			},
			prepare: func(t *testing.T, home string) {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), nil, 0o600))
			},
			wantLine: bashPathLine,
		},
		{
			name:  "fish",
			shell: "/usr/local/bin/fish",
			configPath: func(home string) string {
				return filepath.Join(home, ".config", "fish", "config.fish")
			},
			wantLine: func(daemonHome string) string {
				return `fish_add_path "` + filepath.Join(daemonHome, "bin") + `"`
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			userHome := t.TempDir()
			if testCase.prepare != nil {
				testCase.prepare(t, userHome)
			}
			daemonHome := filepath.Join(userHome, ".omnarad")
			marker := filepath.Join(t.TempDir(), "args")
			seed := filepath.Join(t.TempDir(), "omnarad")
			writeDelegatingSeed(t, seed, marker)
			script := writeInstaller(t, releaseURL)
			extraEnv := []string{
				"OMNARA_DAEMON_SEED_PATH=" + seed,
				"OMNARA_MACHINE_TOKEN=secret-token",
				"OMNARA_TEST_CREATE_CANONICAL=1",
				"SHELL=" + testCase.shell,
			}
			if testCase.platformOS != "" {
				extraEnv = append(extraEnv, "PATH="+fakePlatformPath(t, testCase.platformOS))
			}
			daemonHomes := []string{daemonHome, daemonHome, filepath.Join(userHome, ".omnarad-relocated")}
			for attempt, daemonHome := range daemonHomes {
				stdout, stderr, err := runInstaller(t, script, daemonHome, nil, extraEnv...)
				if err != nil {
					t.Fatalf("run installer attempt %d: %v\nstdout: %s\nstderr: %s", attempt+1, err, stdout, stderr)
				}
			}
			body := readTestFile(t, testCase.configPath(userHome))
			require.Equal(t, 2, strings.Count(body, "# managed by omnarad"), "shell config")
			require.Contains(t, body, testCase.wantLine(daemonHomes[0]), "shell config")
			require.Contains(t, body, testCase.wantLine(daemonHomes[2]), "shell config")
		})
	}
}

func fakePlatformPath(t *testing.T, platformOS string) string {
	t.Helper()
	platformArch := "amd64"
	if platformOS == "Darwin" {
		platformArch = "arm64"
	}
	dir := t.TempDir()
	writeExecutable(t, filepath.Join(dir, "uname"), `#!/bin/sh
case "${1:-}" in
  -s) printf '%s\n' `+shellQuote(platformOS)+` ;;
  -m) printf '%s\n' `+shellQuote(platformArch)+` ;;
  *) exit 1 ;;
esac
`)
	if platformOS == "Darwin" {
		writeExecutable(t, filepath.Join(dir, "sw_vers"), "#!/bin/sh\nprintf '%s\\n' '13.0'\n")
	}
	return dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func TestOmnaradInstallerChecksMacOSVersionBeforeStaging(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		command string
		want    string
	}{
		{"macOS 12", "printf '%s\\n' '12.7.6'", "macOS 13 or later is required (found 12.7.6)"},
		{"unknown", "printf '%s\\n' 'unknown'", "unable to detect macOS version"},
		{"empty", "exit 0", "unable to detect macOS version"},
		{"command failed", "exit 1", "unable to detect macOS version"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			path := fakePlatformPath(t, "Darwin")
			binDir := filepath.SplitList(path)[0]
			writeExecutable(t, filepath.Join(binDir, "sw_vers"), "#!/bin/sh\n"+testCase.command+"\n")
			marker := filepath.Join(t.TempDir(), "staging-attempted")
			writeExecutable(t, filepath.Join(binDir, "mktemp"), "#!/bin/sh\n: > "+shellQuote(marker)+"\nexit 1\n")
			home := filepath.Join(t.TempDir(), "home")
			_, stderr, err := runInstaller(t, writeInstaller(t, "https://releases.omnara.test/omnarad"), home,
				[]string{"--install-only"}, "PATH="+path)
			require.Error(t, err, "installer accepted an unsupported or unknown macOS version")
			require.Contains(t, stderr, testCase.want, "installer stderr = %q, want %q", stderr, testCase.want)
			_, err = os.Stat(marker)
			require.True(t, os.IsNotExist(err), "installer attempted staging before rejecting macOS: %v", err)
			_, err = os.Stat(home)
			require.True(t, os.IsNotExist(err), "installer modified daemon home before rejecting macOS: %v", err)
		})
	}
}

func TestOmnaradInstallerUsesLocalBinAndManualPathFallback(t *testing.T) {
	userHome := t.TempDir()
	daemonHome := filepath.Join(userHome, ".omnarad")
	localBin := filepath.Join(userHome, ".local", "bin")
	require.NoError(t, os.MkdirAll(localBin, 0o700))
	marker := filepath.Join(t.TempDir(), "args")
	seed := filepath.Join(t.TempDir(), "omnarad")
	writeDelegatingSeed(t, seed, marker)
	stdout, stderr, err := runInstaller(t, writeInstaller(t, "https://releases.omnara.test/omnarad"), daemonHome, nil,
		"OMNARA_DAEMON_SEED_PATH="+seed, "OMNARA_MACHINE_TOKEN=secret-token", "OMNARA_TEST_CREATE_CANONICAL=1",
		"SHELL=/bin/zsh", "PATH="+localBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, err, "run local-bin installer stdout: %s\nstderr: %s", stdout, stderr)
	target, err := os.Readlink(filepath.Join(localBin, "omnarad"))
	require.NoError(t, err, "read omnarad symlink")
	require.Equal(t, filepath.Join(daemonHome, "bin", "omnarad"), target, "omnarad symlink target")
	_, err = os.Stat(filepath.Join(userHome, ".zshrc"))
	require.True(t, os.IsNotExist(err), "fast path modified zsh config: %v", err)

	manualHome := t.TempDir()
	manualDaemonHome := filepath.Join(manualHome, ".omnarad")
	manualMarker := filepath.Join(t.TempDir(), "args")
	manualSeed := filepath.Join(t.TempDir(), "omnarad")
	writeDelegatingSeed(t, manualSeed, manualMarker)
	stdout, stderr, err = runInstaller(t, writeInstaller(t, "https://releases.omnara.test/omnarad"), manualDaemonHome,
		nil, "OMNARA_DAEMON_SEED_PATH="+manualSeed, "OMNARA_MACHINE_TOKEN=secret-token",
		"OMNARA_TEST_CREATE_CANONICAL=1", "SHELL=/bin/unknown-shell")
	require.NoError(t, err, "run manual installer stdout: %s\nstderr: %s", stdout, stderr)
	want := `export PATH="` + filepath.Join(manualDaemonHome, "bin") + `:$PATH"`
	require.Contains(t, stdout, want, "manual PATH output = %q, want %q", stdout, want)

	unsafeHome := filepath.Join(t.TempDir(), `home$(printf hacked)"`)
	stdout, stderr, err = runInstaller(t, writeInstaller(t, "https://releases.omnara.test/omnarad"),
		filepath.Join(unsafeHome, ".omnarad"), nil, "OMNARA_DAEMON_SEED_PATH="+manualSeed,
		"OMNARA_MACHINE_TOKEN=secret-token", "OMNARA_TEST_CREATE_CANONICAL=1", "SHELL=/bin/zsh")
	require.NoError(t, err, "run unsafe-path installer stdout: %s\nstderr: %s", stdout, stderr)
	_, err = os.Stat(filepath.Join(unsafeHome, ".zshrc"))
	require.True(t, os.IsNotExist(err), "unsafe path modified zsh config: %v", err)
	require.Contains(t, stdout, "its directory must be added to PATH manually", "unsafe path output = %q",
		stdout)
}

func TestOmnaradInstallerUsesDefaultHomeForRestart(t *testing.T) {
	userHome := t.TempDir()
	marker := filepath.Join(t.TempDir(), "args")
	seed := filepath.Join(t.TempDir(), "omnarad")
	writeDelegatingSeed(t, seed, marker)
	script := writeInstaller(t, "https://releases.omnara.test/omnarad")
	shell, err := exec.LookPath("sh")
	require.NoError(t, err)
	cmd := exec.Command(shell, script)
	cmd.Env = []string{
		"HOME=" + userHome,
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + t.TempDir(),
		"SHELL=/bin/unknown-shell",
		"OMNARA_DAEMON_SEED_PATH=" + seed,
		"OMNARA_MACHINE_TOKEN=secret-token",
		"OMNARA_TEST_CREATE_CANONICAL=1",
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "run default-home installer %s", output)
	require.Equal(t, "restart", strings.TrimSpace(readTestFile(t, marker+".restart")), "restart invocation")
	_, err = os.Stat(filepath.Join(userHome, ".omnarad", "bin", "omnarad"))
	require.NoError(t, err, "stat default canonical daemon")
}

func TestOmnaradInstallerWithoutHomeStillRestarts(t *testing.T) {
	requireInstallerShell(t)
	daemonHome := filepath.Join(t.TempDir(), "daemon")
	marker := filepath.Join(t.TempDir(), "args")
	seed := filepath.Join(t.TempDir(), "omnarad")
	writeDelegatingSeed(t, seed, marker)
	shell, err := exec.LookPath("sh")
	require.NoError(t, err)
	cmd := exec.Command(shell, writeInstaller(t, "https://releases.omnara.test/omnarad"))
	cmd.Env = []string{
		"OMNARA_HOME=" + daemonHome,
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + t.TempDir(),
		"OMNARA_DAEMON_SEED_PATH=" + seed,
		"OMNARA_MACHINE_TOKEN=secret-token",
		"OMNARA_TEST_CREATE_CANONICAL=1",
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "run installer without HOME %s", output)
	require.Equal(t, "restart", strings.TrimSpace(readTestFile(t, marker+".restart")), "restart invocation")
	want := `export PATH="` + filepath.Join(daemonHome, "bin") + `:$PATH"`
	require.Contains(t, string(output), want, "manual PATH output = %q, want %q", output, want)
}

func TestOmnaradInstallerTimeoutTerminatesCommand(t *testing.T) {
	requireInstallerShell(t)
	home := filepath.Join(t.TempDir(), "home")
	marker := filepath.Join(t.TempDir(), "pid")
	wrapperDir := t.TempDir()
	writeExecutable(t, filepath.Join(wrapperDir, "uname"), `#!/bin/sh
printf '%s\n' "$$" > `+shellQuote(marker)+`
exec sleep 30
`)
	script := writeInstaller(t, "https://releases.omnara.test/omnarad")
	_, stderr, err := runInstaller(t, script, home, []string{"--install-only"},
		"PATH="+wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.Error(t, err, "installer succeeded after command timeout")
	require.Contains(t, stderr, "unable to detect operating system", "installer stderr = %q", stderr)
	pidBody, err := os.ReadFile(marker)
	require.NoError(t, err, "read timed command pid")
	pid := strings.TrimSpace(string(pidBody))
	_, err = strconv.Atoi(pid)
	require.NoError(t, err, "timed command pid = %q", pid)
	t.Cleanup(func() { _ = exec.Command("kill", "-KILL", pid).Run() })
	require.Error(t, exec.Command("kill", "-0", pid).Run(), "timed command %s is still running", pid)
}

func TestOmnaradInstallerRejectsInvalidReleaseURL(t *testing.T) {
	requireInstallerShell(t)
	tests := []struct {
		name       string
		releaseURL string
		want       string
	}{
		{
			name:       "query",
			releaseURL: "https://releases.omnara.test/omnarad?channel=stable",
			want:       "must not contain query parameters",
		},
		{name: "missing host", releaseURL: "https://:443/daemon", want: "release URL is invalid"},
		{name: "invalid port", releaseURL: "https://releases.omnara.test:bad/daemon", want: "release URL is invalid"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			seed := filepath.Join(t.TempDir(), "seed")
			writeExecutable(t, seed, "#!/bin/sh\nprintf '%s\\n' '1.2.3'\n")
			_, stderr, err := runInstaller(t, writeInstaller(t, testCase.releaseURL), home, []string{"--install-only"},
				"OMNARA_DAEMON_SEED_PATH="+seed)
			require.Error(t, err, "installer error")
			require.Contains(t, stderr, testCase.want, "installer error")
		})
	}
}

func TestOmnaradInstallerDownloadsVerifiesAndDelegates(t *testing.T) {
	t.Run("http", func(t *testing.T) { testOmnaradInstallerDownload(t, false) })
	t.Run("https", func(t *testing.T) { testOmnaradInstallerDownload(t, true) })
}

func testOmnaradInstallerDownload(t *testing.T, useTLS bool) {
	requireInstallerShell(t)
	curlPath, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is unavailable")
	}
	checksumPath, err := exec.LookPath("sha256sum")
	checksumArgs := ""
	if err != nil {
		checksumPath, err = exec.LookPath("shasum")
		checksumArgs = " -a 256"
	}
	if err != nil {
		t.Skip("sha256sum and shasum are unavailable")
	}
	marker := filepath.Join(t.TempDir(), "install-args")
	artifact := []byte(`#!/bin/sh
case "${1:-}" in
  --version)
    [ -z "${OMNARA_MACHINE_TOKEN+x}" ] || exit 91
    printf '%s\n' '2.3.4'
    ;;
  install)
    [ "${OMNARA_MACHINE_TOKEN:-}" = secret-token ] || exit 92
    printf '%s\n' "$@" > ` + shellQuote(marker) + `
    ;;
  *) exit 90 ;;
esac
`)
	digest := sha256.Sum256(artifact)
	var manifestRequests atomic.Int32
	var artifactRequests atomic.Int32
	var releaseServer *httptest.Server
	releaseServer = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/stable/") && strings.HasSuffix(r.URL.Path, ".txt"):
			manifestRequests.Add(1)
			_, _ = fmt.Fprintf(w, "version=2.3.4\nurl=%s/artifact\nsha256=%x\n", releaseServer.URL, digest)
		case strings.HasPrefix(r.URL.Path, "/bad/") && strings.HasSuffix(r.URL.Path, ".txt"):
			manifestRequests.Add(1)
			_, _ = fmt.Fprintf(w, "version=2.3.4\nurl=%s/artifact\nsha256=%s\n", releaseServer.URL, strings.Repeat("0", 64))
		case r.URL.Path == "/artifact":
			artifactRequests.Add(1)
			_, _ = w.Write(artifact)
		default:
			http.NotFound(w, r)
		}
	}))
	defer releaseServer.Close()

	wrapperDir := t.TempDir()
	writeExecutable(t, filepath.Join(wrapperDir, "curl"), `#!/bin/sh
[ -z "${OMNARA_MACHINE_TOKEN+x}" ] || exit 91
exec `+shellQuote(curlPath)+` "$@"
`)
	writeExecutable(t, filepath.Join(wrapperDir, "sha256sum"), `#!/bin/sh
[ -z "${OMNARA_MACHINE_TOKEN+x}" ] || exit 91
exec `+shellQuote(checksumPath)+checksumArgs+` "$@"
`)
	env := []string{
		"PATH=" + wrapperDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"OMNARA_MACHINE_TOKEN=secret-token", "NO_PROXY=localhost,127.0.0.1", "no_proxy=localhost,127.0.0.1",
	}
	if useTLS {
		releaseServer.StartTLS()
		ca := filepath.Join(t.TempDir(), "ca.pem")
		cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: releaseServer.Certificate().Raw})
		require.NoError(t, os.WriteFile(ca, cert, 0o600))
		env = append(env, "CURL_CA_BUNDLE="+ca)
	} else {
		releaseServer.Start()
	}
	home := filepath.Join(t.TempDir(), "home")
	_, stderr, err := runInstaller(t, writeInstaller(t, "https://releases.omnara.test/default"), home,
		[]string{"--install-only"}, append(env, "OMNARA_DAEMON_RELEASE_URL="+releaseServer.URL+"/stable",
			"OMNARA_DAEMON_SEED_PATH=/does/not/exist")...)
	require.NoError(t, err, "run download installer stderr: %s", stderr)
	assertInstallInvocation(t, marker, true)
	manifestURL := strings.Split(strings.TrimSpace(readTestFile(t, marker)), "\n")[2]
	require.True(t, strings.HasPrefix(manifestURL, releaseServer.URL+"/stable/"), "release manifest URL %q", manifestURL)
	require.NotContains(t, manifestURL, "/latest/", "release manifest URL")

	badHome := filepath.Join(t.TempDir(), "home")
	_, stderr, err = runInstaller(t, writeInstaller(t, releaseServer.URL+"/bad"), badHome,
		[]string{"--install-only"}, env...)
	require.Error(t, err, "bad checksum error")
	require.Contains(t, stderr, "omnarad checksum mismatch", "bad checksum error")
	require.Equal(t, int32(2), manifestRequests.Load(), "release requests")
	require.Equal(t, int32(2), artifactRequests.Load(), "release requests")
}

func assertInstallInvocation(t *testing.T, path string, noStart bool) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(readTestFile(t, path)), "\n")
	wantLen := 3
	if noStart {
		wantLen = 4
	}
	if len(lines) != wantLen || lines[0] != "install" || lines[1] != "--release-manifest-url" ||
		!strings.HasSuffix(lines[2], ".txt") {
		t.Fatalf("install invocation = %q", lines)
	}
	if noStart && lines[3] != "--no-start" {
		t.Fatalf("install invocation = %q", lines)
	}
}

func assertShellSyntax(t *testing.T, script []byte) {
	t.Helper()
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is unavailable")
	}
	shells := []string{shell}
	if dash, err := exec.LookPath("dash"); err == nil && dash != shell {
		shells = append(shells, dash)
	}
	for _, shell := range shells {
		cmd := exec.Command(shell, "-n")
		cmd.Stdin = strings.NewReader(string(script))
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "installer shell syntax with %s %s", shell, output)
	}
}

func requireInstallerShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("omnarad installation supports Linux and macOS")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is unavailable")
	}
}

func writeInstaller(t *testing.T, releaseURL string) string {
	t.Helper()
	requireInstallerShell(t)
	script, err := renderOmnaradInstallScript(releaseURL, "https://app.omnara.test")
	require.NoError(t, err, "render installer")
	assertShellSyntax(t, script)
	path := filepath.Join(t.TempDir(), "omnarad.sh")
	require.NoError(t, os.WriteFile(path, script, 0o700), "write installer")
	return path
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o700), "write executable %s", path)
}

func writeDelegatingSeed(t *testing.T, path, marker string) {
	t.Helper()
	writeExecutable(t, path, `#!/bin/sh
case "${1:-}" in
  --version)
    [ -z "${OMNARA_MACHINE_TOKEN+x}" ] || exit 91
    printf '%s\n' '1.2.3'
    ;;
  install)
    daemon_home=${OMNARA_HOME:-$HOME/.omnarad}
    [ "${OMNARA_MACHINE_TOKEN:-}" = secret-token ] || exit 93
    [ "${OMNARA_API_URL:-}" = https://app.omnara.test ] || exit 94
    umask > `+shellQuote(marker+".umask")+`
    printf '%s\n' "$@" > `+shellQuote(marker)+`
    if [ "${OMNARA_TEST_CREATE_CANONICAL:-0}" = 1 ]; then
      mkdir -p "$daemon_home/bin"
      cp "$0" "$daemon_home/bin/omnarad"
      chmod 0700 "$daemon_home/bin/omnarad"
    fi
    ;;
  restart)
    for install_dir in "${TMPDIR:-/tmp}"/omnarad-install.*; do
      [ ! -e "$install_dir" ] || exit 95
    done
    printf '%s\n' "$@" > `+shellQuote(marker)+`.restart
    ;;
  *) exit 90 ;;
esac
`)
}

func runInstaller(t *testing.T, script, home string, args []string, extraEnv ...string) (string, string, error) {
	t.Helper()
	shell, err := exec.LookPath("sh")
	require.NoError(t, err, "find sh")
	commandArgs := append([]string{script}, args...)
	cmd := exec.Command(shell, commandArgs...)
	cmd.Env = append([]string{
		"HOME=" + filepath.Dir(home),
		"OMNARA_HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + t.TempDir(),
	}, extraEnv...)
	var stdout strings.Builder
	var stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.String(), stderr.String(), err
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	return string(body)
}
