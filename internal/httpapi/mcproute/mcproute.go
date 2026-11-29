package mcproute

import (
	"fmt"
	"net/url"
	"strings"
)

const Path = "/mcp"

func PublicURL(publicAPIURL, publicURL string) (string, error) {
	configured := strings.TrimSpace(publicAPIURL)
	if configured == "" {
		configured = strings.TrimSpace(publicURL)
	}
	if configured == "" {
		return "", nil
	}
	parsed, err := url.Parse(configured)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid public URL %q", configured)
	}
	return (&url.URL{Scheme: strings.ToLower(parsed.Scheme), Host: parsed.Host, Path: Path}).String(), nil
}
