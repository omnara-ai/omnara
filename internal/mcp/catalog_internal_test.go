package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

type probeClient struct {
	Client
	responses []func(protocolVersion string) (DiscoverResult, error)
	versions  []string
}

func (c *probeClient) Discover(_ context.Context, _ Conn, protocolVersion string) (DiscoverResult, error) {
	c.versions = append(c.versions, protocolVersion)
	next := c.responses[0]
	c.responses = c.responses[1:]
	return next(protocolVersion)
}

func discoverOK(protocolVersion string) (DiscoverResult, error) {
	return DiscoverResult{ProtocolVersion: protocolVersion, SupportedVersions: []string{protocolVersion}}, nil
}

func unsupportedVersion(supported ...string) func(string) (DiscoverResult, error) {
	data, err := json.Marshal(struct {
		Supported []string `json:"supported"`
	}{Supported: supported})
	if err != nil {
		panic(err)
	}
	return func(string) (DiscoverResult, error) {
		return DiscoverResult{}, &RPCError{
			Code:       CodeUnsupportedProtocolVersion,
			Message:    "unsupported",
			Data:       data,
			HTTPStatus: http.StatusBadRequest,
		}
	}
}

func TestProbeServerClassifiesResponses(t *testing.T) {
	transportErr := errors.New("dial tcp: connection refused")
	tests := []struct {
		name          string
		responses     []func(string) (DiscoverResult, error)
		wantStateless bool
		wantErr       error
		wantErrText   string
	}{
		{
			name:          "stateless server",
			responses:     []func(string) (DiscoverResult, error){discoverOK},
			wantStateless: true,
		},
		{
			name: "legacy plain 400",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, &HTTPError{Status: http.StatusBadRequest, Body: []byte("Bad Request")}
			}},
		},
		{
			name: "legacy method not found",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, &RPCError{Code: -32601, Message: "method not found"}
			}},
		},
		{
			name:      "dual server rejecting version but supporting legacy",
			responses: []func(string) (DiscoverResult, error){unsupportedVersion("2027-01-01", LegacyProtocolVersion)},
		},
		{
			name:        "server with no mutual version",
			responses:   []func(string) (DiscoverResult, error){unsupportedVersion("2027-01-01")},
			wantErr:     errNoMutualProtocolVersion,
			wantErrText: "2027-01-01",
		},
		{
			name: "header mismatch is a client bug not a legacy server",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, &RPCError{Code: CodeHeaderMismatch, Message: "mismatch", HTTPStatus: http.StatusBadRequest}
			}},
			wantErrText: "mismatch",
		},
		{
			name: "internal discovery error propagates over HTTP 200",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, &RPCError{Code: -32603, Message: "discovery unavailable"}
			}},
			wantErrText: "discovery unavailable",
		},
		{
			name: "internal discovery error propagates over HTTP 400",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, &RPCError{Code: -32603, Message: "discovery unavailable", HTTPStatus: 400}
			}},
			wantErrText: "discovery unavailable",
		},
		{
			name: "unauthorized propagates",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, &HTTPError{Status: http.StatusUnauthorized}
			}},
			wantErrText: "401",
		},
		{
			name: "transport failure propagates",
			responses: []func(string) (DiscoverResult, error){func(string) (DiscoverResult, error) {
				return DiscoverResult{}, transportErr
			}},
			wantErr: transportErr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &probeClient{responses: tt.responses}
			probe, err := Manager{Client: client}.probeServer(context.Background(), Conn{EndpointURL: "https://example.com/mcp"})
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErrText != "" {
				require.Error(t, err, "error")
				require.Contains(t, err.Error(), tt.wantErrText, "error")
				return
			}
			if tt.wantErr != nil {
				return
			}
			require.NoError(t, err, "unexpected error")
			require.Equal(t, tt.wantStateless, probe.Stateless, "stateless")
			require.Equal(t, StatelessProtocolVersion, client.versions[0], "probe used version")
		})
	}
}

func TestDropToolsWithInvalidHeaders(t *testing.T) {
	tools := []*sdkmcp.Tool{
		{Name: "ok"},
		{Name: "bad", InputSchema: map[string]any{"type": "object", "properties": map[string]any{
			"ratio": map[string]any{"type": "number", "x-mcp-header": "Ratio"},
		}}},
		nil,
	}
	kept := dropToolsWithInvalidHeaders(context.Background(), tools)
	require.Len(t, kept, 1, "kept")
	require.Equal(t, "ok", kept[0].Name, "kept")
}

func TestListAllToolsMergesCacheHints(t *testing.T) {
	client := &pagedToolsClient{pages: []ToolsPage{
		{Tools: []*sdkmcp.Tool{{Name: "a"}}, NextCursor: "1", TTLMs: 60_000, CacheScope: "public"},
		{Tools: []*sdkmcp.Tool{{Name: "b"}}, TTLMs: 5_000, CacheScope: "private"},
	}}
	listing, err := listAllTools(context.Background(), client, Conn{}, sequentialRequestIDs())
	require.NoError(t, err, "list tools")
	require.Equal(t, 5_000, listing.Cache.TTLMs, "merged cache hint = %+v", listing.Cache)
	require.Equal(t, "private", listing.Cache.CacheScope, "merged cache hint = %+v", listing.Cache)
}

func TestCatalogFreshForBoundsTheServerTTL(t *testing.T) {
	const minute = int(time.Minute / time.Millisecond)
	tests := map[string]struct {
		manager Manager
		ttlMs   int
		want    time.Duration
	}{
		"no ttl uses the default minimum":       {want: DefaultCatalogMinFreshness},
		"negative ttl uses the default minimum": {ttlMs: -1, want: DefaultCatalogMinFreshness},
		"ttl below the minimum is raised":       {ttlMs: minute, want: DefaultCatalogMinFreshness},
		"ttl within bounds is kept":             {ttlMs: 90 * minute, want: 90 * time.Minute},
		"ttl above the maximum is capped":       {ttlMs: 30 * 24 * 60 * minute, want: MaxCatalogFreshness},
		"ttl that would overflow is capped":     {ttlMs: math.MaxInt, want: MaxCatalogFreshness},
		"configured minimum replaces the default": {
			manager: Manager{CatalogMinFreshness: time.Minute}, ttlMs: 1_000, want: time.Minute,
		},
		"configured minimum does not lower a longer ttl": {
			manager: Manager{CatalogMinFreshness: time.Minute}, ttlMs: 10 * minute, want: 10 * time.Minute,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.manager.catalogFreshFor(CacheHint{TTLMs: tt.ttlMs}))
		})
	}
}

type catalogFetchClient struct {
	Client
	discovers  int
	lists      int
	listErrors []error
	versions   []string
}

func (c *catalogFetchClient) Discover(_ context.Context, _ Conn, protocolVersion string) (DiscoverResult, error) {
	c.discovers++
	return DiscoverResult{
		ProtocolVersion: protocolVersion,
		Instructions:    "discovered",
		Cache:           CacheHint{TTLMs: 600_000, CacheScope: "public"},
	}, nil
}

func (c *catalogFetchClient) ListTools(_ context.Context, conn Conn, _ int64, _ string) (ToolsPage, error) {
	c.lists++
	c.versions = append(c.versions, conn.ProtocolVersion)
	if len(c.listErrors) != 0 {
		err := c.listErrors[0]
		c.listErrors = c.listErrors[1:]
		if err != nil {
			return ToolsPage{}, err
		}
	}
	return ToolsPage{Tools: []*sdkmcp.Tool{{Name: "greet"}}}, nil
}

func TestStatelessCatalogFetchReusesFreshDiscover(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cachedCatalog := func(discoverFreshFor time.Duration) executionstore.MCPServerCatalogRecord {
		fetchedAt, discoverExpiresAt := now.Add(-time.Minute), now.Add(discoverFreshFor)
		return executionstore.MCPServerCatalogRecord{
			ProtocolVersion:   StatelessProtocolVersion,
			Instructions:      "cached",
			Discover:          executionstore.MCPServerCatalogCacheHint{Scope: "private", TTLMs: 3_600_000},
			DiscoverExpiresAt: &discoverExpiresAt,
			FetchedAt:         &fetchedAt,
		}
	}
	failed := cachedCatalog(time.Hour)
	failed.RefreshError = "previous refresh failed"
	sessionBased := cachedCatalog(time.Hour)
	sessionBased.ProtocolVersion = LegacyProtocolVersion
	unauthorized := &HTTPError{Status: http.StatusUnauthorized, Body: []byte("token revoked")}
	tests := map[string]struct {
		current       executionstore.MCPServerCatalogRecord
		discover      *DiscoverResult
		listErrors    []error
		wantDiscovers int
		wantLists     int
		wantErr       error
		wantContents  catalogContents
	}{
		"fresh discover is reused and keeps its expiry": {
			current:   cachedCatalog(40 * time.Minute),
			wantLists: 1,
			wantContents: catalogContents{
				ProtocolVersion:  StatelessProtocolVersion,
				Instructions:     "cached",
				Discover:         CacheHint{TTLMs: 3_600_000, CacheScope: "private"},
				DiscoverFreshFor: 40 * time.Minute,
			},
		},
		"expired discover is fetched again": {
			current:       cachedCatalog(-time.Second),
			wantDiscovers: 1,
			wantLists:     1,
			wantContents: catalogContents{
				ProtocolVersion:  StatelessProtocolVersion,
				Instructions:     "discovered",
				Discover:         CacheHint{TTLMs: 600_000, CacheScope: "public"},
				DiscoverFreshFor: 10 * time.Minute,
			},
		},
		"catalog that was never fetched is discovered": {wantDiscovers: 1, wantLists: 1},
		"catalog whose last refresh failed is discovered again": {
			current: failed, wantDiscovers: 1, wantLists: 1,
		},
		"session-based catalog is discovered": {current: sessionBased, wantDiscovers: 1, wantLists: 1},
		"discover from the caller's probe is used as is": {
			current:   cachedCatalog(time.Hour),
			discover:  &DiscoverResult{ProtocolVersion: StatelessProtocolVersion, Instructions: "probed"},
			wantLists: 1,
			wantContents: catalogContents{
				ProtocolVersion:  StatelessProtocolVersion,
				Instructions:     "probed",
				DiscoverFreshFor: DefaultCatalogMinFreshness,
			},
		},
		"cached discover the server rejects is fetched again": {
			current:       cachedCatalog(time.Hour),
			listErrors:    []error{unsupportedVersionError(StatelessProtocolVersion)},
			wantDiscovers: 1,
			wantLists:     2,
		},
		"cached discover on a server that fell back to sessions is fetched again": {
			current:       cachedCatalog(time.Hour),
			listErrors:    []error{&HTTPError{Status: http.StatusBadRequest, Body: []byte("session required")}},
			wantDiscovers: 1,
			wantLists:     2,
		},
		"other failures are reported without asking the server again": {
			current:    cachedCatalog(time.Hour),
			listErrors: []error{unauthorized},
			wantLists:  1,
			wantErr:    unauthorized,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client := &catalogFetchClient{listErrors: tt.listErrors}
			manager := Manager{Client: client, Now: func() time.Time { return now }}
			fetch := manager.statelessCatalogFetch(Conn{EndpointURL: "https://example.com/mcp"}, tt.discover)
			contents, err := fetch(context.Background(), tt.current)
			require.Equal(t, tt.wantDiscovers, client.discovers, "server/discover requests")
			require.Equal(t, tt.wantLists, client.lists, "tools/list requests")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			for _, version := range client.versions {
				require.Equal(t, StatelessProtocolVersion, version, "tools/list protocol version")
			}
			require.Len(t, contents.Listing.Tools, 1, "listed tools")
			if tt.wantContents.ProtocolVersion != "" {
				contents.Listing = ToolsListing{}
				contents.ServerCapabilities, contents.ServerInfo = nil, nil
				require.Equal(t, tt.wantContents, contents)
			}
		})
	}
}

func unsupportedVersionError(supported ...string) error {
	_, err := unsupportedVersion(supported...)("")
	return err
}
