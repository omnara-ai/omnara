package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestTruncateRunes(t *testing.T) {
	cases := []struct {
		name  string
		input string
		limit int
		want  string
	}{
		{name: "zero limit returns empty", input: "hello", limit: 0, want: ""},
		{name: "negative limit returns empty", input: "hello", limit: -3, want: ""},
		{name: "empty input", input: "", limit: 5, want: ""},
		{name: "shorter than limit unchanged", input: "hi", limit: 5, want: "hi"},
		{name: "exactly limit unchanged", input: "hello", limit: 5, want: "hello"},
		{name: "ascii truncated", input: "hello world", limit: 5, want: "hello"},
		{name: "multibyte truncated on rune boundary", input: "日本語テスト", limit: 3, want: "日本語"},
		{name: "multibyte exactly limit unchanged", input: "日本語", limit: 3, want: "日本語"},
		{name: "multibyte under limit unchanged", input: "日本語", limit: 10, want: "日本語"},
		{name: "emoji truncated on rune boundary", input: "🚀🔥🎉🌟", limit: 2, want: "🚀🔥"},
		{name: "mixed ascii and multibyte", input: "ab日c", limit: 3, want: "ab日"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateRunes(tc.input, tc.limit)
			require.Equal(t, tc.want, got, "TruncateRunes(%q, %d)", tc.input, tc.limit)
			require.True(t, utf8.ValidString(got), "TruncateRunes(%q, %d) produced invalid UTF-8: %q", tc.input, tc.limit, got)
			if tc.limit > 0 && utf8.RuneCountInString(got) > tc.limit {
				t.Fatalf("TruncateRunes(%q, %d) returned %d runes, exceeds limit", tc.input, tc.limit, utf8.RuneCountInString(got))
			}
			require.True(t, strings.HasPrefix(tc.input, got), "TruncateRunes(%q, %d) = %q is not a prefix of the input",
				tc.input, tc.limit, got)
		})
	}
}

func TestTruncateBytes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		limit int
		want  string
	}{
		{name: "negative limit", input: "hello", limit: -1, want: ""},
		{name: "zero limit", input: "hello", limit: 0, want: ""},
		{name: "short input", input: "hi", limit: 5, want: "hi"},
		{name: "ascii", input: "hello", limit: 3, want: "hel"},
		{name: "partial rune", input: "aéz", limit: 2, want: "a"},
		{name: "rune boundary", input: "aéz", limit: 3, want: "aé"},
		{name: "partial emoji", input: "😀x", limit: 3, want: ""},
		{name: "whole emoji", input: "😀x", limit: 4, want: "😀"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, TruncateBytes(tc.input, tc.limit), "TruncateBytes(%q, %d)", tc.input, tc.limit)
		})
	}
}
