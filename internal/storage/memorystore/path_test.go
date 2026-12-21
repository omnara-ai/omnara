package memorystore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPathsRejectAmbiguity(t *testing.T) {
	for _, path := range []string{
		"", "/a", "a/", "a//b", "a/../b", "a/./b", "a\\b", "a\x00b",
		"*.md", "what?.md", "nested/*.md", "nested/what?.md", "dir*/note.md", "dir?/note.md",
	} {
		assert.Error(t, ValidatePath(path), "accepted %q", path)
	}
	require.NoError(t, ValidatePath("deployment/gotchas.md"))
}

func TestPathComponentByteLimit(t *testing.T) {
	require.NoError(t, ValidatePath(strings.Repeat("a", 255)+"/"+strings.Repeat("文", 85)))
	for _, name := range []string{strings.Repeat("a", 256), strings.Repeat("文", 86), "a/" + strings.Repeat("b", 256)} {
		require.Error(t, ValidatePath(name), "accepted oversized component: %q", name)
	}
}

func TestPathDepthLimit(t *testing.T) {
	require.NoError(t, ValidatePath(strings.Repeat("dir/", 4)+"note.md"), "rejected path at depth limit")
	require.Error(t, ValidatePath(strings.Repeat("dir/", 5)+"note.md"), "accepted path beyond depth limit")
}
