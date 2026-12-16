//go:build live

package livetunnel

import (
	_ "embed"
	"net/http"
	"net/url"
	"os"
)

const (
	ClientID     = "Cf-Access-Client-Id"
	ClientSecret = "Cf-Access-Client-Secret"
)

// Secrets runs on the provisioner. Never put these values in the guest
// environment, bootstrap script, or daemon binary.
func Secrets(host string) []Secret {
	origin := os.Getenv("CI_TUNNEL_URL")
	prefix := os.Getenv("CI_TUNNEL_SECRET_PREFIX")
	if prefix == "" || origin != "https://"+host {
		return nil
	}
	return Credentials(prefix, os.Getenv("CF_ACCESS_CLIENT_ID"), os.Getenv("CF_ACCESS_CLIENT_SECRET"))
}

func Credentials(prefix, id, key string) []Secret {
	return []Secret{
		{prefix + "-id", "OMNARA_PROXY_ID", ClientID, id},
		{prefix + "-key", "OMNARA_PROXY_KEY", ClientSecret, key},
	}
}

//go:embed bootstrap.sh
var bootstrap string

func Bootstrap() string {
	if os.Getenv("CI_TUNNEL_SECRET_PREFIX") == "" {
		return ""
	}
	return bootstrap
}

// Placeholders are provider-issued stand-ins. Pass them over the same private
// pipe as the machine token for file transfers, whose environment is cleared.
type Placeholders struct {
	ID, Key string
}

func GuestHeaders() Placeholders {
	return Placeholders{ID: os.Getenv("OMNARA_PROXY_ID"), Key: os.Getenv("OMNARA_PROXY_KEY")}
}

func (p Placeholders) Transport(apiURL string, next http.RoundTripper) http.RoundTripper {
	if p.ID == "" || p.Key == "" {
		return next
	}
	api, err := url.Parse(apiURL)
	if err != nil || api.Scheme != "https" || api.Host == "" {
		return next
	}
	if next == nil {
		next = http.DefaultTransport
	}
	return guestTransport{next: next, host: api.Host, headers: p}
}

type guestTransport struct {
	next    http.RoundTripper
	host    string
	headers Placeholders
}

func (g guestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme == "https" && r.URL.Host == g.host && (r.Host == "" || r.Host == g.host) {
		r = r.Clone(r.Context())
		r.Header.Set(ClientID, g.headers.ID)
		r.Header.Set(ClientSecret, g.headers.Key)
	}
	return g.next.RoundTrip(r)
}
