//go:build live

package providers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"

	"github.com/omnara-ai/omnara/internal/livetunnel"
	"github.com/stretchr/testify/require"
)

func TestLiveTunnelInstallerUsesProxyPlaceholders(t *testing.T) {
	t.Setenv("CI_TUNNEL_SECRET_PREFIX", "test-run")
	t.Setenv("CF_ACCESS_CLIENT_SECRET", "runner-only-secret")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(livetunnel.ClientID) != "stand-in-id" || r.Header.Get(livetunnel.ClientSecret) != "stand-in-key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		requests.Add(1)
		if r.URL.Path == "/install/omnarad.sh" {
			_, _ = io.WriteString(w, `#!/bin/sh
set -eu
base=${OMNARA_INSTALLER_URL%/install/omnarad.sh}
env -i PATH="$PATH" curl -qfsSL --max-redirs 5 "$base/omnarad-releases/linux-amd64.txt"
mkdir -p "$HOME/.omnarad/bin"
env -i PATH="$PATH" curl -qfsSL -o "$HOME/.omnarad/bin/omnarad" "$base/omnarad-releases/omnarad-linux-amd64"
chmod +x "$HOME/.omnarad/bin/omnarad"
`)
		} else {
			_, _ = io.WriteString(w, "#!/bin/sh\nexit 0\n")
		}
	}))
	defer server.Close()

	script := ManagedBootScript()
	require.NotContains(t, script, "runner-only-secret")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "OMNARA_INSTALLER_URL=" + server.URL + "/install/omnarad.sh",
		"OMNARA_MACHINE_TOKEN=machine", "OMNARA_PROXY_ID=stand-in-id", "OMNARA_PROXY_KEY=stand-in-key",
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Equal(t, int32(3), requests.Load())
}
