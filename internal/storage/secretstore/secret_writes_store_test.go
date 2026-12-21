package secretstore

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPublishableURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://mcp.example/mcp":             true,
		"http://localhost:8080/mcp":           true,
		"https://[::1]:8443/mcp":              true,
		"https://user:secret@mcp.example/mcp": false,
		"user:secret@mcp.example/mcp":         false,
		"//mcp.example/mcp":                   false,
		"https://:443/mcp":                    false,
		"ftp://mcp.example/mcp":               false,
		"":                                    false,
	} {
		assert.Equal(t, want, publishableURL(raw), "publishableURL(%q)", raw)
	}
}
