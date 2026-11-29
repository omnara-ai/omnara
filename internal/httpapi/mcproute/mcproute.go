// Package mcproute says where an installation serves its own MCP endpoint. It has none of
// the server's dependencies, so whatever needs the address can import it.
package mcproute

import (
	"fmt"
	"net/url"
	"strings"
)

// Path is the route of the API's MCP endpoint.
const Path = "/mcp"

// PublicURL is where agents reach this installation's MCP endpoint: Path on the origin of
// the public API URL, or of the public URL when the API has none of its own. It is empty
// when neither is set. The result is in the form a compiled agent configuration keeps.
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
