package providercontract

import (
	"context"
	"net"
	"net/url"
)

func EndpointAddresses(ctx context.Context, endpoint string) ([]string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	hosts, err := net.DefaultResolver.LookupHost(ctx, parsed.Hostname())
	if err != nil {
		return nil, err
	}
	addresses := make([]string, 0, len(hosts))
	for _, host := range hosts {
		addresses = append(addresses, net.JoinHostPort(host, port))
	}
	return addresses, nil
}
