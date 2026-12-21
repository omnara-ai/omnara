package textutil

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsLowerURLSafeLabel(t *testing.T) {
	tests := map[string]bool{
		"github":   true,
		"corp-sso": true,
		"g1":       true,
		"":         false,
		"-bad":     false,
		"bad-":     false,
		"Bad":      false,
		"bad_slug": false,
		"bad.slug": false,
		"bad/slug": false,
	}
	for value, want := range tests {
		require.Equal(t, want, IsLowerURLSafeLabel(value), "IsLowerURLSafeLabel(%q)", value)
	}
}
