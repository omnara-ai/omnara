package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func gitCredentialResponse(w http.ResponseWriter, token, permission string, expires time.Time) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"token":%q,"expires_at":%q,"permissions":{"contents":%q,"pull_requests":"write"}}`,
		token, expires.Format(time.RFC3339), permission)
}

func TestInstallationGitCredentialsScopeCacheAndExpiry(t *testing.T) {
	for _, permission := range []string{"read", "write"} {
		t.Run(permission, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			var clock atomic.Int64
			clock.Store(now.Unix())
			var git, scoped atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/app/installations/456/access_tokens" ||
					!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer eyJ") {
					t.Error("expected installation token issuance authenticated with an App JWT")
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				expires := time.Unix(clock.Load(), 0).Add(time.Hour)
				var input struct {
					RepositoryIDs []int64           `json:"repository_ids"`
					Permissions   map[string]string `json:"permissions"`
				}
				if json.Unmarshal(body, &input) != nil {
					t.Error("invalid token request body")
					return
				}
				if input.RepositoryIDs == nil {
					gitCredentialResponse(w, fmt.Sprintf("git-%d", git.Add(1)), permission, expires)
					return
				}
				if len(input.RepositoryIDs) != 1 || input.RepositoryIDs[0] != 789 || len(input.Permissions) != 2 ||
					input.Permissions["metadata"] != "read" {
					t.Error("PR token restrictions changed")
				}
				scoped.Add(1)
				fmt.Fprintf(w, `{"token":%q,"expires_at":%q}`,
					"scoped-"+input.Permissions["pull_requests"], expires.Format(time.RFC3339))
			})
			client.now = func() time.Time { return time.Unix(clock.Load(), 0) }
			first, err := client.InstallationGitCredentials(t.Context(), true, nil)
			if err != nil || first.Token != "git-1" || !first.ExpiresAt.Equal(now.Add(time.Hour)) {
				t.Fatalf("initial credential issuance failed: %v", err)
			}
			for _, write := range []bool{false, true} {
				_, err := client.installationToken(t.Context(), 789, write)
				require.NoError(t, err)
			}
			clock.Store(now.Add(44*time.Minute + 59*time.Second).Unix())
			cached, err := client.InstallationGitCredentials(t.Context(), true, nil)
			if err != nil || cached != first || git.Load() != 1 {
				t.Fatalf("credential cache miss before refresh margin: %v", err)
			}
			clock.Store(now.Add(45 * time.Minute).Unix())
			refreshed, err := client.InstallationGitCredentials(t.Context(), true, nil)
			if err != nil || refreshed.Token != "git-2" || git.Load() != 2 {
				t.Fatalf("credential was not refreshed at the 15-minute margin: %v", err)
			}
			for _, write := range []bool{false, true} {
				token, err := client.installationToken(t.Context(), 789, write)
				want := "scoped-read"
				if write {
					want = "scoped-write"
				}
				if err != nil || token != want || scoped.Load() != 2 {
					t.Fatalf("PR cache mixed with installation credentials or refreshed early: %v", err)
				}
			}
		})
	}
}

func TestInstallationGitCredentialsRequestOnlyGrantedOptionalPermissions(t *testing.T) {
	grants := func(contents string) map[string]string {
		return map[string]string{
			"contents": contents, "pull_requests": "write", "metadata": "read",
			"checks": "write", "statuses": "read", "actions": "read", "issues": "write",
		}
	}
	full := func(contents string) map[string]string {
		return map[string]string{
			"contents": contents, "pull_requests": contents, "metadata": "read",
			"checks": "read", "statuses": "read", "actions": "read", "issues": contents,
		}
	}
	for _, tc := range []struct {
		name, reject   string
		write, wantErr bool
		granted        map[string]string
		requested      []map[string]string
	}{
		{name: "everything granted", write: true, granted: grants("write"), requested: []map[string]string{full("write")}},
		{name: "read never inherits optional writes", granted: grants("write"), requested: []map[string]string{full("read")}},
		{
			name: "write without issues permission", write: true,
			granted: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"},
			requested: []map[string]string{
				full("write"), {"contents": "write", "pull_requests": "write", "metadata": "read"},
			},
		},
		{
			name: "push with read-only pull requests and no CI", write: true,
			granted: map[string]string{"contents": "write", "pull_requests": "read", "metadata": "read", "issues": "read"},
			requested: []map[string]string{
				full("write"), {"contents": "write", "pull_requests": "read", "metadata": "read", "issues": "read"},
			},
		},
		{
			name: "read with only contents", granted: map[string]string{"contents": "read", "metadata": "read"},
			requested: []map[string]string{full("read"), {"contents": "read", "metadata": "read"}},
		},
		{
			name: "push never lowers contents", write: true, wantErr: true, granted: grants("read"),
			requested: []map[string]string{full("write"), full("write")},
		},
		{
			name: "unrelated rejection", reject: "Validation failed", write: true, wantErr: true, granted: grants("write"),
			requested: []map[string]string{full("write")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requested []map[string]string
			var lookups int
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/app/installations/456" {
					lookups++
					if err := json.NewEncoder(w).Encode(map[string]any{"id": 456, "permissions": tc.granted}); err != nil {
						t.Error(err)
					}
					return
				}
				var input struct {
					Permissions map[string]string `json:"permissions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					return
				}
				requested = append(requested, input.Permissions)
				message := tc.reject
				for name, level := range input.Permissions {
					if granted := tc.granted[name]; granted == "" || level == "write" && granted == "read" {
						message = "The permissions requested are not granted to this installation."
					}
				}
				if message != "" {
					w.WriteHeader(http.StatusUnprocessableEntity)
					fmt.Fprintf(w, `{"message":%q}`, message)
					return
				}
				gitCredentialResponse(w, "issued", input.Permissions["contents"], time.Now().Add(time.Hour))
			})
			credentials, err := client.InstallationGitCredentials(t.Context(), tc.write, []int64{789})
			if !reflect.DeepEqual(requested, tc.requested) || lookups != len(tc.requested)-1 {
				t.Fatalf("requested = %v after %d lookups, want %v", requested, lookups, tc.requested)
			}
			if tc.wantErr {
				require.Error(t, err, "credential request succeeded")
				return
			}
			require.NoError(t, err, "credentials = %+v", credentials)
			require.Equal(t, "issued", credentials.Token, "credentials = %+v", credentials)
		})
	}
}

func TestInstallationGitCredentialsReadOnlyUnlessWriteGranted(t *testing.T) {
	var readOnly, writable atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var input map[string]map[string]string
		var contents string
		if json.Unmarshal(body, &input) == nil && len(input) == 1 && len(input["permissions"]) == 7 &&
			input["permissions"]["metadata"] == "read" &&
			input["permissions"]["pull_requests"] == input["permissions"]["contents"] {
			contents = input["permissions"]["contents"]
		}
		switch contents {
		case "read":
			gitCredentialResponse(w, fmt.Sprintf("read-%d", readOnly.Add(1)), "read", time.Now().Add(time.Hour))
		case "write":
			gitCredentialResponse(w, fmt.Sprintf("write-%d", writable.Add(1)), "write", time.Now().Add(time.Hour))
		default:
			t.Errorf("Git credentials requested %s", body)
		}
	})
	for range 2 {
		read, err := client.InstallationGitCredentials(t.Context(), false, nil)
		require.NoError(t, err, "read-only credentials were not issued")
		require.Equal(t, "read-1", read.Token, "read-only credentials were not issued")
		write, err := client.InstallationGitCredentials(t.Context(), true, nil)
		require.NoError(t, err, "write credentials were not issued")
		require.Equal(t, "write-1", write.Token, "write credentials were not issued")
	}
	require.Equal(t, int32(1), readOnly.Load(), "read-only and write credentials must be cached separately")
	require.Equal(t, int32(1), writable.Load(), "read-only and write credentials must be cached separately")
}

func TestInstallationGitCredentialsRepositoriesAreScopedAndCachedSeparately(t *testing.T) {
	var minted atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var input struct {
			Permissions   map[string]string `json:"permissions"`
			RepositoryIDs []int64           `json:"repository_ids"`
		}
		if json.Unmarshal(body, &input) != nil {
			t.Error("invalid token request body")
			return
		}
		token := strconv.Itoa(int(minted.Add(1)))
		for _, id := range input.RepositoryIDs {
			token += "-" + strconv.FormatInt(id, 10)
		}
		gitCredentialResponse(w, token, input.Permissions["contents"], time.Now().Add(time.Hour))
	})
	for range 2 {
		all, err := client.InstallationGitCredentials(t.Context(), false, nil)
		require.NoError(t, err, "unscoped credentials")
		require.Equal(t, "1", all.Token, "unscoped credentials")
		scoped, err := client.InstallationGitCredentials(t.Context(), false, []int64{11, 12})
		require.NoError(t, err, "repository credentials")
		require.Equal(t, "2-11-12", scoped.Token, "repository credentials")
	}
	require.Equal(t, int32(2), minted.Load(), "minted")
}

func TestInstallationGitCredentialsCacheIsBounded(t *testing.T) {
	client, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		gitCredentialResponse(w, "git-token", "read", time.Now().Add(time.Hour))
	})
	for id := range gitCredentialCacheSize + 1 {
		_, err := client.InstallationGitCredentials(t.Context(), false, []int64{int64(id + 1)})
		require.NoError(t, err)
	}
	require.Equal(t, gitCredentialCacheSize, client.gitCredentials.entries.Len(), "cached")
}

func TestInstallationRepositoriesReturnsOnePageAndTheNext(t *testing.T) {
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/456/access_tokens" {
			gitCredentialResponse(w, "git-token", "read", time.Now().Add(time.Hour))
			return
		}
		if r.URL.Path != "/installation/repositories" || r.Header.Get("Authorization") != "Bearer git-token" ||
			r.URL.Query().Get("per_page") != "100" {
			t.Errorf("unexpected repository listing %s", r.URL)
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 1 {
			w.Header().Set("Link", fmt.Sprintf(
				`<http://%s/installation/repositories?per_page=100&page=2>; rel="next"`, r.Host))
		}
		fmt.Fprintf(w, `{"total_count":2,"repositories":[{"id":%d,"name":"repo-%d"}]}`, page, page)
	})
	for page, want := range map[int]struct {
		repository Repository
		next       int
	}{1: {Repository{ID: 1, Name: "repo-1"}, 2}, 2: {Repository{ID: 2, Name: "repo-2"}, 0}} {
		repositories, next, err := client.InstallationRepositories(t.Context(), false, nil, page)
		if err != nil || len(repositories) != 1 || repositories[0] != want.repository || next != want.next {
			t.Fatalf("page %d = %v, next %d, %v", page, repositories, next, err)
		}
	}
}

func TestInstallationRepositoriesRejectsInvalidPages(t *testing.T) {
	for _, page := range []string{
		`{}`, `{"repositories":[{"id":0,"name":"app"}]}`, `{"repositories":[{"id":1,"name":".."}]}`,
	} {
		t.Run(page, func(t *testing.T) {
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/app/installations/456/access_tokens" {
					gitCredentialResponse(w, "git-token", "read", time.Now().Add(time.Hour))
					return
				}
				fmt.Fprint(w, page)
			})
			var apiErr *APIError
			_, _, err := client.InstallationRepositories(t.Context(), false, nil, 1)
			require.ErrorAs(t, err, &apiErr, "invalid repository page accepted")
			require.Equal(t, InvalidResponse, apiErr.Code, "invalid repository page accepted")
		})
	}
}

func TestInstallationGitCredentialsAcceptsLargeRepositorySelections(t *testing.T) {
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"git-token","expires_at":%q,"permissions":{"contents":"read"},`+
			`"repositories":[{"id":1,"name":"app","description":%q}]}`,
			time.Now().Add(time.Hour).Format(time.RFC3339), strings.Repeat("x", ResponseMaxBytes))
	})
	credentials, err := client.InstallationGitCredentials(t.Context(), false, []int64{1})
	require.NoError(t, err, "large token response = %v", credentials)
	require.Equal(t, "git-token", credentials.Token, "large token response = %v", credentials)
}

func TestInstallationGitCredentialsAreSharedUntilRejected(t *testing.T) {
	var mints atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			gitCredentialResponse(w, fmt.Sprintf("git-%d", mints.Add(1)), "read", time.Now().Add(time.Hour))
		case r.Header.Get("Authorization") == "Bearer git-1":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			fmt.Fprint(w, `{"repositories":[]}`)
		}
	}))
	t.Cleanup(server.Close)
	config := sharedTokenConfig(t, server)
	var clients [2]*Client
	for i := range clients {
		client, err := NewClient(config)
		require.NoError(t, err)
		credentials, err := client.InstallationGitCredentials(t.Context(), false, []int64{7})
		require.NoError(t, err, "credentials = %v", credentials)
		require.Equal(t, "git-1", credentials.Token, "credentials = %v", credentials)
		clients[i] = client
	}
	require.Equal(t, int32(1), mints.Load(), "minted")
	_, _, err := clients[0].InstallationRepositories(t.Context(), false, []int64{7}, 1)
	require.Error(t, err, "revoked token listed repositories")
	_, _, err = clients[1].InstallationRepositories(t.Context(), false, []int64{7}, 1)
	require.NoError(t, err, "revoked token stayed cached")
	clients[0].invalidateToken(t.Context(), "git-1")
	credentials, err := clients[1].InstallationGitCredentials(t.Context(), false, []int64{7})
	require.NoError(t, err, "a late 401 removed the newer token: %v", credentials)
	require.Equal(t, "git-2", credentials.Token, "a late 401 removed the newer token: %v", credentials)
}

func TestInstallationGitCredentialsMintDoesNotBlockOtherScope(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var mints atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if mints.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		gitCredentialResponse(w, "git-token", "read", time.Now().Add(time.Hour))
	})
	done := make(chan error, 1)
	go func() { _, err := client.InstallationGitCredentials(t.Context(), false, []int64{7}); done <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := client.InstallationGitCredentials(ctx, false, []int64{8})
	require.NoError(t, err, "an unrelated repository scope waited for the first refresh")
	finish()
	require.NoError(t, <-done)
}

func TestInstallationGitCredentialsInvalidResponsesAndRecovery(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, token, expiry, permissions string
		contentsRequired                 bool
	}{
		{name: "empty token", expiry: now.Add(time.Hour).Format(time.RFC3339), permissions: `{"contents":"read"}`},
		{name: "blank token", token: " \t", expiry: now.Add(time.Hour).Format(time.RFC3339)},
		{name: "newline token", token: "secret\npassword=injected", expiry: now.Add(time.Hour).Format(time.RFC3339)},
		{name: "nul token", token: "secret\x00", expiry: now.Add(time.Hour).Format(time.RFC3339)},
		{name: "missing expiry", token: "secret"},
		{name: "invalid expiry", token: "secret", expiry: "secret-invalid-date"},
		{name: "expired", token: "secret", expiry: now.Add(-time.Minute).Format(time.RFC3339)},
		{name: "short lifetime", token: "secret", expiry: now.Add(15 * time.Minute).Format(time.RFC3339)},
		{name: "missing permission", token: "secret", expiry: now.Add(time.Hour).Format(time.RFC3339),
			contentsRequired: true},
		{name: "no contents", token: "secret", expiry: now.Add(time.Hour).Format(time.RFC3339),
			permissions: `{"contents":"none","pull_requests":"write"}`, contentsRequired: true},
		{name: "unknown contents", token: "secret", expiry: now.Add(time.Hour).Format(time.RFC3339),
			permissions: `{"contents":"secret-invalid-permission"}`, contentsRequired: true},
		{name: "invalid permission type", token: "secret", expiry: now.Add(time.Hour).Format(time.RFC3339),
			permissions: `{"contents":123}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, revoked atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
					revoked.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if calls.Add(1) > 1 {
					gitCredentialResponse(w, "recovered", "read", now.Add(time.Hour))
					return
				}
				permissions := tc.permissions
				if permissions == "" {
					permissions = `{}`
				}
				fmt.Fprintf(w, `{"token":%q,"expires_at":%q,"permissions":%s}`, tc.token, tc.expiry, permissions)
			})
			client.now = func() time.Time { return now }
			result, err := client.InstallationGitCredentials(t.Context(), true, nil)
			if err == nil || result != (InstallationCredentials{}) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid credential response was accepted or exposed: %v", err)
			}
			if tc.contentsRequired {
				require.ErrorIs(t, err, ErrContentsPermissionRequired, "expected actionable Contents approval error")
				require.Contains(t, err.Error(), "approve", "expected actionable Contents approval error")
			} else {
				requireAPIError(t, err, InvalidResponse)
				require.Equal(t, int32(0), revoked.Load(), "malformed token response must not be used for revocation")
			}
			result, err = client.InstallationGitCredentials(t.Context(), true, nil)
			if err != nil || result.Token != "recovered" || calls.Load() != 2 {
				t.Fatalf("invalid response was cached or prevented recovery: %v", err)
			}
		})
	}
}

func TestInstallationGitCredentialsRevokesMissingContents(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var minted, revoked atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/app/installations/456/access_tokens":
					if minted.Add(1) == 1 {
						gitCredentialResponse(w, "unused-installation-token", "none", time.Now().Add(time.Hour))
					} else {
						gitCredentialResponse(w, "usable-installation-token", "read", time.Now().Add(time.Hour))
					}
				case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
					revoked.Add(1)
					if r.Header.Get("Authorization") != "Bearer unused-installation-token" {
						t.Error("revocation must authenticate with the rejected installation token")
					}
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(status)
				default:
					t.Error("unexpected credential request")
					w.WriteHeader(http.StatusNotFound)
				}
			})
			result, err := client.InstallationGitCredentials(t.Context(), true, nil)
			if !errors.Is(err, ErrContentsPermissionRequired) || result != (InstallationCredentials{}) {
				t.Fatalf("cleanup changed the permission error: %v", err)
			}
			require.Equal(t, int32(1), minted.Load(), "rejected token must receive exactly one best-effort revocation attempt")
			require.Equal(t, int32(1), revoked.Load(), "rejected token must receive exactly one best-effort revocation attempt")
			for range 2 {
				result, err = client.InstallationGitCredentials(t.Context(), true, nil)
				if err != nil || result.Token != "usable-installation-token" {
					t.Fatalf("credential issuance did not recover after permission approval: %v", err)
				}
			}
			require.Equal(t, int32(2), minted.Load(), "usable credentials must be cached without being revoked")
			require.Equal(t, int32(1), revoked.Load(), "usable credentials must be cached without being revoked")
		})
	}
}

func TestInstallationGitCredentialsProviderErrorsDoNotLeak(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"message":%q,"token":"secret-provider-token"}`, r.Header.Get("Authorization"))
			})
			for range 2 {
				result, err := client.InstallationGitCredentials(t.Context(), true, nil)
				if err == nil || result != (InstallationCredentials{}) ||
					strings.Contains(err.Error(), "secret-provider-token") || strings.Contains(err.Error(), "eyJ") {
					t.Fatalf("provider error was accepted or exposed sensitive values: %v", err)
				}
			}
			require.Equal(t, int32(2), calls.Load(), "token issuance errors must not be cached or automatically retried")
		})
	}
}

func TestInstallationGitCredentialsConcurrentRefresh(t *testing.T) {
	var calls atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gitCredentialResponse(w, "shared-token", "write", time.Now().Add(time.Hour))
	})
	var group sync.WaitGroup
	for range 24 {
		group.Go(func() {
			result, err := client.InstallationGitCredentials(t.Context(), true, nil)
			if err != nil || result.Token != "shared-token" {
				t.Errorf("concurrent credential issuance failed: %v", err)
			}
		})
	}
	group.Wait()
	require.Equal(t, int32(1), calls.Load(), "concurrent callers minted")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := client.InstallationGitCredentials(ctx, true, nil)
	if !errors.Is(err, context.Canceled) || result != (InstallationCredentials{}) {
		t.Fatalf("canceled caller received cached credentials: %v", err)
	}
}

func TestInstallationGitCredentialsRefreshCancellation(t *testing.T) {
	for _, cancelRefresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_refresh=%t", cancelRefresh), func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				gitCredentialResponse(w, "available", "read", time.Now().Add(time.Hour))
			})
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			refreshCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			refreshed := make(chan error, 1)
			go func() {
				_, err := client.InstallationGitCredentials(refreshCtx, true, nil)
				refreshed <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("refresh did not start")
			}
			if cancelRefresh {
				cancel()
				require.ErrorIs(t, <-refreshed, context.Canceled, "refresh cancellation was lost")
			} else {
				waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancelWait()
				result, err := client.InstallationGitCredentials(waitCtx, true, nil)
				if !errors.Is(err, context.DeadlineExceeded) || result != (InstallationCredentials{}) {
					t.Fatalf("waiting caller was not canceled: %v", err)
				}
				close(release)
				require.NoError(t, <-refreshed, "waiter cancellation interrupted refresh")
			}
			result, err := client.InstallationGitCredentials(ctx, true, nil)
			wantCalls := int32(1)
			if cancelRefresh {
				wantCalls = 2
			}
			if err != nil || result.Token != "available" || calls.Load() != wantCalls {
				t.Fatalf("refresh did not recover after cancellation: %v", err)
			}
		})
	}
}
