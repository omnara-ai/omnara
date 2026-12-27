package boxd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBootPayloadExportsEnvBeforeBootScript(t *testing.T) {
	text := string(bootPayload(map[string]string{
		"ZETA":  "last",
		"ALPHA": "it's $HOME `x`",
		"_OK1":  "",
	}, "boot-script"))
	exports := "export ALPHA='it'\\''s $HOME `x`'\nexport ZETA='last'\nexport _OK1=''\n"
	require.Equal(t, "#!/bin/sh\n"+exports+"\nboot-script\n", text, "payload")
}

func TestBootPayloadSkipsNamesTheShellCannotExport(t *testing.T) {
	text := string(bootPayload(map[string]string{
		"GOOD":    "kept",
		"1BAD":    "dropped",
		"BAD-KEY": "dropped",
		"BAD KEY": "dropped",
		"":        "dropped",
	}, ""))
	if !strings.Contains(text, "export GOOD='kept'\n") || strings.Contains(text, "dropped") {
		t.Fatalf("payload exports = %q", text[:min(len(text), 200)])
	}
}

func TestLauncherCommandDetachesBootScript(t *testing.T) {
	command := launcherCommand()
	for _, want := range []string{
		`setsid /bin/sh -c 'echo $$ >"$1/pid" && exec /bin/sh "$1/boot"'`,
		`cat >"$b/boot.tmp"`,
		"already running",
		"</dev/null",
	} {
		require.Contains(t, command, want, "launcher command missing %q:\n%s", want, command)
	}
	require.Equal(t, 2, strings.Count(command, `rm -f "$b/boot"`),
		"launcher command must remove the boot payload whether boot starts or exits early:\n%s", command)
	require.False(t, strings.HasSuffix(command, "\n"), "launcher command must be trimmed")
}
