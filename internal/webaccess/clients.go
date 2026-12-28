package webaccess

import (
	"strings"

	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/observability/metrics"
)

type Clients struct {
	Fetcher *Fetcher
	Search  SearchProvider
}

func NewClients(opts FetcherOptions, apiKey string, recorder *metrics.HTTPClientRecorder) Clients {
	path := exaSearchPath
	if strings.TrimSpace(apiKey) == "" {
		path = exaKeylessMCPPath
	}
	client := metrics.NewObservedHTTPClient(
		outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{}),
		recorder, metrics.WithHTTPClientPathLabel(path),
	)
	return Clients{
		Fetcher: NewFetcher(opts),
		Search:  &ExaProvider{APIKey: apiKey, HTTPClient: client},
	}
}
