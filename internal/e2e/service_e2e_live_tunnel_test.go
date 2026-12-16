//go:build integration && servicee2e && live

package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/livetunnel"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/daytona"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/novita"
	"github.com/omnara-ai/omnara/internal/machinepool/providers/superserve"
	"github.com/stretchr/testify/require"
)

const tunnelRunHeader = "X-Omnara-Test-Run"

var liveTunnelClient = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type liveTunnel struct {
	origin, token, id, key, prefix string
}

func readLiveTunnel(t *testing.T) liveTunnel {
	t.Helper()
	take := func(name string) string {
		value := os.Getenv(name)
		t.Setenv(name, "") // Do not pass credentials to builds or unrelated subprocesses.
		return value
	}
	c := liveTunnel{
		origin: take("CI_TUNNEL_URL"), token: take("CF_TUNNEL_TOKEN"),
		id: take("CF_ACCESS_CLIENT_ID"), key: take("CF_ACCESS_CLIENT_SECRET"),
		prefix: "ci-" + strings.ToLower(rand.Text()),
	}
	require.NoError(t, c.validate(os.Getenv("CI") != "" || os.Getenv("GITHUB_ACTIONS") != ""))
	return c
}

func (c liveTunnel) validate(ci bool) error {
	if !ci && c.origin == "" && c.token == "" && c.id == "" && c.key == "" {
		return nil // Preserve local quick tunnels for developers without CI credentials.
	}
	if c.origin == "" || c.token == "" || c.id == "" || c.key == "" {
		return errors.New("set CI_TUNNEL_URL, CF_TUNNEL_TOKEN, CF_ACCESS_CLIENT_ID and CF_ACCESS_CLIENT_SECRET")
	}
	host := strings.TrimPrefix(c.origin, "https://")
	if host == c.origin || !strings.Contains(host, ".") || net.ParseIP(host) != nil || len(host) > 253 {
		return errors.New("CI_TUNNEL_URL must be an HTTPS origin with a DNS hostname")
	}
	label := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	for part := range strings.SplitSeq(host, ".") {
		if !label.MatchString(part) {
			return errors.New("CI_TUNNEL_URL must contain only https:// and a DNS hostname")
		}
	}
	return nil
}

func (c liveTunnel) authenticate(r *http.Request) {
	if c.origin != "" && r.URL.Scheme == "https" && "https://"+r.URL.Host == c.origin {
		r.Header.Set(livetunnel.ClientID, c.id)
		r.Header.Set(livetunnel.ClientSecret, c.key)
	}
}

// Three providers use named proxy secrets. Register them once per run and
// remove each successful registration even if the next one fails.
func (c liveTunnel) bindProxySecrets(t *testing.T, ctx context.Context, provider, apiKey string) error {
	t.Helper()
	create := daytona.CreateLiveSecret
	switch provider {
	case "daytona":
	case "novita":
		create = novita.CreateLiveSecret
	case "superserve":
		create = superserve.CreateLiveSecret
	default:
		return nil
	}
	for _, secret := range livetunnel.Credentials(c.prefix, c.id, c.key) {
		cleanup, err := create(ctx, liveTunnelClient, apiKey, strings.TrimPrefix(c.origin, "https://"), secret)
		if err != nil {
			return fmt.Errorf("register %s proxy credential for %s: %w", secret.Header, provider, err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if err := cleanup(ctx); err != nil {
				t.Errorf("delete %s proxy secret %s: %v", provider, secret.Name, err)
			}
		})
	}
	return nil
}

func liveTunnelHandler(next http.Handler, run string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
			http.NotFound(w, r)
			return
		}
		for key := range r.Header {
			if strings.HasPrefix(strings.ToLower(key), "cf-access-") {
				r.Header.Del(key)
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(tunnelRunHeader, run)
		next.ServeHTTP(w, r)
	})
}

func (c liveTunnel) start(
	t *testing.T, ctx context.Context, binary string, handler http.Handler, publicURL *atomic.Value,
) string {
	t.Helper()
	run := rand.Text()
	front := httptest.NewUnstartedServer(liveTunnelHandler(handler, run))
	if c.origin != "" {
		// Bind before starting the connector so an occupied port can never
		// publish another service through the tunnel.
		require.NoError(t, front.Listener.Close())
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:8787")
		require.NoError(t, err)
		front.Listener = listener
	}
	front.Start()
	t.Cleanup(front.Close)

	origin := c.origin
	if origin == "" {
		origin = startQuickTunnel(t, ctx, binary, front.URL)
		publicURL.Store(origin)
	} else {
		dir := t.TempDir()
		tokenFile := filepath.Join(dir, "token")
		require.NoError(t, os.WriteFile(tokenFile, []byte(c.token), 0600))
		cmd := exec.CommandContext(ctx, binary, "tunnel", "--no-autoupdate", "run", "--token-file", tokenFile)
		cmd.Env = []string{"HOME=" + dir}
		startConnector(t, cmd)
	}
	probe := origin + "/omnarad-releases/linux-amd64.txt"
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(3*time.Minute), func() (bool, string) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, probe, nil)
		require.NoError(t, err)
		c.authenticate(r)
		resp, err := liveTunnelClient.Do(r)
		if err != nil {
			return false, err.Error()
		}
		_ = resp.Body.Close()
		return currentManifest(resp, run), fmt.Sprintf("waiting for this run's manifest, status %d", resp.StatusCode)
	})
	if c.origin != "" {
		require.NoError(t, checkAnonymousDownload(ctx, probe))
	}
	return origin
}

func checkAnonymousDownload(ctx context.Context, probe string) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, probe, nil)
	if err != nil {
		return err
	}
	resp, err := liveTunnelClient.Do(r)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		return fmt.Errorf("anonymous manifest request returned %d, expected 403", resp.StatusCode)
	}
	return nil
}

func currentManifest(resp *http.Response, run string) bool {
	return resp.StatusCode == http.StatusOK && resp.Header.Get(tunnelRunHeader) == run
}

func startConnector(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	require.NoError(t, cmd.Start(), "start cloudflared")
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

func startQuickTunnel(t *testing.T, ctx context.Context, binary, localURL string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, binary, "tunnel", "--no-autoupdate", "--url", localURL)
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	startConnector(t, cmd)
	urls := make(chan string, 1)
	logs := &safeLogBuffer{}
	go func() {
		pattern := regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			_, _ = fmt.Fprintln(logs, scanner.Text())
			if found := pattern.FindString(scanner.Text()); found != "" {
				select {
				case urls <- found:
				default:
				}
			}
		}
	}()
	select {
	case origin := <-urls:
		return origin
	case <-time.After(time.Minute):
		t.Fatalf("cloudflared did not report a tunnel URL: %s", logs.String())
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return ""
}

func TestLiveTunnelConfiguration(t *testing.T) {
	var c liveTunnel
	require.NoError(t, c.validate(false))
	require.Error(t, c.validate(true))
	c.origin = "https://machines.example"
	require.Error(t, c.validate(false))
	c.token, c.id, c.key = "connector", "id", "secret"
	require.NoError(t, c.validate(true))
	for _, origin := range []string{
		"http://machines.example", "https://127.0.0.1", "https://user@machines.example",
		"https://machines.example:443", "https://machines.example/path",
		"https://machines.example?query", "https://machines.example#fragment",
	} {
		c.origin = origin
		require.Error(t, c.validate(true), origin)
	}
}

func TestLiveTunnelChecksTheCurrentRun(t *testing.T) {
	c := liveTunnel{origin: "https://machines.example", id: "client", key: "secret"}
	request := httptest.NewRequest(http.MethodGet, c.origin+"/omnarad-releases/linux-amd64.txt", nil)
	request.Header.Set("Authorization", "Bearer machine")
	c.authenticate(request)
	require.Equal(t, c.key, request.Header.Get(livetunnel.ClientSecret))
	other := httptest.NewRequest(http.MethodGet, "https://other.example", nil)
	c.authenticate(other)
	require.Empty(t, other.Header)

	var forwarded http.Header
	handler := liveTunnelHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header
		w.WriteHeader(http.StatusOK)
	}), "this-run")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	require.Equal(t, http.Header{"Authorization": {"Bearer machine"}}, forwarded)
	resp := w.Result()
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	require.True(t, currentManifest(resp, "this-run"))
	require.False(t, currentManifest(resp, "another-run"))
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/daemon/%2e%2e/admin", nil))
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestLiveTunnelRequiresAnonymousDenial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/blocked":
			w.WriteHeader(http.StatusForbidden)
		case "/redirect":
			http.Redirect(w, r, "/blocked", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	require.NoError(t, checkAnonymousDownload(t.Context(), server.URL+"/blocked"))
	require.Error(t, checkAnonymousDownload(t.Context(), server.URL+"/redirect"))
	require.Error(t, checkAnonymousDownload(t.Context(), server.URL+"/public"))
}
