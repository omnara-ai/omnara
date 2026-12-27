package urlpolicy

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/omnara-ai/omnara/internal/ssrf"
)

func RequireHTTPSOrLoopback(rawURL string) error {
	return RequireHTTPSOrPrivateEndpoint(rawURL, nil)
}

func RequireHTTPSOrPrivateEndpoint(rawURL string, endpointAllowlist *ssrf.Allowlist) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parse URL: %w", err)
	}
	return validateEndpoint(parsed, endpointAllowlist)
}

// Reject ambiguous URL syntax before parsing. net/url accepts backslashes
// and spaces in paths and discards a trailing empty fragment delimiter.
var unsafeOAuthEndpointChars = regexp.MustCompile(`[\\#\p{Z}\p{Cc}]`)

// ParseOAuthEndpoint validates the destinations in authorization server
// metadata and token requests. Private HTTPS hosts may be allowlisted.
// The transport must still check every resolved IP at dial time.
func ParseOAuthEndpoint(raw string) (*url.URL, error) {
	if unsafeOAuthEndpointChars.MatchString(raw) {
		return nil, errors.New("OAuth endpoint must not contain whitespace, controls, backslashes or a fragment")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid OAuth endpoint URL")
	}
	if err := validateEndpoint(parsed, nil); err != nil {
		return nil, err
	}
	host := ssrf.ClassifyURLHost(parsed.Hostname())
	if strings.Contains(parsed.Hostname(), "%") || (host.IP != nil && ssrf.IsAlwaysBlockedIP(host.IP)) {
		return nil, ssrf.ErrBlockedAddress
	}
	return parsed, nil
}

func validateEndpoint(parsed *url.URL, endpointAllowlist *ssrf.Allowlist) error {
	if parsed.Hostname() == "" || parsed.Opaque != "" {
		return errors.New("URL must be absolute and include a host")
	}
	if parsed.User != nil {
		return errors.New("URL must not include user information")
	}
	if parsed.Fragment != "" {
		return errors.New("URL must not include a fragment")
	}
	if port := parsed.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("URL must include a valid port")
		}
	} else if strings.HasSuffix(parsed.Host, ":") {
		return errors.New("URL must include a valid port")
	}
	if strings.EqualFold(parsed.Scheme, "https") {
		return nil
	}
	if strings.EqualFold(parsed.Scheme, "http") &&
		(loopbackHost(parsed.Hostname()) || PermitsPlainHTTP(parsed, endpointAllowlist)) {
		return nil
	}
	return errors.New("URL must use HTTPS")
}

func PermitsPlainHTTP(u *url.URL, endpointAllowlist *ssrf.Allowlist) bool {
	host := ssrf.ClassifyURLHost(u.Hostname())
	switch {
	case host.IP != nil:
		return endpointAllowlist.Contains(host.IP, ssrf.URLPort(u))
	case !endpointAllowlist.Configured():
		return false
	case host.LocalDev:
		return endpointAllowlist.PermitsLocalhost(ssrf.URLPort(u))
	default:
		return u.Hostname() != ""
	}
}

func loopbackHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
