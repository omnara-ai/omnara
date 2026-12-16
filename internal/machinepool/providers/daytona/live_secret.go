//go:build live

package daytona

import (
	"context"
	"net/http"

	"github.com/omnara-ai/omnara/internal/livetunnel"
)

// CreateLiveSecret registers one host-scoped proxy placeholder for a test run.
func CreateLiveSecret(
	ctx context.Context, httpClient *http.Client, apiKey, host string, secret livetunnel.Secret,
) (func(context.Context) error, error) {
	client := newRESTClient(apiBaseURL, apiKey, httpClient)
	err := client.CreateSecret(ctx, createSecretRequest{
		Name: secret.Name, Value: secret.Value, Hosts: []string{host},
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		id, found, err := client.FindSecret(ctx, secret.Name)
		if err != nil || !found {
			return err
		}
		return client.DeleteSecret(ctx, id)
	}, nil
}
