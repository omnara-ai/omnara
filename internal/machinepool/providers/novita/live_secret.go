//go:build live

package novita

import (
	"context"
	"net/http"

	"github.com/omnara-ai/omnara/internal/livetunnel"
)

// CreateLiveSecret registers one host-scoped proxy placeholder for a test run.
func CreateLiveSecret(
	ctx context.Context, httpClient *http.Client, apiKey, host string, secret livetunnel.Secret,
) (func(context.Context) error, error) {
	client := newRESTClient(defaultDomain, apiKey, httpClient)
	err := client.CreateSecret(ctx, createSecretRequest{
		Name: secret.Name, Value: secret.Value, Hosts: []string{host},
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		return client.DeleteSecret(ctx, secret.Name)
	}, nil
}
