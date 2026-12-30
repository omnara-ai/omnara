package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/omnara-ai/omnara/internal/config"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprice"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/webaccess"
	"github.com/stretchr/testify/require"
)

func TestWorkerDatabaseMaxConns(t *testing.T) {
	for _, test := range []struct {
		capacity int
		want     int32
	}{
		{capacity: 1, want: 10},
		{capacity: 80, want: 10},
		{capacity: 81, want: 11},
		{capacity: 128, want: 16},
		{capacity: 129, want: 17},
		{capacity: math.MaxInt32, want: 268435456},
	} {
		t.Run(strconv.Itoa(test.capacity), func(t *testing.T) {
			require.Equal(t, test.want, workerDatabaseMaxConns(test.capacity), "max conns")
		})
	}
	if strconv.IntSize == 64 && workerDatabaseMaxConns(math.MaxInt) != math.MaxInt32 {
		t.Fatal("max conns should be capped at the pool's int32 limit")
	}
}

func TestCancelOnSignalsDrainsOnFirstSignalAndAbortsOnSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		signals := make(chan os.Signal)
		calls := make(chan string, 2)
		go cancelOnSignals(signals, func() { calls <- "drain" }, func() { calls <- "abort" })

		signals <- syscall.SIGTERM
		synctest.Wait()
		got := received(calls)
		require.True(t, slices.Equal(got, []string{"drain"}), "after the first signal: %v, want [drain]", got)
		signals <- syscall.SIGTERM
		synctest.Wait()
		got = received(calls)
		require.True(t, slices.Equal(got, []string{"abort"}), "after the second signal: %v, want [abort]", got)
	})
}

func received(calls chan string) []string {
	var got []string
	for len(calls) > 0 {
		got = append(got, <-calls)
	}
	return got
}

func TestCancelAfterDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, endParent := context.WithCancel(t.Context())
		ctx, cancel := cancelAfterDone(parent, 20*time.Second)
		defer cancel()
		time.Sleep(time.Hour) //nolint:omnaralint // Advance synctest's virtual clock.
		endParent()
		parentEndedAt := time.Now()
		<-ctx.Done()
		if elapsed := time.Since(parentEndedAt); elapsed != 20*time.Second {
			t.Fatalf("context ended %s after its parent, want 20s", elapsed)
		}

		ctx, cancel = cancelAfterDone(t.Context(), time.Hour)
		cancel()
		require.ErrorIs(t, ctx.Err(), context.Canceled, "context error after cancel")
	})
}

func TestOutboundClientsKeepGrantsSeparate(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer endpoint.Close()
	fetched := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("fetched"))
	}))
	defer fetched.Close()
	listed := func(server *httptest.Server) *ssrf.Allowlist {
		t.Helper()
		allowlist, err := ssrf.ParseAllowlist([]string{server.Listener.Addr().String()})
		require.NoError(t, err)
		return allowlist
	}
	mcpAuth, web := newOutboundClients(config.Config{
		EndpointAllowlist: listed(endpoint), WebFetchAllowlist: listed(fetched),
	}, nil)
	get := func(client *http.Client, target string) error {
		response, err := client.Get(target)
		if err == nil {
			_ = response.Body.Close()
		}
		return err
	}
	fetch := func(target string) error {
		_, err := web.Fetcher.Fetch(context.Background(), webaccess.FetchRequest{URL: target})
		return err
	}
	require.NoError(t, get(mcpAuth.EndpointHTTPClient, endpoint.URL), "MCP endpoint client to its listed address")
	require.ErrorIs(t, get(mcpAuth.EndpointHTTPClient, fetched.URL), ssrf.ErrBlockedAddress,
		"MCP endpoint client to a web fetch address error")
	require.NoError(t, fetch(fetched.URL), "web fetcher to its listed address")
	err := fetch(endpoint.URL)
	if providerErr, ok := webaccess.AsProviderError(err); !ok || providerErr.Code != webaccess.ErrorCodeFetchBlocked {
		t.Fatalf("web fetcher to an endpoint address error = %v, want %s", err, webaccess.ErrorCodeFetchBlocked)
	}
	require.ErrorIs(t, get(mcpAuth.HTTPClient, endpoint.URL), ssrf.ErrBlockedAddress,
		"OAuth client plain HTTP outside development mode error")
}

func TestLoadStoredModelPrices(t *testing.T) {
	prices, err := modelprice.New()
	require.NoError(t, err)
	bundled := prices.Version()
	log := slog.New(slog.DiscardHandler)
	load := func(data []byte, readErr error) error {
		return loadStoredModelPrices(t.Context(), log, prices, func(_ context.Context, version string) ([]byte, error) {
			require.Equal(t, bundled, version, "read asked for changes since")
			return data, readErr
		})
	}
	unavailable := errors.New("database unavailable")
	require.ErrorIs(t, load(nil, unavailable), unavailable, "read error")
	for _, data := range [][]byte{nil, []byte(`{"not":`)} {
		require.NoError(t, load(data, nil), "load(%q)", data)
		require.Equal(t, bundled, prices.Version(), "version")
	}

	require.NoError(t, load(storedPriceData(t), nil))
	require.NotEqual(t, bundled, prices.Version(), "a valid stored copy must replace the bundled prices")
	cost := prices.Estimate(t.Context(), modelprice.Input{
		BaseURL: "https://api.openai.com/v1", ServedModel: "gpt-4o", CreatedAt: time.Now(),
		Usage: modeltest.UncachedUsage(1_000_000, 1_000_000),
	})
	require.Equal(t, modelenvelope.ProviderReportedCostUSD("2"), cost, "estimate")
}

func storedPriceData(t *testing.T) []byte {
	t.Helper()
	models := make([]map[string]any, 0, 50)
	for index := range 50 {
		id := "gpt-4o"
		if index > 0 {
			id = fmt.Sprintf("model-%d", index)
		}
		models = append(models, map[string]any{
			"id": id, "match": map[string]string{"equals": id},
			"prices": map[string]any{"input_mtok": 1, "output_mtok": 1},
		})
	}
	data, err := json.Marshal([]map[string]any{{
		"id": "openai", "name": "OpenAI", "api_pattern": `https://api\.openai\.com`, "models": models,
	}})
	require.NoError(t, err)
	return data
}
