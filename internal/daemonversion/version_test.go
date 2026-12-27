package daemonversion

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseRelease(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		raw   string
		valid bool
	}{
		{raw: "0.0.0", valid: true},
		{raw: "1.2.3", valid: true},
		{raw: "18446744073709551615.0.1", valid: true},
		{raw: "v1.2.3"},
		{raw: "1.2"},
		{raw: "1.2.3.4"},
		{raw: "01.2.3"},
		{raw: "1.02.3"},
		{raw: "1.2.03"},
		{raw: "1.2.x"},
		{raw: "1.2.3-dev"},
		{raw: Development},
	} {
		t.Run(test.raw, func(t *testing.T) {
			t.Parallel()
			_, err := ParseRelease(test.raw)
			require.Equal(t, test.valid, err == nil, "parse release error = %v", err)
		})
	}
}

func TestCompare(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		left  Release
		right Release
		want  int
	}{
		{left: Release{1, 2, 3}, right: Release{1, 2, 3}, want: 0},
		{left: Release{2, 0, 0}, right: Release{1, 9, 9}, want: 1},
		{left: Release{1, 3, 0}, right: Release{1, 2, 9}, want: 1},
		{left: Release{1, 2, 4}, right: Release{1, 2, 5}, want: -1},
	} {
		require.Equal(t, test.want, Compare(test.left, test.right), "Compare(%v, %v)", test.left, test.right)
	}
}

func TestValidateDevelopment(t *testing.T) {
	t.Parallel()
	require.NoError(t, Validate(Development), "Validate(%q)", Development)
}

func TestAtLeast(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		version string
		want    bool
	}{
		{version: "0.2.11", want: true},
		{version: "0.3.0", want: true},
		{version: "0.2.10", want: false},
		{version: Development, want: true},
		{version: "", want: false},
	} {
		require.Equal(t, test.want, AtLeast(test.version, "0.2.11"), "AtLeast(%q", test.version)
	}
}
