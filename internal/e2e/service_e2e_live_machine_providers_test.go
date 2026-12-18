//go:build integration && servicee2e && live

package e2e

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	httpauth "github.com/omnara-ai/omnara/internal/httpapi/auth"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

const (
	liveMachineDaemonVersion = "999.0.0"
	liveDownloadHeader       = "X-Omnara-Ci-Download"
)

type liveMachineProvider struct {
	name         string
	provider     string
	env          []string
	prepareStack func(t *testing.T, keys []string) error
	pool         func(keys []string) (credential string, pool map[string]any)
	check        liveMachineCheck
}

type liveMachineCheck struct {
	command string
	output  string
}

const liveFirewallCheckCommand = `code() { curl -q -s -o /dev/null -m 5 -w '%{http_code}' "$@"; }; ` +
	`printf 'allowed_https=%s allowed_http=%s forbidden=%s bypass=%s command_no_proxy=%s/%s startup_env=%s ` +
	`startup_proxy=%s' "$(code https://example.com/)" "$(code http://example.com/)" "$(code https://example.org/)" ` +
	`"$(code --noproxy '*' https://example.com/)" "$no_proxy" "${NO_PROXY:+set}" ` +
	`"$(cat /tmp/omnara-live-startup-env)" "$(cat /tmp/omnara-live-startup-proxy)"`

const liveFirewallStartupScript = `code() { curl -q -s -o /dev/null -m 10 -w '%{http_code}' "$@"; }; ` +
	`printf %s "$LIVE_MACHINE_ENV" > /tmp/omnara-live-startup-env; ` +
	`if [ "$http_proxy" = "$HTTP_PROXY" ] && [ "$https_proxy" = "$HTTPS_PROXY" ]; then same=same; else same=different; fi; ` +
	`printf '%s startup_no_proxy=%s/%s startup_ca=%s startup_http=%s startup_https=%s' "$same" "$no_proxy" ` +
	`"${NO_PROXY:+set}" "$REQUESTS_CA_BUNDLE" "$(code http://example.com/)" "$(code https://example.com/)" ` +
	`> /tmp/omnara-live-startup-proxy`

type liveMachineStack struct {
	downloadToken string
	env           *serviceE2EEnvironment
	worker        serviceProcess
	maintenance   serviceProcess
}

func liveMachineProviders() []liveMachineProvider {
	return []liveMachineProvider{
		{name: "arker", env: []string{"ARKER_API_KEY"}, pool: func(keys []string) (string, map[string]any) {
			return keys[0], map[string]any{
				"default_machine_provider_options": map[string]any{"source": "ubuntu-base", "region": "aws-us-west-2"},
				"default_machine_cpu":              2,
				"default_machine_memory_mb":        4096,
				"max_machine_cpu":                  2,
				"max_machine_memory_mb":            4096,
				"max_total_cpu":                    2,
				"max_total_memory_mb":              4096,
			}
		}},
		{name: "blaxel", env: []string{"BL_API_KEY", "BL_WORKSPACE"}, pool: func(keys []string) (string, map[string]any) {
			return keys[0], map[string]any{
				"provider_config": map[string]any{"workspace": keys[1]},
				"default_machine_provider_options": map[string]any{
					"image": "blaxel/base-image:latest", "region": "us-pdx-1", "startup_script": "apk add --no-cache curl",
				},
				"default_machine_memory_mb": 4096,
				"max_machine_memory_mb":     4096,
				"max_total_memory_mb":       4096,
			}
		}},
		{name: "blaxel-firewalled", provider: "blaxel", env: []string{"BL_API_KEY", "BL_WORKSPACE"},
			pool: func(keys []string) (string, map[string]any) {
				return keys[0], map[string]any{
					"provider_config": map[string]any{"workspace": keys[1]},
					"default_machine_provider_options": map[string]any{
						"image": "blaxel/nextjs:latest", "region": "us-pdx-1", "internet_allowlist": []string{"example.com"},
						"startup_script": liveFirewallStartupScript,
					},
					"default_machine_env": map[string]any{
						"LIVE_MACHINE_ENV": "from-pool", "no_proxy": "user.invalid", "REQUESTS_CA_BUNDLE": "/user/ca.pem",
					},
					"default_machine_memory_mb": 4096,
					"max_machine_memory_mb":     4096,
					"max_total_memory_mb":       4096,
				}
			},
			check: liveMachineCheck{
				command: liveFirewallCheckCommand,
				output: "allowed_https=200 allowed_http=200 forbidden=000 bypass=000 command_no_proxy=user.invalid/set " +
					"startup_env=from-pool startup_proxy=same startup_no_proxy=user.invalid/set " +
					"startup_ca=/user/ca.pem startup_http=200 startup_https=200",
			},
		},
		{name: "daytona", env: []string{"DAYTONA_API_KEY"}, pool: func(keys []string) (string, map[string]any) {
			return keys[0], map[string]any{
				"default_machine_provider_options": map[string]any{"snapshot": "daytona-small", "target": "us"},
				"max_machine_cpu":                  4,
				"max_machine_memory_mb":            8192,
				"max_total_cpu":                    4,
				"max_total_memory_mb":              8192,
			}
		}},
		{
			name:         "docker",
			env:          []string{"OMNARA_DOCKER_TEST_HOST", "OMNARA_DOCKER_TEST_CREDENTIAL"},
			prepareStack: allowLiveDockerHost,
			pool: func(keys []string) (string, map[string]any) {
				return keys[1], map[string]any{
					"provider_config":                  map[string]any{"api_base_url": keys[0]},
					"default_machine_provider_options": map[string]any{"image": "buildpack-deps:24.04-curl"},
					"default_machine_cpu":              2,
					"default_machine_memory_mb":        2048,
					"max_machine_cpu":                  2,
					"max_machine_memory_mb":            2048,
					"max_total_cpu":                    2,
					"max_total_memory_mb":              2048,
				}
			},
		},
		{
			name: "kubernetes",
			env: []string{
				"OMNARA_KUBERNETES_TEST_API_URL",
				"OMNARA_KUBERNETES_TEST_CREDENTIAL",
				"OMNARA_KUBERNETES_TEST_NAMESPACE",
			},
			prepareStack: allowLiveKubernetesCluster,
			pool: func(keys []string) (string, map[string]any) {
				return keys[1], map[string]any{
					"provider_config":                  map[string]any{"api_base_url": keys[0], "namespace": keys[2]},
					"default_machine_provider_options": map[string]any{"image": "buildpack-deps:24.04-curl"},
					"default_machine_cpu":              1,
					"default_machine_memory_mb":        1024,
					"max_machine_cpu":                  1,
					"max_machine_memory_mb":            1024,
					"max_total_cpu":                    1,
					"max_total_memory_mb":              1024,
				}
			},
		},
		{name: "e2b", env: []string{"E2B_API_KEY"}, pool: func(keys []string) (string, map[string]any) {
			return keys[0], map[string]any{
				"default_machine_provider_options": map[string]any{"template": "base"},
				"max_machine_cpu":                  4,
				"max_machine_memory_mb":            8192,
				"max_total_cpu":                    4,
				"max_total_memory_mb":              8192,
			}
		}},
		{name: "modal", env: []string{"MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"}, pool: func(
			keys []string,
		) (string, map[string]any) {
			return string(mustJSON(map[string]string{"token_id": keys[0], "token_secret": keys[1]})), map[string]any{
				"provider_config":                  map[string]any{"app": "omnara-live-tests"},
				"default_machine_provider_options": map[string]any{"image": "buildpack-deps:24.04-curl"},
				"default_machine_cpu":              2,
				"default_machine_memory_mb":        2048,
				"max_machine_cpu":                  2,
				"max_machine_memory_mb":            2048,
				"max_total_cpu":                    2,
				"max_total_memory_mb":              2048,
			}
		}},
		{name: "novita", env: []string{"NOVITA_API_KEY"}, pool: func(keys []string) (string, map[string]any) {
			return keys[0], map[string]any{
				"default_machine_provider_options": map[string]any{"template": "base"},
				"max_machine_cpu":                  4,
				"max_machine_memory_mb":            8192,
				"max_total_cpu":                    4,
				"max_total_memory_mb":              8192,
			}
		}},
		{name: "superserve", env: []string{"SUPERSERVE_API_KEY"}, pool: func(keys []string) (string, map[string]any) {
			return keys[0], map[string]any{
				"default_machine_provider_options": map[string]any{"template": "superserve/base"},
				"max_machine_cpu":                  4,
				"max_machine_memory_mb":            8192,
				"max_total_cpu":                    4,
				"max_total_memory_mb":              8192,
			}
		}},
	}
}

//nolint:tparallel // providers share one stack whose setup sets process env, so only the subtests run in parallel
func TestServiceE2ELiveMachineProviders(t *testing.T) {
	providers := liveMachineProviders()
	if !slices.ContainsFunc(providers, func(provider liveMachineProvider) bool {
		_, ok := liveMachineProviderKeys(provider.env)
		return ok
	}) {
		t.Skip("no machine provider credentials are configured")
	}
	var tunnelURL, tunnelToken string
	if os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("GITHUB_REF") == "refs/heads/main" {
		tunnelURL = os.Getenv("CI_TUNNEL_URL")
		tunnelToken = os.Getenv("CF_TUNNEL_TOKEN")
		t.Setenv("CF_TUNNEL_TOKEN", "")
		validOrigin := regexp.MustCompile(`^https://[a-z0-9-]+(\.[a-z0-9-]+)+$`).MatchString(tunnelURL)
		require.True(t, validOrigin, "set CI_TUNNEL_URL to an HTTPS origin")
		require.True(t, strings.TrimSpace(tunnelToken) != "", "CF_TUNNEL_TOKEN is required on main")
	}
	prepareErrs := make(map[string]error)
	for _, provider := range providers {
		if keys, ok := liveMachineProviderKeys(provider.env); ok && provider.prepareStack != nil {
			prepareErrs[provider.name] = provider.prepareStack(t, keys)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	t.Cleanup(cancel)
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, "live-machines")
	downloadToken := rand.Text()
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Printf("::add-mask::%s\n", downloadToken)
	}
	startLiveMachineAPI(t, ctx, env, tunnelURL, tunnelToken, downloadToken)
	stack := liveMachineStack{
		downloadToken: downloadToken,
		env:           env,
		worker:        env.startWorker(t, ctx, "", serviceWorkerOptions{}),
		maintenance:   env.startMaintenance(t, ctx),
	}
	requireLiveMachineTunnelOnlyServesDaemonRoutes(t, ctx, env)
	for _, provider := range providers {
		t.Run(provider.name, func(t *testing.T) {
			t.Parallel()
			keys, ok := liveMachineProviderKeys(provider.env)
			if !ok {
				t.Skipf("needs %s", strings.Join(provider.env, " and "))
			}
			require.NoError(t, prepareErrs[provider.name], "prepare the stack for %s", provider.name)
			credential, pool := provider.pool(keys)
			runLiveMachineProviderJourney(t, ctx, stack, provider, credential, pool)
		})
	}
}

func allowLiveDockerHost(t *testing.T, keys []string) error {
	apiBaseURL, err := url.Parse(keys[0])
	if err != nil {
		return err
	}
	port := apiBaseURL.Port()
	if port == "" {
		port = "443"
	}
	addresses, err := net.DefaultResolver.LookupHost(t.Context(), apiBaseURL.Hostname())
	if err != nil {
		return err
	}
	cidrs := []string{os.Getenv("OMNARA_PRIVATE_ENDPOINT_CIDRS")}
	for _, address := range addresses {
		cidrs = append(cidrs, net.JoinHostPort(address, port))
	}
	t.Setenv("OMNARA_PRIVATE_ENDPOINT_CIDRS", strings.Join(cidrs, ","))
	t.Setenv("OMNARA_DOCKER_POOLS_ENABLED", "1")
	return nil
}

func allowLiveKubernetesCluster(t *testing.T, keys []string) error {
	apiBaseURL, err := url.Parse(keys[0])
	if err != nil {
		return err
	}
	port := apiBaseURL.Port()
	if port == "" {
		port = "443"
	}
	addresses, err := net.DefaultResolver.LookupHost(t.Context(), apiBaseURL.Hostname())
	if err != nil {
		return err
	}
	cidrs := []string{os.Getenv("OMNARA_PRIVATE_ENDPOINT_CIDRS")}
	for _, address := range addresses {
		cidrs = append(cidrs, net.JoinHostPort(address, port))
	}
	t.Setenv("OMNARA_PRIVATE_ENDPOINT_CIDRS", strings.Join(cidrs, ","))
	t.Setenv("OMNARA_KUBERNETES_POOLS_ENABLED", "1")
	return nil
}

func liveMachineProviderKeys(names []string) ([]string, bool) {
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = strings.TrimSpace(os.Getenv(name))
		if values[i] == "" {
			return nil, false
		}
	}
	return values, true
}

func runLiveMachineProviderJourney(
	t *testing.T, ctx context.Context, stack liveMachineStack, provider liveMachineProvider, credential string,
	pool map[string]any,
) {
	env, worker, maintenance := stack.env, stack.worker, stack.maintenance
	seed := "live-machine-" + provider.name
	project := env.bootstrapProjectViaAPI(t, ctx, seed, "openai-prod", "service-e2e-local")

	nonce := "omnara-live-" + provider.name + "-" + env.seed
	uploadPath := "/tmp/" + nonce + "-upload.txt"
	downloadPath := "/tmp/" + nonce + "-download.txt"
	finalText := "LIVE_MACHINE_DONE_" + nonce
	var requests atomic.Int64
	modelFailures := make(chan string, 1)
	fail := func(w http.ResponseWriter, status int, format string, args ...any) {
		message := fmt.Sprintf(format, args...)
		select {
		case modelFailures <- message:
		default:
		}
		http.Error(w, message, status)
	}
	artifactPathPattern := regexp.MustCompile(`/artifacts/art_[A-Za-z0-9]+`)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			fail(w, http.StatusBadRequest, "decode model request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch requests.Add(1) {
		case 1:
			if !fakeModelRequestContainsTools(w, body, fail, "run_command", "storage_upload", "storage_download") {
				return
			}
			writeOpenAIFunctionCall(w, fail, "resp_write", "write", "run_command", map[string]any{
				"command": fmt.Sprintf("printf %%s '%s' > '%s'", nonce, uploadPath),
			})
		case 2:
			if !fakeModelProcessToolResult(w, body, fail, "write", "exited") {
				return
			}
			writeOpenAIFunctionCall(w, fail, "resp_upload", "upload", "storage_upload", map[string]any{
				"path": "/artifacts", "source": uploadPath,
			})
		case 3:
			output := toolResultOutputForCall(body, "upload")
			artifactPath := artifactPathPattern.FindString(output)
			if artifactPath == "" {
				fail(w, http.StatusBadRequest, "upload did not return an artifact path: %s", output)
				return
			}
			writeOpenAIFunctionCall(w, fail, "resp_download", "download", "storage_download", map[string]any{
				"path": artifactPath, "destination": downloadPath,
			})
		case 4:
			if !fakeModelToolOutputContains(w, body, fail, "download", downloadPath) {
				return
			}
			writeOpenAIFunctionCall(w, fail, "resp_read", "read", "run_command", map[string]any{
				"command": fmt.Sprintf("cat '%s'", downloadPath),
			})
		case 5:
			result, ok := fakeModelProcessResult(w, body, fail, "read")
			if !ok {
				return
			}
			if result.State != "exited" || result.Output != nonce {
				fail(w, http.StatusBadRequest, "downloaded file read back as state=%q output=%q", result.State, result.Output)
				return
			}
			if provider.check.command == "" {
				writeOpenAIMessage(w, fail, "resp_done", finalText)
				return
			}
			writeOpenAIFunctionCall(w, fail, "resp_check", "check", "run_command", map[string]any{
				"command": provider.check.command, "wait_ms": 30000,
			})
		case 6:
			result, ok := fakeModelProcessResult(w, body, fail, "check")
			if !ok {
				return
			}
			if provider.check.command == "" || strings.TrimSpace(result.Output) != provider.check.output {
				fail(w, http.StatusBadRequest, "check printed state=%q output=%q, want %q",
					result.State, result.Output, provider.check.output)
				return
			}
			writeOpenAIMessage(w, fail, "resp_done", finalText)
		default:
			fail(w, http.StatusBadRequest, "unexpected model request: %s", mustJSONString(body))
		}
	}))
	defer model.Close()
	env.updateServiceE2EProviderBaseURL(t, ctx, project.projectID, "openai-prod", model.URL)

	createSecret := func(name, value string, owner map[string]string) string {
		secret := env.requestJSON(t, ctx, http.MethodPost, "/api/v1/orgs/"+project.orgID+"/secrets", map[string]any{
			"owner":    owner,
			"name":     seed + "-" + name,
			"material": map[string]any{"kind": "generic", "value": value},
		}, "", project.adminToken, http.StatusCreated)
		return testutil.RequireType[string](t, secret["id"])
	}
	poolName := seed + "-pool"
	pool["name"] = poolName
	pool["provider"] = cmp.Or(provider.provider, provider.name)
	pool["provider_auth_secret_id"] = createSecret("credential", credential, map[string]string{"kind": "org"})
	pool["max_total_machines"] = 1
	created := env.requestJSON(t, ctx, http.MethodPost, "/api/v1/orgs/"+project.orgID+"/machine-pools",
		pool, "", project.adminToken, http.StatusCreated)
	poolID := testutil.RequireType[string](t, created["id"])
	poolUUID := mustDecodeServiceE2EPublicID(t, publicid.KindMachinePool, poolID)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		request, err := env.newAPIRequest(ctx, http.MethodDelete,
			"/api/v1/orgs/"+project.orgID+"/machine-pools/"+poolID, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer "+project.adminToken)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err, "delete live machine pool")
		_ = response.Body.Close()
		require.Equal(t, http.StatusNoContent, response.StatusCode, "delete live machine pool status")
		waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(5*time.Minute), func() (bool, string) {
			var remaining int
			var detail string
			err := env.db.QueryRow(ctx, `
SELECT count(*) FILTER (WHERE lifecycle_state <> 'deleted'),
       coalesce(string_agg(lifecycle_state || ' ' || coalesce(provider_resource_id, '') || ' ' ||
         coalesce(lifecycle_reason_message, ''), '; '), '')
FROM machines WHERE machine_pool_id = $1`, poolUUID).Scan(&remaining, &detail)
			if err != nil {
				return false, err.Error()
			}
			return remaining == 0, "pool machines are not deleted yet: " + detail + "; maintenance=" +
				maintenance.logExcerpt()
		})
	})
	downloadSecretID := createSecret("download", stack.downloadToken, map[string]string{
		"kind": "project", "project_id": project.projectID,
	})
	env.requestJSON(t, ctx, http.MethodPost, project.projectPath+"/machine-pool-grants", map[string]any{
		"machine_pool_id":                    poolID,
		"default_machine_secret_env_overlay": map[string]string{"CI_DOWNLOAD_TOKEN": downloadSecretID},
	}, "", project.adminToken, http.StatusCreated)
	config := env.requestJSON(t, ctx, http.MethodPost, project.projectPath+"/agent-configs", map[string]any{
		"source_format": "yaml",
		"source": `instruction: Move the file with the tools you are given.
model:
  provider_config: openai-prod
  name: service-e2e-local
machine_sources:
  - machine_pool_name: ` + poolName + `
tools:
  run_command:
    permission:
      mode: always_allow
  storage_upload:
    permission:
      mode: always_allow
  storage_download:
    permission:
      mode: always_allow
`,
	}, "", project.adminToken, http.StatusCreated)
	profile := env.requestJSON(t, ctx, http.MethodPost,
		project.projectPath+"/agent-profiles/"+project.agentID+"/config",
		map[string]any{
			"config":                     testutil.RequireType[string](t, config["id"]),
			"expected_current_config_id": project.configID,
		}, "", project.adminToken, http.StatusOK)
	project.configID = testutil.RequireType[string](t,
		testutil.RequireType[map[string]any](t, profile["current_config"])["id"])
	agentID := project.createAgent(t, ctx)

	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(5*time.Minute), func() (bool, string) {
		var state, reason string
		var online bool
		err := env.db.QueryRow(ctx, `
SELECT machine.lifecycle_state,
       coalesce(machine.lifecycle_reason_code, '') || ' ' || coalesce(machine.lifecycle_reason_message, '') ||
         ' ' || coalesce(machine.failure_report::text, ''),
       EXISTS (
         SELECT 1 FROM online_daemon_runtimes runtime
         WHERE runtime.org_id = machine.org_id AND runtime.machine_id = machine.id
       )
FROM machines machine WHERE machine.machine_pool_id = $1`, poolUUID).Scan(&state, &reason, &online)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "the pool has no machine yet"
		}
		if err != nil {
			return false, err.Error()
		}
		detail := fmt.Sprintf("machine state=%s online=%t reason=%s; worker=%s; maintenance=%s",
			state, online, reason, worker.logExcerpt(), maintenance.logExcerpt())
		if state == "provision_failed" || state == "deleted" {
			t.Fatal(detail)
		}
		return state == "active" && online, detail
	})

	project.createInput(t, ctx, agentID, "Write a file, upload it, download it, and read it back.")
	waitForServiceE2ETextOutput(t, ctx, env, mustDecodeServiceE2EPublicID(t, publicid.KindProject, project.projectID),
		mustDecodeServiceE2EPublicID(t, publicid.KindAgent, agentID), finalText, modelFailures, worker)
	wantRequests := int64(5)
	if provider.check.command != "" {
		wantRequests = 6
	}
	require.Equal(t, wantRequests, requests.Load(), "model requests")
}

var liveMachineTunnelClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func requireLiveMachineTunnelOnlyServesDaemonRoutes(t *testing.T, ctx context.Context, env *serviceE2EEnvironment) {
	t.Helper()
	project := env.bootstrapProjectViaAPI(t, ctx, "live-machines-tunnel", "openai-prod", "service-e2e-local")
	secrets := "/orgs/" + project.orgID + "/secrets"
	admin := map[string]string{"Authorization": "Bearer " + project.adminToken}
	for _, check := range []struct {
		method, path string
		headers      map[string]string
		want         int
	}{
		{http.MethodGet, "/omnarad-releases/install/omnarad.sh", nil, http.StatusForbidden},
		{http.MethodGet, "/omnarad-releases/linux-amd64.txt", nil, http.StatusForbidden},
		{http.MethodHead, "/omnarad-releases/omnarad-linux-amd64", nil, http.StatusForbidden},
		{http.MethodHead, "/omnarad-releases/omnarad-linux-arm64", map[string]string{
			liveDownloadHeader: "invalid",
		}, http.StatusForbidden},
		{http.MethodGet, "/api/v1" + secrets, admin, http.StatusNotFound},
		{http.MethodGet, "/api/v1" + secrets, map[string]string{
			"Cookie": httpauth.BrowserSessionHostCookieName + "=" + project.adminSession,
		}, http.StatusNotFound},
		{http.MethodGet, "/api/v1/daemon/%2e%2e" + secrets, admin, http.StatusNotFound},
		{http.MethodPost, "/api/v1/daemon/bootstrap", nil, http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/daemon/bootstrap", map[string]string{
			"Authorization": "Bearer invalid-machine-token",
		}, http.StatusUnauthorized},
	} {
		request, err := http.NewRequestWithContext(ctx, check.method, env.publicURL+check.path, nil)
		require.NoError(t, err)
		for name, value := range check.headers {
			request.Header.Set(name, value)
		}
		response, err := liveMachineTunnelClient.Do(request)
		if err != nil {
			t.Fatalf("%s %s failed through the tunnel", check.method, check.path)
		}
		_ = response.Body.Close()
		require.Equal(t, check.want, response.StatusCode, "%s %s through the tunnel", check.method, check.path)
	}
}

func startLiveMachineAPI(
	t *testing.T, ctx context.Context, env *serviceE2EEnvironment, tunnelURL, tunnelToken, downloadToken string,
) {
	t.Helper()
	cloudflared, err := exec.LookPath("cloudflared")
	require.NoError(t, err, "cloudflared is required so sandboxes can reach the local API")
	releases := http.NewServeMux()
	checksums := make(map[string]string)
	for _, arch := range []string{"amd64", "arm64"} {
		binary := filepath.Join(env.root, "omnarad-linux-"+arch)
		build := exec.CommandContext(ctx, goBin(env.repoRoot), "build", "-ldflags",
			"-X github.com/omnara-ai/omnara/internal/omnarad.version="+liveMachineDaemonVersion, "-o", binary, "./cmd/daemon")
		build.Dir = env.repoRoot
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
		output, err := build.CombinedOutput()
		require.NoError(t, err, "build linux/%s %s", arch, output)
		daemon, err := os.ReadFile(binary)
		require.NoError(t, err)
		checksums[arch] = fmt.Sprintf("%x", sha256.Sum256(daemon))
		releases.HandleFunc("GET /omnarad-releases/omnarad-linux-"+arch, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, binary)
		})
	}
	apiURL, err := url.Parse(env.apiURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(apiURL)
	releases.Handle("GET /omnarad-releases/install/omnarad.sh", http.StripPrefix("/omnarad-releases", proxy))
	mux := http.NewServeMux()
	mux.Handle("/api/v1/daemon/", proxy)
	mux.HandleFunc("/omnarad-releases/", func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get(liveDownloadHeader)
		if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(downloadToken)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		r.Header.Del(liveDownloadHeader)
		releases.ServeHTTP(w, r)
	})
	runID := rand.Text()
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawPath != "" || path.Clean(r.URL.Path) != r.URL.Path {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Omnara-Test-Run", runID)
		mux.ServeHTTP(w, r)
	}))
	if tunnelURL != "" {
		require.NoError(t, front.Listener.Close())
		front.Listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:8787")
		require.NoError(t, err)
	}
	front.Start()
	t.Cleanup(front.Close)

	tunnel := startLiveMachineTunnel(t, ctx, cloudflared, front.URL, tunnelURL, tunnelToken)
	for arch, digest := range checksums {
		manifest := fmt.Sprintf("version=%s\nurl=%s/omnarad-releases/omnarad-linux-%s\nsha256=%s\n",
			liveMachineDaemonVersion, tunnel.url, arch, digest)
		releases.HandleFunc("GET /omnarad-releases/linux-"+arch+".txt", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, manifest)
		})
	}
	tunnel.waitForManifest(t, ctx, runID, downloadToken)
	env.publicURL = tunnel.url
	env.publicURLHost = strings.TrimPrefix(tunnel.url, "https://")
	env.apiListenAddr = strings.TrimPrefix(env.apiURL, "http://")
	env.apiMetricsListenAddr = strings.TrimPrefix(env.apiMetricsURL, "http://")
	env.maintenanceListenAddr = strings.TrimPrefix(env.maintenanceURL, "http://")
	secretEncryptionKey := make([]byte, 32)
	_, _ = rand.Read(secretEncryptionKey)
	env.secretEncryptionKey = base64.StdEncoding.EncodeToString(secretEncryptionKey)
	t.Setenv("OMNARA_PUBLIC_URL", tunnel.url)
	t.Setenv("OMNARA_PUBLIC_API_URL", tunnel.url+"/api/v1")
	t.Setenv("OMNARA_DAEMON_RELEASE_URL", tunnel.url+"/omnarad-releases")
	env.startAPI(t, ctx)
	mux.Handle("GET /install/omnarad.sh", liveMachineBootstrap(tunnel.url, checksums))
}

func liveMachineBootstrap(tunnelURL string, checksums map[string]string) http.Handler {
	script := fmt.Sprintf(`#!/bin/sh
set -eu
umask 077
base='%s/omnarad-releases'
case "$(uname -m)" in
  x86_64|amd64) arch=amd64; digest=%s ;;
  arm64|aarch64) arch=arm64; digest=%s ;;
  *) echo "unsupported machine architecture" >&2; exit 1 ;;
esac
dir=$(mktemp -d)
trap 'rm -rf "$dir"' 0
trap 'exit 1' HUP INT TERM
printf '%s: %%s\n' "${CI_DOWNLOAD_TOKEN:?}" |
  curl -qfsSL --fail-early --proto '=https' --max-redirs 0 --header @- \
    --connect-timeout 10 --max-time 60 --max-filesize 268435456 \
    -o "$dir/install.sh" "$base/install/omnarad.sh" \
    -o "$dir/omnarad" "$base/omnarad-linux-$arch"
unset CI_DOWNLOAD_TOKEN
verify() {
  printf '%%s  %%s\n' "$digest" "$1" | sha256sum -c -
}
verify "$dir/omnarad"
OMNARA_NO_UPDATE=1 OMNARA_DAEMON_SEED_PATH="$dir/omnarad" /bin/sh "$dir/install.sh" "$@"
verify "${OMNARA_HOME:-$HOME/.omnarad}/bin/omnarad"
`, tunnelURL, checksums["amd64"], checksums["arm64"], liveDownloadHeader)
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.WriteString(w, script)
	})
}

type liveMachineTunnel struct {
	process serviceProcess
	url     string
	mode    string
	hint    string
}

func startLiveMachineTunnel(
	t *testing.T, ctx context.Context, cloudflared, localURL, namedURL, token string,
) liveMachineTunnel {
	t.Helper()
	var cmd *exec.Cmd
	var stderr safeLogBuffer
	tunnel := liveMachineTunnel{url: namedURL}
	if namedURL == "" {
		tunnel.mode = "temporary"
		tunnel.hint = "Check connectivity to TryCloudflare."
		cmd = exec.CommandContext(ctx, cloudflared, "tunnel", "--no-autoupdate", "--protocol", "auto", "--url", localURL)
		cmd.Env = []string{}
		cmd.Stderr = &stderr
	} else {
		tunnel.mode = "named"
		tunnel.hint = "Check CF_TUNNEL_TOKEN and the tunnel configuration."
		cmd = exec.CommandContext(ctx, cloudflared, "tunnel", "--no-autoupdate", "run")
		cmd.Env = []string{"TUNNEL_TOKEN=" + token}
	}
	prepareServiceProcess(t, cmd)
	require.NoError(t, cmd.Start(), "start %s tunnel. %s", tunnel.mode, tunnel.hint)
	tunnel.process = newServiceProcess(cmd, nil)
	t.Cleanup(tunnel.process.stop)
	if namedURL == "" {
		pattern := regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
		waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(time.Minute), func() (bool, string) {
			tunnel.requireRunning(t, "waiting for a public URL")
			tunnel.url = pattern.FindString(stderr.String())
			return tunnel.url != "", "waiting for a temporary tunnel URL. " + tunnel.hint
		})
	}
	return tunnel
}

func (tunnel liveMachineTunnel) requireRunning(t *testing.T, stage string) {
	t.Helper()
	select {
	case <-tunnel.process.exited():
		t.Fatalf("%s tunnel exited while %s (%s). %s", tunnel.mode, stage, tunnel.process.cmd.ProcessState, tunnel.hint)
	default:
	}
}

func (tunnel liveMachineTunnel) waitForManifest(t *testing.T, ctx context.Context, runID, downloadToken string) {
	t.Helper()
	manifestURL := tunnel.url + "/omnarad-releases/linux-amd64.txt"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	require.NoError(t, err)
	request.Header.Set(liveDownloadHeader, downloadToken)
	waitForServiceE2EConditionUntil(t, ctx, time.Now().Add(3*time.Minute), func() (bool, string) {
		tunnel.requireRunning(t, "checking the release manifest")
		response, err := liveMachineTunnelClient.Do(request)
		if err != nil {
			return false, fmt.Sprintf("could not fetch the manifest through the %s tunnel. %s", tunnel.mode, tunnel.hint)
		}
		_ = response.Body.Close()
		responseRun := response.Header.Get("X-Omnara-Test-Run")
		if responseRun == "" && (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusFound) {
			t.Fatalf("%s tunnel blocked the manifest request (HTTP %d). Check the route and access policy.",
				tunnel.mode, response.StatusCode)
		}
		if response.StatusCode != http.StatusOK {
			return false, fmt.Sprintf("checking the %s tunnel manifest (HTTP %d). %s",
				tunnel.mode, response.StatusCode, tunnel.hint)
		}
		return responseRun == runID, "the manifest did not match this run. Check tunnel routing and caching."
	})
}
