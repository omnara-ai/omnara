package providers

import (
	"bufio"
	"encoding/base64"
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
	"time"

	"github.com/stretchr/testify/require"
)

func TestBuildManagedMachineEnv(t *testing.T) {
	startupScript := "echo ready\n"
	env, err := BuildManagedMachineEnv("  https://api.omnara.test/v1///  ", "machine-token", startupScript,
		map[string]string{"APP_ENV": "production", "GITHUB_TOKEN": "resolved-secret"})
	require.NoError(t, err, "build managed machine env")
	if len(env) != 6 || env["OMNARA_API_URL"] != "https://api.omnara.test/v1" ||
		env["OMNARA_INSTALLER_URL"] != "https://api.omnara.test/install/omnarad.sh" ||
		env["OMNARA_MACHINE_TOKEN"] != "machine-token" ||
		env[startupScriptEnvVar] != base64.StdEncoding.EncodeToString([]byte(startupScript)) ||
		env["APP_ENV"] != "production" ||
		env["GITHUB_TOKEN"] != "resolved-secret" {
		t.Fatalf("managed machine env = %+v", env)
	}
}

func TestBuildManagedMachineEnvWithoutMachineEnv(t *testing.T) {
	env, err := BuildManagedMachineEnv("https://api.omnara.test/v1", "machine-token", "", nil)
	require.NoError(t, err, "build managed machine env")
	require.Len(t, env, 3, "managed machine env")
	require.Equal(t, "https://api.omnara.test/v1", env["OMNARA_API_URL"], "managed machine env")
	require.Equal(t, "https://api.omnara.test/install/omnarad.sh", env["OMNARA_INSTALLER_URL"], "managed machine env")
	require.Equal(t, "machine-token", env["OMNARA_MACHINE_TOKEN"], "managed machine env")
}

func TestBuildManagedMachineEnvRejectsReservedMachineEnv(t *testing.T) {
	_, err := BuildManagedMachineEnv("https://api.omnara.test/v1", "machine-token", "",
		map[string]string{"omnara_api_url": "spoofed"})
	require.Error(t, err, "build managed machine env error")
	require.Contains(t, err.Error(), "reserved OMNARA_ key", "build managed machine env error")
}

func TestBuildManagedMachineEnvRejectsRelativeAPIURL(t *testing.T) {
	_, err := BuildManagedMachineEnv("/api/v1", "machine-token", "", nil)
	require.Error(t, err, "build managed machine env error")
	require.Contains(t, err.Error(), "must be absolute", "build managed machine env error")
}

func TestManagedMachineStartupRunsStartupScriptBeforeDaemon(t *testing.T) {
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "startup-marker")
	server, requests := managedLauncherTestServer(t, fmt.Sprintf(
		"#!/bin/sh\nif [ ! -f %q ]; then echo startup-marker-missing; exit 9; fi\n"+
			"if env | grep -q '^%s='; then echo payload-leaked; exit 8; fi\necho daemon-started\n",
		markerPath, startupScriptEnvVar,
	))
	startupScript := fmt.Sprintf("cat >/dev/null\numask > %q\necho startup-ran > %q\n", markerPath+".umask", markerPath)
	startupScriptPayload := base64.StdEncoding.EncodeToString([]byte(startupScript))
	fakeBin := managedStartupTestBin(t, dir, startupScriptPayload, startupScript)

	args := managedLauncherTestArgs(t)
	args[2] = `umask${IFS}027;` + args[2]
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "HOME="+dir, managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL="+server.URL+"/api/v1", "OMNARA_INSTALLER_URL="+server.URL+"/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-token", startupScriptEnvVar+"="+startupScriptPayload,
		"PATH="+fakeBin+":"+os.Getenv("PATH"), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "launcher failed %s", out)
	require.Contains(t, string(out), "daemon-started", "launcher output = %q, want daemon-started", out)
	require.Equal(t, int32(1), requests.Load(), "launcher requests")
	require.Equal(t, "startup-ran", strings.TrimSpace(string(mustReadFile(t, markerPath))), "startup marker")
	require.Equal(t, "0027", strings.TrimSpace(string(mustReadFile(t, markerPath+".umask"))), "startup script umask")
}

func TestManagedMachineStartupFailurePreventsDaemonStart(t *testing.T) {
	dir := t.TempDir()
	type failureReport struct {
		Stage         string
		ExitStatus    int
		CaptureStatus int
		OutputTail    []byte
	}
	reports := make(chan failureReport, 1)
	var attempts atomic.Int32
	var rateLimitedAt, retriedAt atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/daemon/failures" || r.Header.Get("Authorization") != "Bearer machine-token" ||
			r.Header.Get("Content-Type") != "text/plain" {
			http.NotFound(w, r)
			return
		}
		switch attempts.Add(1) {
		case 1:
			rateLimitedAt.Store(time.Now().UnixNano())
			w.Header().Set("Retry-After", "2")
			http.Error(w, `{"code":"rate_limited"}`, http.StatusTooManyRequests)
			return
		case 2:
			retriedAt.Store(time.Now().UnixNano())
			http.Error(w, `{"code":"machine_token_not_injected"}`, http.StatusUnauthorized)
			return
		}
		exitStatus, err := strconv.Atoi(r.URL.Query().Get("exit_status"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		captureStatus, err := strconv.Atoi(r.URL.Query().Get("capture_status"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		outputTail, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reports <- failureReport{
			Stage:         r.URL.Query().Get("stage"),
			ExitStatus:    exitStatus,
			CaptureStatus: captureStatus,
			OutputTail:    outputTail,
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	wantTail := strings.Repeat("t", 4*1024)
	startupScript := "printf '%s' " + strconv.Quote("discarded"+wantTail) + "\nexit 7\n"
	startupScriptPayload := base64.StdEncoding.EncodeToString([]byte(startupScript))
	fakeBin := managedStartupTestBin(t, dir, startupScriptPayload, startupScript)

	args := managedLauncherTestArgs(t)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "HOME="+dir, managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL="+server.URL+"/api/v1", "OMNARA_INSTALLER_URL="+server.URL+"/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-token", startupScriptEnvVar+"="+startupScriptPayload,
		"PATH="+fakeBin+":"+os.Getenv("PATH"), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	out, err := cmd.CombinedOutput()
	output := string(out)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "launcher error output = %q, want exit status 7", output)
	require.Equal(t, 7, exitErr.ExitCode(), "launcher error output = %q, want exit status 7", output)
	require.NotContains(t, output, "daemon-started", "launcher output = %q, want daemon not to start", output)
	require.Equal(t, int32(3), attempts.Load(), "failure report attempts")
	if wait := time.Duration(retriedAt.Load() - rateLimitedAt.Load()); wait < 2*time.Second {
		t.Fatalf("failure report retried %s after a 429, want at least its 2s Retry-After", wait)
	}
	select {
	case report := <-reports:
		require.Equal(t, "startup_script", report.Stage, "failure report status tail_bytes=%d", len(report.OutputTail))
		require.Equal(t, 7, report.ExitStatus, "failure report status tail_bytes=%d", len(report.OutputTail))
		require.Equal(t, 0, report.CaptureStatus, "failure report status tail_bytes=%d", len(report.OutputTail))
		require.Equal(t, "d"+wantTail, string(report.OutputTail), "failure report status tail_bytes=%d",
			len(report.OutputTail))
	default:
		t.Fatal("startup failure report was not sent")
	}
}

func TestManagedMachineStartupBlocksDaemonUntilStartupScriptFinishes(t *testing.T) {
	dir := t.TempDir()
	server, _ := managedLauncherTestServer(t, "#!/bin/sh\necho daemon-started\n")
	startupScript := "echo startup-running\nread release\necho startup-done\n"
	startupScriptPayload := base64.StdEncoding.EncodeToString([]byte(startupScript))
	fakeBin := managedStartupTestBin(t, dir, startupScriptPayload, startupScript)

	args := managedLauncherTestArgs(t)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "HOME="+dir, managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL="+server.URL+"/api/v1", "OMNARA_INSTALLER_URL="+server.URL+"/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-token", startupScriptEnvVar+"="+startupScriptPayload,
		"PATH="+fakeBin+":"+os.Getenv("PATH"), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err, "stdin pipe")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err, "stdout pipe")
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err, "stderr pipe")
	require.NoError(t, cmd.Start(), "start launcher")
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		go func() {
			_, _ = io.Copy(io.Discard, stdout)
		}()
		go func() {
			_, _ = io.Copy(io.Discard, stderr)
		}()
		waitDone := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(500 * time.Millisecond):
		}
	})
	outputLine := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		if scanner.Scan() {
			outputLine <- scanner.Text()
			return
		}
		outputLine <- ""
	}()
	stderrLines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			stderrLines <- scanner.Text()
		}
		close(stderrLines)
	}()
	waitForStderrLine := func(want string) {
		t.Helper()
		for {
			select {
			case line, ok := <-stderrLines:
				require.True(t, ok, "launcher stderr closed before %q", want)
				if line == want {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("launcher stderr did not print %q", want)
			}
		}
	}
	waitForStderrLine("startup-running")
	select {
	case line := <-outputLine:
		t.Fatalf("launcher output line = %q, want daemon blocked while startup runs", line)
	default:
	}
	_, err = io.WriteString(stdin, "release\n")
	require.NoError(t, err, "release startup script")
	waitForStderrLine("startup-done")
	select {
	case line := <-outputLine:
		require.Equal(t, "daemon-started", line, "launcher output line")
	case <-time.After(5 * time.Second):
		t.Fatalf("daemon did not start after startup script finished")
	}
}

func TestManagedMachineStartupDoesNotWaitForBackgroundOutput(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		backgroundPIDPath := filepath.Join(dir, "background.pid")
		t.Cleanup(func() { killProcessFromPIDFile(backgroundPIDPath) })
		daemonMarkerPath := filepath.Join(dir, "daemon-started")
		server, requests := managedLauncherTestServer(t,
			fmt.Sprintf("#!/bin/sh\necho started > %q\n", daemonMarkerPath))
		startupScript := fmt.Sprintf("sleep 30 &\necho $! > %q\nexit 0\n", backgroundPIDPath)

		out, duration, err := runManagedStartupWithFileOutput(t, dir, server.URL, startupScript)
		require.NoError(t, err, "launcher failed %s", out)
		if duration >= 3*time.Second {
			t.Fatalf("launcher duration = %s, want background output not to block daemon", duration)
		}
		require.Equal(t, "started", strings.TrimSpace(string(mustReadFile(t, daemonMarkerPath))), "daemon marker")
		require.Equal(t, int32(1), requests.Load(), "launcher requests")
	})

	t.Run("failure", func(t *testing.T) {
		dir := t.TempDir()
		backgroundPIDPath := filepath.Join(dir, "background.pid")
		t.Cleanup(func() { killProcessFromPIDFile(backgroundPIDPath) })
		type failureReport struct {
			Stage         string
			ExitStatus    int
			CaptureStatus int
			OutputTail    []byte
		}
		reports := make(chan failureReport, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/daemon/failures" || r.Header.Get("Authorization") != "Bearer machine-token" ||
				r.Header.Get("Content-Type") != "text/plain" {
				http.NotFound(w, r)
				return
			}
			exitStatus, err := strconv.Atoi(r.URL.Query().Get("exit_status"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			captureStatus, err := strconv.Atoi(r.URL.Query().Get("capture_status"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			outputTail, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reports <- failureReport{
				Stage:         r.URL.Query().Get("stage"),
				ExitStatus:    exitStatus,
				CaptureStatus: captureStatus,
				OutputTail:    outputTail,
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)
		startupScript := fmt.Sprintf("echo background-failure\nsleep 30 &\necho $! > %q\nexit 7\n", backgroundPIDPath)

		out, duration, err := runManagedStartupWithFileOutput(t, dir, server.URL, startupScript)
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "launcher error output = %q, want exit status 7", out)
		require.Equal(t, 7, exitErr.ExitCode(), "launcher error output = %q, want exit status 7", out)
		if duration >= 3*time.Second {
			t.Fatalf("launcher duration = %s, want background output not to block failure report", duration)
		}
		select {
		case report := <-reports:
			require.Equal(t, "startup_script", report.Stage, "failure report status")
			require.Equal(t, 7, report.ExitStatus, "failure report status")
			require.NotEqual(t, 0, report.CaptureStatus, "failure report status")
			require.Len(t, report.OutputTail, 0, "failure report status")
		default:
			t.Fatal("startup failure report was not sent")
		}
	})
}

func runManagedStartupWithFileOutput(
	t *testing.T,
	dir string,
	serverURL string,
	startupScript string,
) ([]byte, time.Duration, error) {
	t.Helper()
	startupScriptPayload := base64.StdEncoding.EncodeToString([]byte(startupScript))
	fakeBin := managedStartupTestBin(t, dir, startupScriptPayload, startupScript)
	outputPath := filepath.Join(dir, "launcher-output")
	outputFile, err := os.Create(outputPath)
	require.NoError(t, err, "create launcher output")
	args := managedLauncherTestArgs(t)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "HOME="+dir, managedBootstrapScriptTestEnv(ManagedBootScript()),
		"OMNARA_API_URL="+serverURL+"/api/v1", "OMNARA_INSTALLER_URL="+serverURL+"/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine-token", startupScriptEnvVar+"="+startupScriptPayload,
		"PATH="+fakeBin+":"+os.Getenv("PATH"), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	cmd.Stdout = outputFile
	cmd.Stderr = outputFile
	startedAt := time.Now()
	runErr := cmd.Run()
	duration := time.Since(startedAt)
	require.NoError(t, outputFile.Close(), "close launcher output")
	return mustReadFile(t, outputPath), duration, runErr
}

func killProcessFromPIDFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return
	}
	process, err := os.FindProcess(pid)
	if err == nil {
		_ = process.Kill()
	}
}

func managedStartupTestBin(t *testing.T, dir, expectedPayload, startupScript string) string {
	t.Helper()
	realBase64, err := exec.LookPath("base64")
	require.NoError(t, err, "find base64")
	bootstrapPayload := ManagedBootScriptPayload()
	fakeBin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(fakeBin, 0o755), "mkdir fake bin")
	delimiter := "__OMNARA_STARTUP_SCRIPT_EOF__"
	for strings.Contains(startupScript, delimiter) {
		delimiter += "_"
	}
	if !strings.HasSuffix(startupScript, "\n") {
		startupScript += "\n"
	}
	writeExecutable(t, filepath.Join(fakeBin, "base64"), fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" != "-d" ]; then
  exec %s "$@"
fi
payload=$(cat)
if [ "$payload" = %s ]; then
  printf '%%s' "$payload" | %s -d
  exit $?
fi
if [ "$payload" != %s ]; then
  echo "unexpected startup script payload" >&2
  exit 2
fi
cat <<'%s'
%s%s
`, strconv.Quote(realBase64), strconv.Quote(bootstrapPayload), strconv.Quote(realBase64), strconv.Quote(expectedPayload), delimiter, startupScript, delimiter))
	return fakeBin
}
