package providers

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManagedDaemonLauncherPreservesImageEnvironment(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	home := t.TempDir()
	server, requests := managedLauncherTestServer(t, `#!/bin/sh
printf '%s\n' "$@" > "$HOME/daemon-args"
env | sort > "$HOME/daemon-env"
umask > "$HOME/daemon-umask"
`)

	args := managedLauncherTestArgs(t)
	args[2] = `umask${IFS}027;` + args[2]
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
		managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL=" + server.URL + "/api/v1",
		"OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-secret",
		"OMNARA_NO_UPDATE=1",
		"OMNARA_RUNNER_PATH=/runner/bin",
		"OMNARA_DAEMON_SEED_PATH=/image/omnarad",
		"OMNARA_DAEMON_RELEASE_URL=https://releases.example/omnarad/latest",
		"USER_SECRET=user-secret",
		"NO_PROXY=127.0.0.1",
		"no_proxy=127.0.0.1",
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "launcher failed %s", out)

	require.Equal(t, int32(1), requests.Load(), "installer requests")
	require.Equal(t, "--install-only", strings.TrimSpace(string(mustReadFile(t, filepath.Join(home, "installer-args")))),
		"installer args")
	installerEnv := string(mustReadFile(t, filepath.Join(home, "installer-env")))
	for _, value := range []string{
		"OMNARA_API_URL=" + server.URL + "/api/v1",
		"OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-secret",
		"OMNARA_NO_UPDATE=1",
		"OMNARA_RUNNER_PATH=/runner/bin",
		"OMNARA_DAEMON_SEED_PATH=/image/omnarad",
		"OMNARA_DAEMON_RELEASE_URL=https://releases.example/omnarad/latest",
		"USER_SECRET=user-secret",
	} {
		require.Contains(t, installerEnv, value+"\n", "installer environment does not contain %q:\n%s", value,
			installerEnv)
	}
	for _, key := range []string{ManagedBootstrapScriptEnvVar + "="} {
		require.NotContains(t, installerEnv, key, "installer environment contains %q:\n%s", key, installerEnv)
	}

	daemonArgs := mustReadFile(t, filepath.Join(home, "daemon-args"))
	if got := strings.Fields(string(daemonArgs)); len(got) != 2 || got[0] != "start" || got[1] != "--no-service" {
		t.Fatalf("daemon args = %#v, want start --no-service", got)
	}
	daemonEnv := string(mustReadFile(t, filepath.Join(home, "daemon-env")))
	for _, value := range []string{
		"OMNARA_API_URL=" + server.URL + "/api/v1",
		"OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-secret",
		"OMNARA_NO_UPDATE=1",
		"OMNARA_RUNNER_PATH=/runner/bin",
		"OMNARA_DAEMON_SEED_PATH=/image/omnarad",
		"OMNARA_DAEMON_RELEASE_URL=https://releases.example/omnarad/latest",
		"USER_SECRET=user-secret",
	} {
		require.Contains(t, daemonEnv, value+"\n", "daemon environment does not contain %q:\n%s", value,
			daemonEnv)
	}
	for _, key := range []string{ManagedBootstrapScriptEnvVar + "="} {
		require.NotContains(t, daemonEnv, key, "daemon environment contains %q:\n%s", key, daemonEnv)
	}
	wantPath := filepath.Join(home, ".omnarad", "bin") + string(os.PathListSeparator) + os.Getenv("PATH")
	require.Contains(t, daemonEnv, "PATH="+wantPath+"\n",
		"daemon environment does not contain managed PATH %q:\n%s", wantPath, daemonEnv)
	require.Equal(t, "0027", strings.TrimSpace(string(mustReadFile(t, filepath.Join(home, "daemon-umask")))),
		"daemon umask")
}

func TestManagedDaemonLauncherReportsInstallFailures(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	tests := []struct {
		name       string
		statusCode int
		installer  string
		wantStatus int
	}{
		{name: "download", statusCode: http.StatusServiceUnavailable, wantStatus: 22},
		{
			name:       "installer",
			statusCode: http.StatusOK,
			installer:  "#!/bin/sh\necho install-failed >&2\nexit 13\n",
			wantStatus: 13,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			type failureReport struct {
				Stage         string
				ExitStatus    int
				CaptureStatus int
				OutputTail    string
			}
			var installerRequests atomic.Int32
			reports := make(chan failureReport, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/install/omnarad.sh":
					installerRequests.Add(1)
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.installer))
				case "/api/v1/daemon/failures":
					if r.Header.Get("Authorization") != "Bearer machine-token" {
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
					exitStatus, _ := strconv.Atoi(r.URL.Query().Get("exit_status"))
					captureStatus, _ := strconv.Atoi(r.URL.Query().Get("capture_status"))
					output, _ := io.ReadAll(r.Body)
					reports <- failureReport{
						Stage:         r.URL.Query().Get("stage"),
						ExitStatus:    exitStatus,
						CaptureStatus: captureStatus,
						OutputTail:    string(output),
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			args := managedLauncherTestArgs(t)
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = []string{
				"HOME=" + t.TempDir(),
				"PATH=" + os.Getenv("PATH"),
				managedBootstrapScriptTestEnv(ManagedBootScript()),
				"OMNARA_API_URL=" + server.URL + "/api/v1",
				"OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
				"OMNARA_MACHINE_TOKEN=machine-token",
				"NO_PROXY=127.0.0.1",
				"no_proxy=127.0.0.1",
			}
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "launcher succeeded after install failure:\n%s", out)
			require.Equal(t, int32(1), installerRequests.Load(), "installer requests")
			select {
			case report := <-reports:
				if report.Stage != "daemon_install" || report.ExitStatus != tc.wantStatus ||
					report.CaptureStatus != 0 || report.OutputTail == "" {
					t.Fatalf("install failure report = %+v", report)
				}
			default:
				t.Fatal("install failure report was not sent")
			}
		})
	}
}

func TestManagedDaemonLauncherRejectsInsecureInstallerRedirect(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	var redirectedRequests atomic.Int32
	redirected := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirectedRequests.Add(1)
	}))
	t.Cleanup(redirected.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirected.URL, http.StatusFound)
	}))
	t.Cleanup(server.Close)

	args := managedLauncherTestArgs(t)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = []string{
		"HOME=" + t.TempDir(),
		"PATH=" + os.Getenv("PATH"),
		managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL=" + server.URL + "/api/v1",
		"OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
		"NO_PROXY=127.0.0.1",
		"no_proxy=127.0.0.1",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "launcher followed insecure installer redirect:\n%s", out)
	require.Equal(t, int32(0), redirectedRequests.Load(), "redirected installer requests")
}

func TestManagedDaemonLauncherShape(t *testing.T) {
	args := ManagedDaemonLauncherArgs()
	wantCommand := `m=$(umask);umask${IFS}077;b=/tmp/omnarad-bootstrap;printf${IFS}%s${IFS}${OMNARA_BOOTSTRAP_SCRIPT:?}` +
		`|base64${IFS}-d>$b&&unset${IFS}OMNARA_BOOTSTRAP_SCRIPT&&umask${IFS}"$m"&&exec${IFS}/bin/sh${IFS}$b`
	if len(args) != 3 || args[0] != "/bin/sh" || args[1] != "-c" ||
		args[2] != wantCommand {
		t.Fatalf("launcher args = %#v", args)
	}
	if strings.ContainsAny(args[2], " \t\r\n") {
		t.Fatalf("launcher command contains literal whitespace: %q", args[2])
	}
	require.Less(t, len(strings.Join(args, " ")), 1024, "launcher args exceed conservative Unikraft command limit: %#v",
		args)
	require.LessOrEqual(t, len(ManagedBootScriptPayload()), 1936, "bootstrap payload too large")
	script := managedDaemonLauncherScript()
	for _, value := range []string{
		`"${OMNARA_INSTALLER_URL:?}"`,
		"--install-only",
		"b=/usr/local/bin/omnarad",
		`OMNARA_DAEMON_SEED_PATH="${OMNARA_DAEMON_SEED_PATH:-$b}"`,
		"n=.omnarad",
		`h=${OMNARA_HOME:-"${h%/}/$n"}`,
		`export PATH="$h/bin${PATH:+:$PATH}"`,
		`exec "$h/bin/omnarad" start --no-service`,
	} {
		require.Contains(t, script, value, "launcher script missing %q", value)
	}
	for _, value := range []string{"OMNARA_DAEMON_PATH", "run_sanitized", "env -i", "retry_delay"} {
		require.NotContains(t, script, value, "launcher script unexpectedly contains %q", value)
	}
}

func TestManagedDaemonLauncherRejectsMalformedBootstrapPayload(t *testing.T) {
	args := managedLauncherTestArgs(t)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		ManagedBootstrapScriptEnvVar + "=" + base64.StdEncoding.EncodeToString([]byte("exit 0\n")) + "!",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "launcher executed malformed bootstrap payload:\n%s", out)
}

func TestManagedDaemonLauncherAllowsExplicitHomeWithoutHomeEnvironment(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	omnaraHome := t.TempDir()
	server, _ := managedLauncherTestServer(t, `#!/bin/sh
printf 'started\n' > "$OMNARA_HOME/daemon-started"
`)

	args := managedLauncherTestArgs(t)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL=" + server.URL + "/api/v1",
		"OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
		"OMNARA_HOME=" + omnaraHome,
		"NO_PROXY=127.0.0.1",
		"no_proxy=127.0.0.1",
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "launcher failed %s", out)
	require.Equal(t, "started", strings.TrimSpace(string(mustReadFile(t, filepath.Join(omnaraHome, "daemon-started")))),
		"daemon marker")
}

func managedLauncherTestArgs(t *testing.T) []string {
	t.Helper()
	const sharedPath = "b=/tmp/omnarad-bootstrap;"
	args := ManagedDaemonLauncherArgs()
	require.Contains(t, args[2], sharedPath, "launcher bootstrap path")
	dir, err := os.MkdirTemp("/tmp", "omnarad-bootstrap-") //nolint:usetesting // TMPDIR may hold shell-unsafe characters.
	require.NoError(t, err, "create launcher bootstrap dir")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	args[2] = strings.Replace(args[2], sharedPath, "b="+filepath.Join(dir, "omnarad-bootstrap")+";", 1)
	return args
}

func managedBootstrapScriptTestEnv(script string) string {
	return ManagedBootstrapScriptEnvVar + "=" + base64.StdEncoding.EncodeToString([]byte(script))
}

func managedLauncherTestServer(t *testing.T, daemonScript string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	delimiter := "__OMNARAD_TEST_DAEMON__"
	for strings.Contains(daemonScript, delimiter) {
		delimiter += "_"
	}
	var requests atomic.Int32
	installer := fmt.Sprintf(`#!/bin/sh
set -eu
test_dir=${HOME:-$OMNARA_HOME}
printf '%%s\n' "$@" > "$test_dir/installer-args"
env | sort > "$test_dir/installer-env"
daemon_home=${OMNARA_HOME:-"$HOME/.omnarad"}
mkdir -p "$daemon_home/bin"
cat > "$daemon_home/bin/omnarad" <<'%s'
%s%s
chmod 0700 "$daemon_home/bin/omnarad"
`, delimiter, daemonScript, delimiter)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/install/omnarad.sh" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(installer))
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755), "write executable %s", path)
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	return data
}

func TestMachineTokenProxyHost(t *testing.T) {
	for apiURL, want := range map[string]string{
		"https://api.omnara.com/v1":   "api.omnara.com",
		"https://omnara.example:443":  "omnara.example",
		"https://omnara.example:8443": "",
		"http://api.omnara.com/v1":    "",
		"https://10.0.0.5/v1":         "",
		"https://[::1]:8080":          "",
		"":                            "",
		"://bad":                      "",
	} {
		host, err := MachineTokenProxyHost(apiURL)
		if host != want || (err == nil) != (want != "") || err != nil && !errors.Is(err, ErrPermanent) {
			t.Fatalf("MachineTokenProxyHost(%q) = %q, %v; want %q", apiURL, host, err, want)
		}
	}
}

func TestStartupScriptWithoutProxyEnv(t *testing.T) {
	require.Equal(t, "", StartupScriptWithoutProxyEnv(""), "empty startup script")
	want := "unset HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy\necho ready\n"
	require.Equal(t, want, StartupScriptWithoutProxyEnv("echo ready\n"), "startup script")
}
