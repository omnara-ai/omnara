//go:build darwin

package omnarad

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLaunchdStartReconcilesService(t *testing.T) {
	home := filepath.Join(t.TempDir(), "daemon home")
	userHome := filepath.Join(t.TempDir(), "user home")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "bin"), 0o700), "create daemon bin")
	writeTestExecutable(t, filepath.Join(home, "bin", "omnarad"), "#!/bin/sh\nexit 0\n")
	require.NoError(t, os.MkdirAll(userHome, 0o700), "create user home")
	commands := filepath.Join(t.TempDir(), "launchctl.commands")
	state := filepath.Join(t.TempDir(), "launchctl.state")
	commandDir := t.TempDir()
	domain := "gui/" + strconv.Itoa(os.Geteuid())
	serviceTarget := domain + "/" + launchdServiceLabel
	launchctl := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %s
if [ "$1" = print ] && [ "$2" = %s ]; then
  [ "${LAUNCHD_NO_DOMAIN:-0}" = 0 ] || { printf 'Could not find domain\n' >&2; exit 3; }
  exit 0
fi
if [ "$1" = print ] && [ "$2" = %s ]; then
  [ -f %s ] || { printf 'Could not find service\n' >&2; exit 3; }
  if [ "${LAUNCHD_STATE_STOPPED:-0}" = 1 ]; then
    printf 'state = waiting\n'
  else
    printf 'state = running\npid = %d\n'
  fi
  exit 0
fi
if [ "$1" = bootout ]; then
  rm -f %s
  exit 0
fi
if [ "$1" = bootstrap ]; then
  : > %s
  exit 0
fi
if [ "$1" = kickstart ] && [ "$2" = -p ]; then
  [ "${LAUNCHD_KICKSTART_FAIL:-0}" = 0 ] || exit 5
  : > %s
  printf '%%d\n' %d
  exit 0
fi
exit 4
`, shellTestQuote(commands), shellTestQuote(domain), shellTestQuote(serviceTarget), shellTestQuote(state), os.Getpid(),
		shellTestQuote(state), shellTestQuote(state), shellTestQuote(state), os.Getpid())
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), launchctl)
	writeTestExecutable(t, filepath.Join(commandDir, "plutil"), "#!/bin/sh\nexit 0\n")
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setConfiguredDaemonEnvironment(t, home, server.URL, "/stored/bin")
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", commandDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var stdout strings.Builder
	var stderr strings.Builder
	require.Equal(t, 0, Run(context.Background(), []string{"start"}, nil, &stdout, &stderr, discardLogger()),
		"start exit code stderr = %q", stderr.String())
	require.Equal(t, "omnarad daemon is running\n", stdout.String(), "start stdout stderr=%q", stderr.String())
	require.Equal(t, 0, stderr.Len(), "start stdout stderr=%q", stderr.String())
	stdout.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"status"}, nil, &stdout, &stderr, discardLogger()),
		"status exit code stderr = %q", stderr.String())
	require.Equal(t, fmt.Sprintf("omnarad is running (launchd, pid %d)\n", os.Getpid()), stdout.String(), "status stdout")
	plistPath := filepath.Join(userHome, "Library", "LaunchAgents", launchdServiceLabel+".plist")
	plist, err := os.ReadFile(plistPath)
	require.NoError(t, err, "read launchd plist")
	for _, value := range []string{
		"<string>" + filepath.Join(home, "bin", "omnarad") + "</string>",
		"<string>run-service</string>",
		"<key>SuccessfulExit</key>\n    <false/>",
		"<key>Crashed</key>\n    <true/>",
		"<key>ThrottleInterval</key>\n  <integer>3</integer>",
		"<integer>30</integer>",
	} {
		require.Contains(t, string(plist), value, "launchd plist missing %q", value)
	}
	require.NotContains(t, string(plist), "<key>Umask</key>",
		"launchd plist overrides user workload umask: %s", plist)
	firstCommands := readTestFile(t, commands)
	require.Contains(t, firstCommands, "bootstrap "+domain+" "+plistPath, "first launchctl commands")
	require.Contains(t, firstCommands, "kickstart -p "+serviceTarget, "first launchctl commands")
	require.NotContains(t, firstCommands, "bootout ", "first launchctl commands")
	before, err := os.Stat(plistPath)
	require.NoError(t, err, "stat launchd plist")
	require.NoError(t, os.WriteFile(commands, nil, 0o600), "clear launchctl commands")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"start"}, nil, &stdout, &stderr, discardLogger()),
		"unchanged start exit code stderr = %q", stderr.String())
	after, err := os.Stat(plistPath)
	require.NoError(t, err, "stat unchanged launchd plist")
	require.True(t, os.SameFile(before, after), "unchanged start replaced launchd plist")
	unchangedCommands := readTestFile(t, commands)
	for _, command := range []string{"bootout ", "bootstrap ", "kickstart "} {
		require.NotContains(t, unchangedCommands, command, "unchanged launchctl commands = %q", unchangedCommands)
	}
	require.NoError(t, os.WriteFile(commands, nil, 0o600), "clear launchctl commands")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"restart"}, nil, &stdout, &stderr, discardLogger()),
		"restart exit code stderr = %q", stderr.String())
	repairCommands := readTestFile(t, commands)
	for _, command := range []string{"bootout " + serviceTarget, "bootstrap " + domain, "kickstart -p " + serviceTarget} {
		require.Contains(t, repairCommands, command, "repair launchctl commands = %q, missing %q",
			repairCommands, command)
	}
	require.NoError(t, os.WriteFile(commands, nil, 0o600), "clear launchctl commands")
	t.Setenv("OMNARA_RUNNER_PATH", "/updated/bin")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 1, Run(context.Background(), []string{"start"}, nil, &stdout, &stderr, discardLogger()),
		"changed start exit code stderr = %q", stderr.String())
	require.Contains(t, stderr.String(), "omnarad uses launchd on this machine", "changed start stderr")
	require.Contains(t, stderr.String(), filepath.Join(home, daemonConfigFileName), "changed start stderr")
	changedCommands := readTestFile(t, commands)
	for _, command := range []string{"bootout " + serviceTarget, "bootstrap " + domain, "kickstart -p " + serviceTarget} {
		require.NotContains(t, changedCommands, command, "config update launchctl commands = %q", changedCommands)
	}
	blockedConfig, err := loadDaemonConfig(home)
	require.NoError(t, err, "load daemon config after override")
	require.Equal(t, "/stored/bin", blockedConfig.RunnerPath, "runner path")
	require.NoError(t, os.Remove(state), "mark launchd service inactive")
	require.NoError(t, os.WriteFile(commands, nil, 0o600), "clear launchctl commands")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 1, Run(context.Background(), []string{"start"}, nil, &stdout, &stderr, discardLogger()),
		"stopped managed start exit code stderr = %q", stderr.String())
	require.Contains(t, stderr.String(), "omnarad uses launchd on this machine", "stopped managed start stderr")
	stoppedCommands := readTestFile(t, commands)
	for _, command := range []string{"bootout ", "bootstrap ", "kickstart "} {
		require.NotContains(t, stoppedCommands, command, "stopped managed start launchctl commands = %q",
			stoppedCommands)
	}
	require.NoError(t, os.WriteFile(commands, nil, 0o600), "clear launchctl commands")
	require.NoError(t, os.WriteFile(state, nil, 0o600), "mark launchd service running")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 0, Run(context.Background(), []string{"start", "--no-service"}, nil, &stdout, &stderr,
		discardLogger()), "explicit no-service exit code stderr = %q", stderr.String())
	require.Equal(t, 0, stdout.Len(), "explicit no-service stdout=%q stderr=%q", stdout.String(), stderr.String())
	require.Equal(t, 0, stderr.Len(), "explicit no-service stdout=%q stderr=%q", stdout.String(), stderr.String())
	noServiceCommands := readTestFile(t, commands)
	require.Contains(t, noServiceCommands, "bootout "+serviceTarget, "explicit no-service launchctl commands")
	require.NotContains(t, noServiceCommands, "bootstrap ", "explicit no-service launchctl commands")
	require.NotContains(t, noServiceCommands, "kickstart ", "explicit no-service launchctl commands")
	require.NoError(t, os.WriteFile(commands, nil, 0o600), "clear launchctl commands")
	t.Setenv("OMNARA_RUNNER_PATH", "")
	t.Setenv("LAUNCHD_STATE_STOPPED", "1")
	t.Setenv("LAUNCHD_KICKSTART_FAIL", "1")
	stdout.Reset()
	stderr.Reset()
	require.Equal(t, 1, Run(context.Background(), []string{"start"}, nil, &stdout, &stderr, discardLogger()),
		"failed kickstart exit code stderr = %q", stderr.String())
	require.Contains(t, stderr.String(), "kickstart", "failed kickstart stderr")
}

func TestLaunchdUnavailable(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	userHome := filepath.Join(t.TempDir(), "user-home")
	require.NoError(t, os.MkdirAll(userHome, 0o700), "create user home")
	commandDir := t.TempDir()
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), `#!/bin/sh
printf 'Could not find domain\n' >&2
exit 3
`)
	server := bootstrapServer(t, "token-a", "inst-a", "mch-a")
	defer server.Close()
	setConfiguredDaemonEnvironment(t, home, server.URL, "/bin")
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", commandDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stdout strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	stderr := cancelWriter{cancel: cancel}
	require.Equal(t, 0, Run(ctx, []string{"start"}, nil, &stdout, &stderr, discardLogger()),
		"unavailable launchd exit code")
	if stdout.Len() != 0 || stderr.String() != "warning: no launchd/systemd user service manager is available; "+
		"running omnarad with foreground restart supervision\n" {
		t.Fatalf("unavailable launchd stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	_, err := os.Stat(filepath.Join(userHome, "Library", "LaunchAgents"))
	require.True(t, os.IsNotExist(err), "launchd directory exists after unavailable probe: %v", err)
}

func TestLaunchdStop(t *testing.T) {
	home := t.TempDir()
	process, _ := startLockOwnerHelper(t, home)
	commands := filepath.Join(t.TempDir(), "commands")
	domain := "gui/" + strconv.Itoa(os.Geteuid())
	target := domain + "/" + launchdServiceLabel
	commandDir := t.TempDir()
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %s
if [ "$1" = print ] && [ "$2" = %s ]; then exit 0; fi
if [ "$1" = print ] && [ "$2" = %s ]; then
  printf 'state = running\npid = %d\n'
  exit 0
fi
if [ "$1" = bootout ]; then exit 0; fi
exit 4
`, shellTestQuote(commands), shellTestQuote(domain), shellTestQuote(target), os.Getpid()))
	t.Setenv("OMNARA_HOME", home)
	t.Setenv("PATH", commandDir)
	var stdout strings.Builder
	var stderr strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.Equal(t, 0, Run(ctx, []string{"stop"}, nil, &stdout, &stderr, discardLogger()), "stop exit code stderr = %q",
		stderr.String())
	require.Contains(t, readTestFile(t, commands), "bootout "+target, "launchctl commands")
	require.NoError(t, process.Wait(), "wait for lock owner")
}

func TestLaunchdUninstallRemovesMatchingService(t *testing.T) {
	home := filepath.Join(t.TempDir(), "daemon-home")
	userHome := filepath.Join(t.TempDir(), "user-home")
	plistDir := filepath.Join(userHome, "Library", "LaunchAgents")
	require.NoError(t, os.MkdirAll(plistDir, 0o700), "create launchd directory")
	plist, err := renderLaunchdPlist(home, userHome, "/opt/omnarad", filepath.Join(home, "daemon.log"))
	require.NoError(t, err, "render launchd plist")
	plistPath := filepath.Join(plistDir, launchdServiceLabel+".plist")
	require.NoError(t, os.WriteFile(plistPath, plist, 0o644), "write launchd plist")
	commands := filepath.Join(t.TempDir(), "commands")
	domain := "gui/" + strconv.Itoa(os.Geteuid())
	target := domain + "/" + launchdServiceLabel
	commandDir := t.TempDir()
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %s
if [ "$1" = print ] && [ "$2" = %s ]; then exit 0; fi
if [ "$1" = print ] && [ "$2" = %s ]; then printf 'path = %%s\nstate = running\npid = %d\n' %s; exit 0; fi
if [ "$1" = bootout ]; then exit 0; fi
exit 4
`, shellTestQuote(commands), shellTestQuote(domain), shellTestQuote(target), os.Getpid(), shellTestQuote(plistPath)))
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", commandDir)
	require.NoError(t, uninstallDaemonService(context.Background(), home), "uninstall launchd service")
	_, err = os.Lstat(plistPath)
	require.True(t, os.IsNotExist(err), "launchd plist still exists: %v", err)
	require.Contains(t, readTestFile(t, commands), "bootout "+target, "launchctl commands")
}

func TestLaunchdUninstallRejectsRegisteredForeignDefinition(t *testing.T) {
	home := filepath.Join(t.TempDir(), "daemon-home")
	userHome := filepath.Join(t.TempDir(), "user-home")
	plistDir := filepath.Join(userHome, "Library", "LaunchAgents")
	require.NoError(t, os.MkdirAll(plistDir, 0o700))
	plist, err := renderLaunchdPlist(home, userHome, "/opt/omnarad", filepath.Join(home, "daemon.log"))
	require.NoError(t, err)
	plistPath := filepath.Join(plistDir, launchdServiceLabel+".plist")
	require.NoError(t, os.WriteFile(plistPath, plist, 0o600))
	commands := filepath.Join(t.TempDir(), "commands")
	domain := "gui/" + strconv.Itoa(os.Geteuid())
	target := domain + "/" + launchdServiceLabel
	commandDir := t.TempDir()
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %s
if [ "$1" = print ] && [ "$2" = %s ]; then exit 0; fi
if [ "$1" = print ] && [ "$2" = %s ]; then
  printf 'path = /Library/LaunchAgents/com.omnara.omnarad.plist\nstate = running\npid = %d\n'
  exit 0
fi
if [ "$1" = bootout ]; then exit 0; fi
exit 4
`, shellTestQuote(commands), shellTestQuote(domain), shellTestQuote(target), os.Getpid()))
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", commandDir)
	err = uninstallDaemonService(context.Background(), home)
	require.Error(t, err, "uninstall error")
	require.Contains(t, err.Error(), "registered from an unowned definition", "uninstall error")
	_, err = os.Stat(plistPath)
	require.NoError(t, err, "owned plist was removed")
	require.NotContains(t, readTestFile(t, commands), "bootout "+target, "launchctl commands")
}

func TestLaunchdUninstallRejectsRegisteredServiceWithoutDefinition(t *testing.T) {
	home := filepath.Join(t.TempDir(), "daemon-home")
	userHome := filepath.Join(t.TempDir(), "user-home")
	commands := filepath.Join(t.TempDir(), "commands")
	domain := "gui/" + strconv.Itoa(os.Geteuid())
	target := domain + "/" + launchdServiceLabel
	commandDir := t.TempDir()
	writeTestExecutable(t, filepath.Join(commandDir, "launchctl"), fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %s
if [ "$1" = print ] && [ "$2" = %s ]; then exit 0; fi
if [ "$1" = print ] && [ "$2" = %s ]; then printf 'state = waiting\n'; exit 0; fi
if [ "$1" = bootout ]; then exit 0; fi
exit 4
`, shellTestQuote(commands), shellTestQuote(domain), shellTestQuote(target)))
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", commandDir)
	err := uninstallDaemonService(context.Background(), home)
	require.Error(t, err, "uninstall error")
	require.Contains(t, err.Error(), "registered without an owned service definition", "uninstall error")
	require.NotContains(t, readTestFile(t, commands), "bootout "+target, "launchctl commands")
}

func TestLaunchdUninstallRejectsUnavailableManager(t *testing.T) {
	home := filepath.Join(t.TempDir(), "daemon-home")
	userHome := filepath.Join(t.TempDir(), "user-home")
	plistDir := filepath.Join(userHome, "Library", "LaunchAgents")
	require.NoError(t, os.MkdirAll(plistDir, 0o700))
	plist, err := renderLaunchdPlist(home, userHome, "/opt/omnarad", filepath.Join(home, "daemon.log"))
	require.NoError(t, err)
	plistPath := filepath.Join(plistDir, launchdServiceLabel+".plist")
	require.NoError(t, os.WriteFile(plistPath, plist, 0o600))
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", t.TempDir())
	err = uninstallDaemonService(context.Background(), home)
	require.Error(t, err, "uninstall error")
	require.Contains(t, err.Error(), "launchd is unavailable", "uninstall error")
	_, err = os.Stat(plistPath)
	require.NoError(t, err, "launchd plist was removed")
}

func TestLaunchdUninstallRejectsDifferentHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "daemon-home")
	userHome := filepath.Join(t.TempDir(), "user-home")
	plistDir := filepath.Join(userHome, "Library", "LaunchAgents")
	require.NoError(t, os.MkdirAll(plistDir, 0o700))
	plist, err := renderLaunchdPlist("/other/home", userHome, "/opt/omnarad", "/tmp/daemon.log")
	require.NoError(t, err)
	plistPath := filepath.Join(plistDir, launchdServiceLabel+".plist")
	require.NoError(t, os.WriteFile(plistPath, plist, 0o600))
	t.Setenv("HOME", userHome)
	t.Setenv("PATH", t.TempDir())
	err = uninstallDaemonService(context.Background(), home)
	require.Error(t, err, "uninstall error")
	require.Contains(t, err.Error(), "does not belong", "uninstall error")
	_, err = os.Stat(plistPath)
	require.NoError(t, err, "launchd plist was removed")
}

func TestLaunchdServiceReadyRequiresLivePID(t *testing.T) {
	require.False(t, launchdServiceReady(launchdServiceState{registered: true, running: true}),
		"launchd service without a PID reported ready")
	require.True(t, launchdServiceReady(launchdServiceState{registered: true, running: true, pid: os.Getpid()}),
		"launchd service with a live PID reported unready")
}

func TestRenderLaunchdPlistEscapesValues(t *testing.T) {
	body, err := renderLaunchdPlist("/tmp/a&b", "/tmp/<home>", `/tmp/"bin"`, "/tmp/a>b.log")
	require.NoError(t, err, "render launchd plist")
	for _, value := range []string{
		"<key>ProgramArguments</key>\n  <array>\n    <string>/tmp/&#34;bin&#34;</string>\n    <string>run-service</string>",
		"<key>OMNARA_HOME</key>\n    <string>/tmp/a&amp;b</string>",
		"<key>HOME</key>\n    <string>/tmp/&lt;home&gt;</string>",
		"<key>StandardOutPath</key>\n  <string>/tmp/a&gt;b.log</string>",
		"<key>StandardErrorPath</key>\n  <string>/tmp/a&gt;b.log</string>",
		"<key>WorkingDirectory</key>\n  <string>/tmp/&lt;home&gt;</string>",
	} {
		require.Contains(t, string(body), value, "launchd plist missing expected content %q: %s", value, body)
	}
	_, err = renderLaunchdPlist("/tmp/bad\npath", "/tmp/home", "/tmp/bin", "/tmp/log")
	require.Error(t, err, "launchd plist accepted control character")
}
