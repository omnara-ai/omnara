package storage

import (
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/storage/memorystore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompileFilePatternDirectoryDepth(t *testing.T) {
	for _, test := range []struct {
		pattern, path string
		match         bool
	}{
		{"/memory", "/memory", true}, {"/memory", "/memory/team", false},
		{"/artifacts", "/artifacts", true}, {"/artifacts", "/artifacts/file", false},
		{"/memory/*", "/memory/team", true}, {"/memory/*", "/memory/team/a.md", false},
		{"/memory/team/**/*.md", "/memory/team/a.md", true},
		{"/memory/team/**/*.md", "/memory/team/deep/a.md", true},
		{"/memory/team/**/*.md", "/memory/team/deep/a.txt", false},
		{"/memory/team/**/**/?.md", "/memory/team/é.md", true},
		{"/memory/team/**/**/?.md", "/memory/team/deep/nested/a.md", true},
		{"/memory/team/**/**/?.md", "/memory/team/deep/ab.md", false},
		{"/memory/team/**", "/memory/team/deep/a.md", true},
		{"/memory/team/**", "/memory/team", false},
		{"/memory/**/**", "/memory/team/a.md", true},
		{"/memory/team/*", "/memory/team", false},
		{"/memory/team", "/memory/team", true},
	} {
		t.Run(test.pattern+test.path, func(t *testing.T) {
			glob, err := CompileFilePattern(test.pattern)
			require.NoError(t, err)
			require.Equal(t, test.match, glob.MatchString(test.path), "%q matching %q", test.pattern, test.path)
		})
	}
}

func TestFilePatternRequiresLiteralRoot(t *testing.T) {
	for _, pattern := range []string{
		"/", "/*", "/**", "/**/review-note.txt", "/mem*/a/*", "/artifacts*/*", "/unknown/*",
	} {
		_, err := CompileFilePattern(pattern)
		if err == nil || !strings.Contains(err.Error(), "/memory or /artifacts") {
			t.Errorf("pattern %q: expected allowed roots in error, got %v", pattern, err)
		}
	}
}

func TestFilePatternMaximumMemoryPath(t *testing.T) {
	pattern := memorystore.Root + "/" + strings.Repeat("a", skills.MaxSkillNameChars) + "/" +
		strings.Repeat("b", memorystore.MaxPathBytes)
	matcher, err := CompileFilePattern(pattern)
	require.NoError(t, err, "maximum memory path")
	require.True(t, matcher.MatchString(pattern), "maximum memory path")
	if _, err = CompileFilePattern(pattern + "b"); err == nil {
		t.Fatal("accepted an oversized pattern")
	}
}

func TestFilePatternRejectsTraversal(t *testing.T) {
	for _, pattern := range []string{
		"../memory/team/*", "/memory/team/../other/*", "/memory/team/**/../../other/*.md",
		"/memory/team/./note.md", "/memory/team//note.md", "/memory/team/..\\x/*",
	} {
		_, err := CompileFilePattern(pattern)
		assert.Error(t, err, "accepted %q", pattern)
	}
}
