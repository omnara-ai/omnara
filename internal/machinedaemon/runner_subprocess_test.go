package machinedaemon

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCanonicalProcessCwd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	relative, err := filepath.Abs("relative")
	require.NoError(t, err)
	otherUser, err := filepath.Abs("~other")
	require.NoError(t, err)
	tests := []struct {
		name string
		cwd  string
		want string
	}{
		{name: "home", cwd: "~", want: home},
		{name: "absolute", cwd: home, want: home},
		{name: "relative", cwd: "relative", want: relative},
		{name: "other user", cwd: "~other", want: otherUser},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := canonicalProcessCwd(test.cwd)
			require.NoError(t, err)
			require.Equal(t, test.want, got, "canonical cwd")
		})
	}
}

func TestCanonicalProcessCwdRequiresHome(t *testing.T) {
	t.Setenv("HOME", "")
	_, err := canonicalProcessCwd("~/repo")
	require.Error(t, err, "expected empty home error")
}
